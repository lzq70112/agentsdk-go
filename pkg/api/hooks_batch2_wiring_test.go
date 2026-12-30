package api

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	hooks "github.com/lzq70112/agentsdk-go/pkg/hooks"
	"github.com/lzq70112/agentsdk-go/pkg/middleware"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
	toolbuiltin "github.com/lzq70112/agentsdk-go/pkg/tool/builtin"
)

// 票 05：hooks 事件面扩展第二批的触发点接线测试。每个事件一条，验证事件在
// 真实触发点发出且能被 recorder 捕获。

func findPayloadEvent[T any](rec *hookRecorder, typ hooks.EventType) (*hooks.Event, T) {
	for i := range rec.events {
		if rec.events[i].Type == typ {
			p, _ := rec.events[i].Payload.(T)
			return &rec.events[i], p
		}
	}
	return nil, *new(T)
}

func countEvent(rec *hookRecorder, typ hooks.EventType) int {
	n := 0
	for _, evt := range rec.events {
		if evt.Type == typ {
			n++
		}
	}
	return n
}

func runTurnWithRecorder(t *testing.T, mdl model.Model, rec *hookRecorder, sessionID, prompt string) {
	t.Helper()
	hookAdapter := &runtimeHookAdapter{recorder: rec}
	prep := preparedRun{
		ctx:        context.Background(),
		prompt:     prompt,
		history:    message.NewHistory(),
		normalized: Request{SessionID: sessionID},
		recorder:   rec,
	}
	toolExec := &runtimeToolExecutor{hooks: hookAdapter, history: prep.history, host: "localhost", sessionID: sessionID}
	rt := &Runtime{}
	if _, err := rt.runLoop(prep, mdl, hookAdapter, toolExec, middleware.NewChain(nil), false); err != nil {
		t.Fatalf("runLoop: %v", err)
	}
}

// runTurnOn 在指定 Runtime 上跑一回合（Setup 记账在 Runtime，需复用实例）。
func runTurnOn(t *testing.T, rt *Runtime, mdl model.Model, rec *hookRecorder, sessionID, prompt string) {
	t.Helper()
	hookAdapter := &runtimeHookAdapter{recorder: rec}
	prep := preparedRun{
		ctx:        context.Background(),
		prompt:     prompt,
		history:    message.NewHistory(),
		normalized: Request{SessionID: sessionID},
		recorder:   rec,
	}
	toolExec := &runtimeToolExecutor{hooks: hookAdapter, history: prep.history, host: "localhost", sessionID: sessionID}
	if _, err := rt.runLoop(prep, mdl, hookAdapter, toolExec, middleware.NewChain(nil), false); err != nil {
		t.Fatalf("runLoop: %v", err)
	}
}

// TestHookUserPromptSubmitFiresAtTurnEntry 守住 UserPromptSubmit 接线：回合
// 入口（用户消息落盘后、首次模型调用前）发出，载荷携带原始 prompt。
func TestHookUserPromptSubmitFiresAtTurnEntry(t *testing.T) {
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", Content: "done"}},
	}}
	rec := &hookRecorder{}
	runTurnWithRecorder(t, mdl, rec, "s-ups", "my-turn-prompt")
	if countEvent(rec, hooks.UserPromptSubmit) != 1 {
		t.Fatalf("expected exactly one UserPromptSubmit, got %v", drainEventTypes(rec))
	}
	_, p := findPayloadEvent[hooks.UserPromptSubmitPayload](rec, hooks.UserPromptSubmit)
	if p.Prompt != "my-turn-prompt" {
		t.Fatalf("prompt = %q", p.Prompt)
	}
}

// TestHookSetupFiresOncePerSession 守住 Setup 接线：会话首个回合发出一次，
// 后续回合不再发。
func TestHookSetupFiresOncePerSession(t *testing.T) {
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", Content: "a"}},
		{Message: model.Message{Role: "assistant", Content: "b"}},
	}}
	rec := &hookRecorder{}
	// Setup 记账在 Runtime（setupEmitted）：同一 runtime 复跑两回合才验证
	// "首回合一次、后续不再发"。测试需自定义 runtime 时直接内联 runLoop。
	rt := &Runtime{setupEmitted: map[string]bool{}}
	runTurnOn(t, rt, mdl, rec, "s-setup", "one")
	runTurnOn(t, rt, mdl, rec, "s-setup", "two")
	if n := countEvent(rec, hooks.Setup); n != 1 {
		t.Fatalf("expected exactly one Setup, got %d in %v", n, drainEventTypes(rec))
	}
	// 另一会话独立计一次。
	rec2 := &hookRecorder{}
	runTurnWithRecorder(t, mdl, rec2, "s-setup-2", "other")
	if n := countEvent(rec2, hooks.Setup); n != 1 {
		t.Fatalf("second session expected one Setup, got %d", n)
	}
}

// TestHookPostToolUseFailureFiresOnToolError 守住 PostToolUseFailure 接线：
// 工具执行失败分支发出，载荷携带错误；成功调用不发失败事件。
func TestHookPostToolUseFailureFiresOnToolError(t *testing.T) {
	reg := tool.NewRegistry()
	if err := reg.Register(&failingTool{err: errors.New("boom failed")}); err != nil {
		t.Fatalf("register: %v", err)
	}
	rec := &hookRecorder{}
	hookAdapter := &runtimeHookAdapter{recorder: rec}
	toolExec := &runtimeToolExecutor{executor: tool.NewExecutor(reg, nil), hooks: hookAdapter, history: message.NewHistory(), host: "localhost", sessionID: "s-fail"}
	if _, err := toolExec.Execute(context.Background(), model.ToolCall{ID: "c1", Name: "fail", Arguments: map[string]any{}}); err == nil {
		t.Fatal("expected tool error")
	}
	_, p := findPayloadEvent[hooks.ToolResultPayload](rec, hooks.PostToolUseFailure)
	if p.Err == nil || !strings.Contains(p.Err.Error(), "boom") {
		t.Fatalf("payload = %+v", p)
	}
}

// TestHookPostToolBatchFiresAfterBatch 守住 PostToolBatch 接线：批次执行完毕
// 后发出一条事件，载荷汇总调用数与失败数。
func TestHookPostToolBatchFiresAfterBatch(t *testing.T) {
	rec := &hookRecorder{}
	toolExec := &runtimeToolExecutor{executor: tool.NewExecutor(tool.NewRegistry(), nil), hooks: &runtimeHookAdapter{recorder: rec}, history: message.NewHistory(), host: "localhost", sessionID: "s-batch"}
	toolExec.recordBatch([]model.ToolCall{
		{ID: "b1", Name: "echo", Arguments: map[string]any{}},
		{ID: "b2", Name: "fail", Arguments: map[string]any{}},
	}, 1)
	_, p := findPayloadEvent[hooks.ToolBatchPayload](rec, hooks.PostToolBatch)
	if p.Count != 2 || p.Failed != 1 {
		t.Fatalf("payload = %+v", p)
	}
	if len(p.ToolNames) != 2 || p.ToolNames[0] != "echo" {
		t.Fatalf("names = %v", p.ToolNames)
	}
}

// TestHookCwdChangedFiresOnBashCd 守住 CwdChanged 接线：bash 会话持久 cwd
// 变化时发出事件（from≠to 才发），载荷携带前后目录。
func TestHookCwdChangedFiresOnBashCd(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	rec := &hookRecorder{}
	bash := toolbuiltin.NewBashToolWithRoot(dir)
	bash.AllowShellMetachars(true)
	reg := tool.NewRegistry()
	if err := reg.Register(bash); err != nil {
		t.Fatalf("register bash: %v", err)
	}
	// 票 05：cwd 变化经 bash 回调 → publish 进 recorder（独立 Executor 直连
	// 时 hooks 装配在测试侧，回调在此桥接）。
	hookAdapter := &runtimeHookAdapter{recorder: rec}
	bash.SetCwdChanged(func(sessionID, from, to string) {
		_ = hookAdapter.publish(hooks.Event{Type: hooks.CwdChanged, Payload: hooks.CwdChangedPayload{
			From:   from,
			To:     to,
			Source: "bash_cd",
		}})
	})
	rtExec := &runtimeToolExecutor{
		executor:  tool.NewExecutor(reg, nil),
		hooks:     hookAdapter,
		history:   message.NewHistory(),
		host:      "localhost",
		sessionID: "s-cwd",
	}
	ctx := context.Background()
	if _, err := rtExec.Execute(tool.WithSessionID(ctx, "s-cwd"), model.ToolCall{ID: "c1", Name: "bash", Arguments: map[string]any{"command": "cd sub"}}); err != nil {
		t.Fatalf("cd: %v", err)
	}
	_, p := findPayloadEvent[hooks.CwdChangedPayload](rec, hooks.CwdChanged)
	// From 允许为空：会话首次记账时无持久 cwd（票 05 语义）。
	if p.To == "" || p.Source != "bash_cd" {
		t.Fatalf("payload = %+v", p)
	}
	if !strings.HasSuffix(p.To, "sub") {
		t.Fatalf("to = %q, want ...sub", p.To)
	}
	// 目录不变的后续命令不再发事件。
	rec.events = nil
	if _, err := rtExec.Execute(tool.WithSessionID(ctx, "s-cwd"), model.ToolCall{ID: "c2", Name: "bash", Arguments: map[string]any{"command": "echo hi"}}); err != nil {
		t.Fatalf("echo: %v", err)
	}
	if countEvent(rec, hooks.CwdChanged) != 0 {
		t.Fatal("unchanged cwd must not fire CwdChanged")
	}
}

// TestHookInstructionsLoadedFiresOnInjection 守住 InstructionsLoaded 接线：
// 会话 workdir 绑定 AGENTS.md 且内容注入时发出，载荷携带路径。
func TestHookInstructionsLoadedFiresOnInjection(t *testing.T) {
	root := newClaudeProject(t)
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("# rules\nkeep it short"), 0o644); err != nil {
		t.Fatal(err)
	}
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", Content: "done"}},
	}}
	rec := &hookRecorder{}
	prep := preparedRun{
		ctx:        context.Background(),
		prompt:     "hi",
		history:    message.NewHistory(),
		normalized: Request{SessionID: "s-instr"},
		recorder:   rec,
	}
	toolExec := &runtimeToolExecutor{hooks: &runtimeHookAdapter{recorder: rec}, history: prep.history, host: "localhost", sessionID: "s-instr"}
	rt := &Runtime{
		opts: Options{SessionWorkdir: func(string) string { return root }},
	}
	if _, err := rt.runLoop(prep, mdl, &runtimeHookAdapter{recorder: rec, executor: rt.hooks}, toolExec, middleware.NewChain(nil), false); err != nil {
		t.Fatalf("runLoop: %v", err)
	}
	_, p := findPayloadEvent[hooks.InstructionsLoadedPayload](rec, hooks.InstructionsLoaded)
	if p.Path == "" || !strings.HasSuffix(p.Path, "AGENTS.md") || p.Chars == 0 || p.Kind != "agents_md" {
		t.Fatalf("payload = %+v", p)
	}
}
