package api

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	hooks "github.com/lzq70112/agentsdk-go/pkg/hooks"
	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/runtime/subagents"
)

func TestRuntimeBindsSubagentCompletionToHooksAndHistory(t *testing.T) {
	t.Parallel()

	mgr := subagents.NewManager()
	if err := mgr.Register(subagents.Definition{Name: "worker"}, subagents.HandlerFunc(func(ctx context.Context, subCtx subagents.Context, req subagents.Request) (subagents.Result, error) {
		return subagents.Result{Output: strings.Repeat("x", subagentOutputLimit+100)}, errors.New("boom")
	})); err != nil {
		t.Fatalf("register worker: %v", err)
	}

	var (
		mu     sync.Mutex
		events []hooks.Event
		done   = make(chan hooks.SubagentCompletePayload, 1)
	)
	exec := hooks.NewExecutor(hooks.WithMiddleware(func(next hooks.MiddlewareHandler) hooks.MiddlewareHandler {
		return func(ctx context.Context, evt hooks.Event) error {
			if evt.Type == hooks.SubagentComplete {
				mu.Lock()
				events = append(events, evt)
				mu.Unlock()
				if payload, ok := evt.Payload.(hooks.SubagentCompletePayload); ok {
					select {
					case done <- payload:
					default:
					}
				}
			}
			return next(ctx, evt)
		}
	}))

	rt := &Runtime{
		opts:      Options{subMgr: mgr},
		histories: newHistoryStore(4, nil),
		hooks:     exec,
	}
	rt.bindSubagentCallbacks()

	history, err := rt.histories.Get("sess")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	history.Append(message.Message{Role: "user", Content: "start"})

	taskID, err := mgr.DispatchAsync(subagents.WithContext(context.Background(), subagents.Context{SessionID: "sess"}), "worker", "inspect repo")
	if err != nil {
		t.Fatalf("DispatchAsync: %v", err)
	}

	var payload hooks.SubagentCompletePayload
	select {
	case payload = <-done:
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for subagent complete event")
	}

	if payload.TaskID != taskID {
		t.Fatalf("payload.TaskID = %q, want %q", payload.TaskID, taskID)
	}
	if payload.Name != "worker" || payload.Status != "error" || payload.Error != "boom" {
		t.Fatalf("unexpected payload: %+v", payload)
	}
	if len(payload.Output) != subagentOutputLimit {
		t.Fatalf("payload output len = %d, want %d", len(payload.Output), subagentOutputLimit)
	}

	deadline := time.Now().Add(time.Second)
	for history.Len() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if history.Len() != 2 {
		t.Fatalf("history len = %d, want 2", history.Len())
	}

	last, ok := history.Last()
	if !ok {
		t.Fatal("expected injected history message")
	}
	if last.Role != "user" {
		t.Fatalf("last role = %q, want user", last.Role)
	}
	// 输出超限被截断：注入内容须含截断标记、截断后的输出前缀与错误信息；
	// 截断标记插在 Output 与 Error 之间，故分段断言而非整体前缀匹配。
	if !strings.Contains(last.Content, "[Subagent Result: worker]\nTask: inspect repo\nStatus: error\nOutput: ") ||
		!strings.Contains(last.Content, strings.Repeat("x", subagentOutputLimit)) ||
		!strings.Contains(last.Content, "已截断") ||
		!strings.Contains(last.Content, "\nError: boom") {
		t.Fatalf("unexpected summary content: %q", tailOf(last.Content, 300))
	}
	if last.Metadata["api.synthetic"] != true || last.Metadata["api.synthetic_type"] != "subagent_result" {
		t.Fatalf("missing synthetic marker: %+v", last.Metadata)
	}

	status, err := mgr.TaskStatus(taskID)
	if err != nil {
		t.Fatalf("TaskStatus: %v", err)
	}
	if status.State != subagents.StatusError || status.Error != "boom" {
		t.Fatalf("unexpected task status: %+v", status)
	}

	mu.Lock()
	count := len(events)
	mu.Unlock()
	if count != 1 {
		t.Fatalf("SubagentComplete events = %d, want 1", count)
	}
}

func TestRuntimeCanDisableSubagentSummaryInjection(t *testing.T) {
	t.Parallel()

	mgr := subagents.NewManager()
	if err := mgr.Register(subagents.Definition{Name: "worker"}, subagents.HandlerFunc(func(ctx context.Context, subCtx subagents.Context, req subagents.Request) (subagents.Result, error) {
		return subagents.Result{Output: "done"}, nil
	})); err != nil {
		t.Fatalf("register worker: %v", err)
	}

	rt := &Runtime{
		opts:      Options{DisableSubagentSummary: true, subMgr: mgr},
		histories: newHistoryStore(4, nil),
		hooks:     hooks.NewExecutor(),
	}
	rt.bindSubagentCallbacks()

	history, err := rt.histories.Get("sess")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	history.Append(message.Message{Role: "user", Content: "start"})

	taskID, err := mgr.DispatchAsync(subagents.WithContext(context.Background(), subagents.Context{SessionID: "sess"}), "worker", "inspect repo")
	if err != nil {
		t.Fatalf("DispatchAsync: %v", err)
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		status, err := mgr.TaskStatus(taskID)
		if err == nil && (status.State == subagents.StatusSuccess || status.State == subagents.StatusError) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if history.Len() != 1 {
		t.Fatalf("history len = %d, want 1 when summary injection disabled", history.Len())
	}
}

// TestFormatSubagentResultMessage_ResumeGuidanceOnlyWithSubSessionID 验证注入主会话
// 的失败结果消息：带子会话 ID 时附续跑指引（失败子会话历史已保留，模型凭 ID
// 追问续跑），空 ID（subMgr 链 task id 语义不同时复用本函数）不附——指引凭空
// 出现会让模型去追问一个不存在的子会话。
func TestFormatSubagentResultMessage_ResumeGuidanceOnlyWithSubSessionID(t *testing.T) {
	withID := formatSubagentResultMessage("analyzer", "task", "error", "out", "boom", "test-session-sub-abc")
	if !strings.Contains(withID, "\nError: boom") {
		t.Fatalf("error line missing: %s", withID)
	}
	if !strings.Contains(withID, "Resume:") || !strings.Contains(withID, "test-session-sub-abc") {
		t.Fatalf("resume guidance missing with sub session id: %s", withID)
	}

	withoutID := formatSubagentResultMessage("analyzer", "task", "error", "out", "boom", "")
	if strings.Contains(withoutID, "Resume:") {
		t.Fatalf("resume guidance should be omitted without sub session id: %s", withoutID)
	}
}
