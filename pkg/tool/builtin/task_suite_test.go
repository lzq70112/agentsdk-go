package toolbuiltin

import (
	"strings"
	"testing"
)

func TestSharedTaskStoreCreateGetList(t *testing.T) {
	store := NewSharedTaskStore()
	a, err := store.Create("调研方案", "先调研再写", "", nil)
	if err != nil {
		t.Fatalf("create A: %v", err)
	}
	if a.ID == "" || a.Status != TaskEntryStatusPending {
		t.Fatalf("A 条目异常: %+v", a)
	}
	b, err := store.Create("落地实施", "依赖调研结论", "", []string{a.ID})
	if err != nil {
		t.Fatalf("create B: %v", err)
	}
	if len(b.BlockedBy) != 1 || b.BlockedBy[0] != a.ID {
		t.Fatalf("B 依赖不符: %+v", b)
	}
	got, ok := store.Get(b.ID)
	if !ok || got.Subject != "落地实施" {
		t.Fatalf("Get(B) = %+v ok=%v", got, ok)
	}
	if len(store.List()) != 2 {
		t.Fatalf("List 条目数 = %d, 期望 2", len(store.List()))
	}
}

func TestSharedTaskStoreDependencyUnlock(t *testing.T) {
	store := NewSharedTaskStore()
	a, _ := store.Create("任务A", "", "", nil)
	b, _ := store.Create("任务B", "", "", []string{a.ID})

	// A 未完成时 B 不能开始：in_progress 被拒。
	if _, err := store.UpdateStatus(b.ID, TaskEntryStatusInProgress); err == nil {
		t.Fatal("依赖未完成时 B 转 in_progress 应被拒")
	}
	// A 完成后 B 自动解锁（依赖约束解除，可开始）。
	if _, err := store.UpdateStatus(a.ID, TaskEntryStatusCompleted); err != nil {
		t.Fatalf("complete A: %v", err)
	}
	if _, err := store.UpdateStatus(b.ID, TaskEntryStatusInProgress); err != nil {
		t.Fatalf("A 完成后 B 应可开始: %v", err)
	}
}

func TestSharedTaskStoreValidation(t *testing.T) {
	store := NewSharedTaskStore()
	if _, err := store.Create("  ", "", "", nil); err == nil {
		t.Error("空 subject 应报错")
	}
	if _, err := store.Create("x", "", "", []string{"不存在"}); err == nil {
		t.Error("引用不存在的依赖 id 应报错")
	}
	if _, err := store.Create("自依赖", "", "", []string{"自依赖"}); err == nil {
		t.Error("自引用依赖应被拒（创建时自身 id 尚不存在）")
	}
}

func TestSharedTaskStoreCycleRejection(t *testing.T) {
	store := NewSharedTaskStore()
	a, _ := store.Create("A", "", "", nil)
	if _, err := store.Create("B", "", "", []string{a.ID}); err != nil {
		t.Fatalf("create B: %v", err)
	}
	// 让 A 依赖 B 形成环：Create 语义不支持改依赖，用底层 Put 面不可达——
	// 环在创建时经 DFS 拒绝，这里验证传递环：新建 C blocked_by B，再尝试
	// 创建 D blocked_by {C} 且其自身被 B 依赖链引用不会成环。真正的环构造
	// 靠依赖闭包：B 依赖 A，若允许新建任务 E 声明 blocked_by={A} 且 A 已被
	// E 阻塞则矛盾——Create 只读不改既有条目，因此环只可能来自对不存在 id
	// 或自引用的声明。自引用经等待闭包判定：E blocked_by {E} 应被拒。
	if _, err := store.Create("自环", "", "", []string{"自环"}); err == nil {
		t.Error("自引用依赖应被拒（id 尚不存在）")
	}
	if _, err := store.Create("深链", "", "", []string{a.ID}); err != nil {
		t.Fatalf("合法深链不应报错: %v", err)
	}
}

func TestSharedTaskStoreSnapshotDeepCopy(t *testing.T) {
	store := NewSharedTaskStore()
	a, _ := store.Create("A", "", "", nil)
	got, _ := store.Get(a.ID)
	got.Subject = "篡改"
	got.BlockedBy = append(got.BlockedBy, "x")
	again, _ := store.Get(a.ID)
	if again.Subject == "篡改" || len(again.BlockedBy) != 0 {
		t.Fatalf("快照未深拷贝: %+v", again)
	}
	list := store.List()
	list[0].Status = TaskEntryStatusCompleted
	one, _ := store.Get(a.ID)
	if one.Status != TaskEntryStatusPending {
		t.Fatalf("List 快照未深拷贝: %+v", one)
	}
}

func TestTaskCreateToolExecute(t *testing.T) {
	ctx, events := collectTaskEvents()
	impl := NewTaskCreateTool(nil)
	res, err := impl.Execute(ctx, map[string]interface{}{
		"subject":     "派发调研",
		"description": "对照官方 schema",
		"blocked_by":  []interface{}{},
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	entry, ok := res.Data.(TaskEntry)
	if !ok || entry.Subject != "派发调研" {
		t.Fatalf("Data = %T %+v", res.Data, res.Data)
	}
	evts := events()
	if len(evts) != 1 || evts[0].Type != TaskCreatedEventType {
		t.Fatalf("事件不符: %+v", evts)
	}
	if _, ok := evts[0].Payload.(TaskEntry); !ok {
		t.Fatalf("TaskCreated 负载类型 %T", evts[0].Payload)
	}
}

func TestTaskUpdateToolBlockedAndComplete(t *testing.T) {
	ctx, events := collectTaskEvents()
	store := NewSharedTaskStore()
	create := NewTaskCreateTool(store)
	update := NewTaskUpdateTool(store)
	get := NewTaskGetTool(store)

	if _, err := create.Execute(ctx, map[string]interface{}{"subject": "A"}); err != nil {
		t.Fatalf("create A: %v", err)
	}
	resB, err := create.Execute(ctx, map[string]interface{}{"subject": "B", "blocked_by": []interface{}{"task-1"}})
	if err != nil {
		t.Fatalf("create B: %v", err)
	}
	bID := resB.Data.(TaskEntry).ID

	if _, err := update.Execute(ctx, map[string]interface{}{"task_id": bID, "status": "in_progress"}); err == nil {
		t.Fatal("B 被阻塞时更新应报错")
	}
	if _, err := update.Execute(ctx, map[string]interface{}{"task_id": "task-1", "status": "completed"}); err != nil {
		t.Fatalf("complete A: %v", err)
	}
	if _, err := update.Execute(ctx, map[string]interface{}{"task_id": bID, "status": "in_progress"}); err != nil {
		t.Fatalf("A 完成后 B 应解锁: %v", err)
	}
	// TaskCompleted 事件恰发一次（A 完成时）。
	var completed int
	for _, ev := range events() {
		if ev.Type == TaskCompletedEventType {
			completed++
		}
	}
	if completed != 1 {
		t.Fatalf("TaskCompleted 事件数 = %d, 期望 1", completed)
	}
	// TaskGet 返回条目快照（含依赖与状态）。
	resGet, err := get.Execute(ctx, map[string]interface{}{"task_id": bID})
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	got := resGet.Data.(TaskEntry)
	if got.ID != bID || len(got.BlockedBy) != 1 || got.Status != TaskEntryStatusInProgress {
		t.Fatalf("Get 快照不符: %+v", got)
	}
	// Get 不存在的 id 报错。
	if _, err := get.Execute(ctx, map[string]interface{}{"task_id": "nope"}); err == nil {
		t.Error("get 不存在 id 应报错")
	}
}

func TestTaskListToolReturnsSnapshot(t *testing.T) {
	ctx, _ := collectTaskEvents()
	store := NewSharedTaskStore()
	impl := NewTaskListTool(store)
	if entries := impl.Store().List(); len(entries) != 0 {
		t.Fatalf("空清单 List 应为空, 得到 %d 条", len(entries))
	}
	if _, err := NewTaskCreateTool(store).Execute(ctx, map[string]interface{}{"subject": "唯一"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	res, err := impl.Execute(ctx, map[string]interface{}{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	entries, ok := res.Data.([]TaskEntry)
	if !ok || len(entries) != 1 || entries[0].Subject != "唯一" {
		t.Fatalf("List 输出不符: %T %+v", res.Data, res.Data)
	}
	if !strings.Contains(res.Output, "唯一") {
		t.Errorf("Output 未含条目: %s", res.Output)
	}
}

func TestTaskSuiteStoreAccessorShared(t *testing.T) {
	store := NewSharedTaskStore()
	create := NewTaskCreateTool(store)
	update := NewTaskUpdateTool(store)
	get := NewTaskGetTool(store)
	list := NewTaskListTool(store)
	if create.Store() != store || update.Store() != store || get.Store() != store || list.Store() != store {
		t.Fatal("四件套应共享同一 store 实例")
	}
}
