package subagents

import (
	"context"
	"strings"
	"testing"
	"time"
)

// 票 T28/#77：ignore 权限模式的 subagent 不被派发——显式 target 或自动
// 匹配都应拒绝，BaseContext 需携带 ignore 标记供派发层消费。
func TestIgnorePermissionModeNotDispatched(t *testing.T) {
	m := NewManager()
	def := Definition{
		Name:        "ghost",
		Description: "ignored agent",
		BaseContext: Context{IgnorePermissionMode: true},
	}
	handled := false
	if err := m.Register(def, HandlerFunc(func(ctx context.Context, c Context, r Request) (Result, error) {
		handled = true
		return Result{Output: "ran"}, nil
	})); err != ErrIgnorePermissionMode {
		t.Fatalf("ignore 权限模式注册应被拒（ErrIgnorePermissionMode）, got %v", err)
	}
	// 注册面已拒绝：显式派发同样不可达（未知 target）。
	if _, err := m.Dispatch(context.Background(), Request{Target: "ghost", Instruction: "hi"}); err != ErrUnknownSubagent {
		t.Fatalf("ignore 权限模式的 subagent 显式派发应被拒, got %v", err)
	}
	if handled {
		t.Fatal("handler 不应被执行")
	}
}

// 票 T28/#77：默认 matcher 全命中陷阱——无 target 且 subagent 无 Matchers
// 时不自动派发（返回 no matching subagent）。
func TestNoTargetNoMatchersDoesNotAutoDispatch(t *testing.T) {
	m := NewManager()
	if err := m.Register(Definition{Name: "plain", Description: "no matchers"},
		HandlerFunc(func(context.Context, Context, Request) (Result, error) { return Result{}, nil })); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Dispatch(context.Background(), Request{Instruction: "hi"}); err != ErrNoMatchingSubagent {
		t.Fatalf("无 target 且无 Matchers 应返回 ErrNoMatchingSubagent, got %v", err)
	}
}

// 票 T28/#92：dispatchAsync 输出结构化可读（含键名，非 fmt.Sprint(map)）。
func TestDispatchAsyncOutputReadable(t *testing.T) {
	m := NewManager()
	m.Register(Definition{Name: "echo", Description: "echo agent"},
		HandlerFunc(func(_ context.Context, _ Context, _ Request) (Result, error) {
			return Result{Output: map[string]any{"files_changed": 3, "summary": "done"}}, nil
		}))
	taskID, err := m.DispatchAsync(context.Background(), "echo", "run")
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st, err := m.TaskStatus(taskID)
		if err == nil && st.State == StatusSuccess {
			if !strings.Contains(st.Output, "files_changed") || !strings.Contains(st.Output, "summary") {
				t.Fatalf("dispatchAsync 输出应逐键值可读, got %q", st.Output)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("task 未在时限内完成")
}
