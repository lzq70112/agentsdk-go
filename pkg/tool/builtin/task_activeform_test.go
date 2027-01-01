package toolbuiltin

import (
	"strings"
	"testing"
)

// 票 05 子项 6（TaskCreate 细节）：官方 TaskCreate/TaskUpdate 的 activeForm
// 参数——in_progress 渲染时用进行时标签替代原 subject（如 "运行测试"）。
// 未提供 activeForm 时回退 subject（旧行为）。
func TestTaskActiveForm(t *testing.T) {
	store := NewSharedTaskStore()
	create := NewTaskCreateTool(store)
	entry1, err := store.Create("写报告", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = entry1
	update := NewTaskUpdateTool(store)

	// 带 activeForm 创建（直接经 store 语义经 TaskCreate 工具入参透传）。
	res, err := create.Execute(t.Context(), map[string]interface{}{
		"subject":    "跑测试",
		"active_form": "Running tests",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	id := res.Data.(TaskEntry).ID

	// pending 渲染不用 activeForm。
	if strings.Contains(renderTaskEntry(mustGet(t, store, id)), "Running tests") {
		t.Fatal("pending entry should not render activeForm")
	}

	if _, err := update.Execute(t.Context(), map[string]interface{}{"task_id": id, "status": "in_progress"}); err != nil {
		t.Fatalf("update: %v", err)
	}
	rendered := renderTaskEntry(mustGet(t, store, id))
	if !strings.Contains(rendered, "Running tests") || strings.Contains(rendered, "跑测试") {
		t.Fatalf("in_progress entry should render activeForm, got %q", rendered)
	}

	// 未提供 activeForm：回退 subject。
	entry, err := store.Create("无标签任务", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := update.Execute(t.Context(), map[string]interface{}{"task_id": entry.ID, "status": "in_progress"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(renderTaskEntry(mustGet(t, store, entry.ID)), "无标签任务") {
		t.Fatal("fallback to subject failed")
	}
}

func mustGet(t *testing.T, s *SharedTaskStore, id string) TaskEntry {
	t.Helper()
	e, ok := s.Get(id)
	if !ok {
		t.Fatalf("task %s not found", id)
	}
	return e
}
