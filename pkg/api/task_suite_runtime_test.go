package api

import (
	"context"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/model"
	toolbuiltin "github.com/lzq70112/agentsdk-go/pkg/tool/builtin"
)

// TestSharedTaskStoreRegistration 验证注入 SharedTaskStore 时四件套全部注册，
// 未注入时不注册（既有 task/TodoWrite 面不变）。
func TestSharedTaskStoreRegistration(t *testing.T) {
	root := newClaudeProject(t)
	store := toolbuiltin.NewSharedTaskStore()
	rt, err := New(context.Background(), Options{ProjectRoot: root, SharedTaskStore: store, Model: &stubModel{}})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	for _, name := range []string{"TaskCreate", "TaskGet", "TaskUpdate", "TaskList"} {
		if _, err := rt.registry.Get(name); err != nil {
			t.Errorf("注入 SharedTaskStore 时 %s 应注册: %v", name, err)
		}
	}

	rt2, err := New(context.Background(), Options{ProjectRoot: root, Model: &stubModel{}})
	if err != nil {
		t.Fatalf("runtime2: %v", err)
	}
	t.Cleanup(func() { _ = rt2.Close() })
	if _, err := rt2.registry.Get("TaskCreate"); err == nil {
		t.Error("未注入 SharedTaskStore 时 TaskCreate 不应注册")
	}
}

// TestSubagentSharesTaskStore 验收 2：主与子 agent 看到同一份任务清单——
// 子 runtime 经 buildSubOptions 继承同一 store 指针，主建的任务子侧可见，
// 子侧更新主侧可读。
func TestSubagentSharesTaskStore(t *testing.T) {
	root := newClaudeProject(t)
	store := toolbuiltin.NewSharedTaskStore()
	rt, err := New(context.Background(), Options{ProjectRoot: root, SharedTaskStore: store, Model: &stubModel{}})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	// 主侧创建一条任务。
	entry, err := store.Create("主侧任务", "", "", nil)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// 模拟 buildSubOptions 的共享面传递：子 runtime 选项继承同一指针。
	sub, err := New(context.Background(), rt.subagent.buildSubOptions(AgentType{}, nil))
	if err != nil {
		t.Fatalf("sub runtime: %v", err)
	}
	t.Cleanup(func() { _ = sub.Close() })

	// 子侧四件套应绑定同一 store：Get 主侧任务可见，List 同源。
	subList := sub.registry
	impl, err := subList.Get("TaskGet")
	if err != nil {
		t.Fatalf("子 runtime 未注册 TaskGet: %v", err)
	}
	res, err := impl.Execute(context.Background(), map[string]interface{}{"task_id": entry.ID})
	if err != nil {
		t.Fatalf("子侧 Get 主侧任务失败: %v", err)
	}
	if got := res.Data.(toolbuiltin.TaskEntry); got.ID != entry.ID {
		t.Fatalf("子侧看到的任务不符: %+v", got)
	}
	// 子侧更新状态，主侧 store 可读。
	upd, err := subList.Get("TaskUpdate")
	if err != nil {
		t.Fatalf("子 runtime 未注册 TaskUpdate: %v", err)
	}
	if _, err := upd.Execute(context.Background(), map[string]interface{}{"task_id": entry.ID, "status": "in_progress"}); err != nil {
		t.Fatalf("子侧更新: %v", err)
	}
	got, _ := store.Get(entry.ID)
	if got.Status != toolbuiltin.TaskEntryStatusInProgress {
		t.Fatalf("主侧应读到子侧更新: %+v", got)
	}
}

// TestTaskDependencyUnlockInRuntime 验收 1（Runtime 级）：B blocked_by A →
// A 未完成时 TaskUpdate 把 B 转 in_progress 被拒；A 完成后 B 可开始。
func TestTaskDependencyUnlockInRuntime(t *testing.T) {
	root := newClaudeProject(t)
	store := toolbuiltin.NewSharedTaskStore()
	rt, err := New(context.Background(), Options{ProjectRoot: root, SharedTaskStore: store, Model: &stubModel{}})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	// 经注册的工具 Execute 走一遍（而非直接 store 调用），覆盖注册面。
	create, _ := rt.registry.Get("TaskCreate")
	resA, err := create.Execute(context.Background(), map[string]interface{}{"subject": "任务A"})
	if err != nil {
		t.Fatalf("create A: %v", err)
	}
	aID := resA.Data.(toolbuiltin.TaskEntry).ID
	resB, err := create.Execute(context.Background(), map[string]interface{}{"subject": "任务B", "blocked_by": []interface{}{aID}})
	if err != nil {
		t.Fatalf("create B: %v", err)
	}
	bID := resB.Data.(toolbuiltin.TaskEntry).ID

	update, _ := rt.registry.Get("TaskUpdate")
	if _, err := update.Execute(context.Background(), map[string]interface{}{"task_id": bID, "status": "in_progress"}); err == nil {
		t.Fatal("A 未完成时 B 转 in_progress 应被拒")
	}
	if _, err := update.Execute(context.Background(), map[string]interface{}{"task_id": aID, "status": "completed"}); err != nil {
		t.Fatalf("complete A: %v", err)
	}
	if _, err := update.Execute(context.Background(), map[string]interface{}{"task_id": bID, "status": "in_progress"}); err != nil {
		t.Fatalf("A 完成后 B 应可开始: %v", err)
	}
}

// TestTaskEventsFlowThroughRuntime 验证 task_created / task_completed 事件经
// 运行时 ToolEventSink 适配出现在事件流中（票 05 hooks 触发点的数据来源）。
func TestTaskEventsFlowThroughRuntime(t *testing.T) {
	root := newClaudeProject(t)
	store := toolbuiltin.NewSharedTaskStore()
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "tool_1", Name: "TaskCreate", Arguments: map[string]any{"subject": "事件链任务"},
		}}}},
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "tool_2", Name: "TaskUpdate", Arguments: map[string]any{"task_id": "task-1", "status": "completed"},
		}}}},
		{Message: model.Message{Role: "assistant", Content: "done"}},
	}}
	rt, err := New(context.Background(), Options{ProjectRoot: root, SharedTaskStore: store, Model: mdl})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	stream, err := rt.RunStream(context.Background(), Request{Prompt: "go"})
	if err != nil {
		t.Fatalf("RunStream: %v", err)
	}
	seen := map[string]bool{}
	for evt := range stream {
		if evt.Type == toolbuiltin.TaskCreatedEventType || evt.Type == toolbuiltin.TaskCompletedEventType {
			seen[evt.Type] = true
		}
	}
	if !seen[toolbuiltin.TaskCreatedEventType] || !seen[toolbuiltin.TaskCompletedEventType] {
		t.Fatalf("事件流缺 task_created/task_completed: %v", seen)
	}
}
