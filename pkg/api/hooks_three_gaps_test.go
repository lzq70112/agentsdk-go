package api

import (
	"context"
	"strings"
	"testing"

	hooks "github.com/lzq70112/agentsdk-go/pkg/hooks"
	"github.com/lzq70112/agentsdk-go/pkg/message"
)

// 票 01 三缺：prompt/agent 型 hook、PreToolUse ask/allow 决议消费、
// additionalContext 注入的测试覆盖。

// hookJSON 拼一段 hookSpecificOutput JSON（避免测试脚本里的引号转义问题）。
func hookJSON(event, field, value string) string {
	return `{"hookSpecificOutput":{"hookEventName":"` + event + `","` + field + `":"` + value + `"}}`
}

// hookScript 生成把 JSON 打到 stdout 的测试脚本内容（unix/win 双构型）。
func hookScript(json string) (string, string) {
	return "#!/bin/sh\nprintf '" + json + "'\n", "@echo " + json + "\r\n"
}

func newPromptHookExecutor(decision string) *hooks.Executor {
	exec := hooks.NewExecutor(hooks.WithPromptRunner(func(_ context.Context, hookPrompt, payloadJSON, _ string) (string, error) {
		if !strings.Contains(payloadJSON, "Echo") {
			return "", context.Canceled
		}
		return hookJSON("PreToolUse", "permissionDecision", decision), nil
	}))
	exec.Register(hooks.ShellHook{
		Event:    hooks.PreToolUse,
		HookType: "prompt",
		Prompt:   "decide",
		Name:     "test:prompt",
	})
	return exec
}

// TestPromptHookRunsViaPromptRunner 守住 prompt 型 hook 注册与执行：不再
// 静默 skip，模型输出按 hook JSON 解析进决议链。
func TestPromptHookRunsViaPromptRunner(t *testing.T) {
	t.Parallel()
	adapter := &runtimeHookAdapter{executor: newPromptHookExecutor("deny")}
	_, err := adapter.PreToolUse(context.Background(), hooks.ToolUsePayload{
		Name:   "Echo",
		Params: map[string]any{"k": "v"},
	})
	if err == nil || !strings.Contains(err.Error(), ErrToolUseDenied.Error()) {
		t.Fatalf("expected deny from prompt hook, got %v", err)
	}
}

// TestPromptHookWithoutRunnerIsDiagnosable 守住未装配 PromptRunner 时报可
// 诊断错误（不静默 skip）。
func TestPromptHookWithoutRunnerIsDiagnosable(t *testing.T) {
	t.Parallel()
	exec := hooks.NewExecutor()
	exec.Register(hooks.ShellHook{Event: hooks.PreToolUse, HookType: "prompt", Prompt: "decide", Name: "test:prompt"})
	adapter := &runtimeHookAdapter{executor: exec}
	_, err := adapter.PreToolUse(context.Background(), hooks.ToolUsePayload{Name: "Echo"})
	if err == nil || !strings.Contains(err.Error(), "prompt runner") {
		t.Fatalf("expected diagnosable error, got %v", err)
	}
}

// TestPreToolUseHookAllowBypassesModeApproval 守住 allow 决议：mode 档位判定
// 需审批时，hook allow 使本次调用免审批直通（经载具消费）。
func TestPreToolUseHookAllowBypassesModeApproval(t *testing.T) {
	t.Parallel()
	json := hookJSON("PreToolUse", "permissionDecision", "allow")
	exec := hooks.NewExecutor()
	exec.Register(hooks.ShellHook{
		Event:   hooks.PreToolUse,
		Command: writeScript(t, t.TempDir(), "allow.sh", shScript(hookScript(json))),
	})
	adapter := &runtimeHookAdapter{executor: exec}
	carrier := &hookRunCarrier{}
	ctx := withHookCarrier(context.Background(), carrier)
	params, err := adapter.PreToolUse(ctx, hooks.ToolUsePayload{Name: "Bash", Params: map[string]any{"command": "ls"}})
	if err != nil {
		t.Fatalf("pre tool use: %v", err)
	}
	if !carrier.allow {
		t.Fatal("expected carrier.allow set by hook allow decision")
	}
	if params == nil {
		t.Fatal("params must pass through")
	}
}

// TestPreToolUseHookAskUsesApprovalBridge 守住 ask 决议：走载具审批桥，
// 批准置 askApproved，拒绝走 ErrToolUseDenied。
func TestPreToolUseHookAskUsesApprovalBridge(t *testing.T) {
	t.Parallel()
	json := hookJSON("PreToolUse", "permissionDecision", "ask")
	dir := t.TempDir()
	exec := hooks.NewExecutor()
	exec.Register(hooks.ShellHook{
		Event:   hooks.PreToolUse,
		Command: writeScript(t, dir, "ask.sh", shScript(hookScript(json))),
	})
	adapter := &runtimeHookAdapter{executor: exec}

	carrier := &hookRunCarrier{approval: func(string, map[string]any) (bool, error) { return true, nil }}
	if _, err := adapter.PreToolUse(withHookCarrier(context.Background(), carrier), hooks.ToolUsePayload{Name: "Bash"}); err != nil {
		t.Fatalf("approved ask should pass: %v", err)
	}
	if !carrier.askApproved || !carrier.ask {
		t.Fatalf("expected ask flags set, carrier=%+v", carrier)
	}

	denied := &hookRunCarrier{approval: func(string, map[string]any) (bool, error) { return false, nil }}
	if _, err := adapter.PreToolUse(withHookCarrier(context.Background(), denied), hooks.ToolUsePayload{Name: "Bash"}); err == nil || !strings.Contains(err.Error(), ErrToolUseDenied.Error()) {
		t.Fatalf("rejected ask should deny, got %v", err)
	}

	// 无审批桥：ask 即拒（不静默放行）。
	if _, err := adapter.PreToolUse(context.Background(), hooks.ToolUsePayload{Name: "Bash"}); err == nil || !strings.Contains(err.Error(), ErrToolUseDenied.Error()) {
		t.Fatalf("ask without bridge should deny, got %v", err)
	}
}

// TestPostToolUseAdditionalContextCollected 守住 additionalContext 收集：
// PostToolUse hook 输出经载具回传。
func TestPostToolUseAdditionalContextCollected(t *testing.T) {
	t.Parallel()
	json := hookJSON("PostToolUse", "additionalContext", "ctx-from-hook")
	exec := hooks.NewExecutor()
	exec.Register(hooks.ShellHook{
		Event:   hooks.PostToolUse,
		Command: writeScript(t, t.TempDir(), "ctx.sh", shScript(hookScript(json))),
	})
	adapter := &runtimeHookAdapter{executor: exec}
	carrier := &hookRunCarrier{}
	if err := adapter.PostToolUse(withHookCarrier(context.Background(), carrier), hooks.ToolResultPayload{Name: "Bash"}); err != nil {
		t.Fatalf("post tool use: %v", err)
	}
	if len(carrier.additionalContext) != 1 || carrier.additionalContext[0] != "ctx-from-hook" {
		t.Fatalf("additionalContext = %v", carrier.additionalContext)
	}
}

// TestUserPromptSubmitAdditionalContextInjected 守住回合入口注入：
// UserPromptSubmit hook 的 additionalContext 以 system-reminder 落历史。
func TestUserPromptSubmitAdditionalContextInjected(t *testing.T) {
	t.Parallel()
	json := hookJSON("UserPromptSubmit", "additionalContext", "ups-ctx")
	exec := hooks.NewExecutor()
	exec.Register(hooks.ShellHook{
		Event:   hooks.UserPromptSubmit,
		Command: writeScript(t, t.TempDir(), "ups.sh", shScript(hookScript(json))),
	})
	adapter := &runtimeHookAdapter{executor: exec}
	rt := &Runtime{}
	prep := preparedRun{
		ctx:        context.Background(),
		prompt:     "hi",
		history:    message.NewHistory(),
		normalized: Request{SessionID: "s-ups-ctx"},
	}
	rt.emitTurnEntryHooks(context.Background(), adapter, prep)
	msgs := prep.history.All()
	found := false
	for _, m := range msgs {
		if strings.Contains(m.Content, "ups-ctx") && strings.Contains(m.Content, "<system-reminder>") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected system-reminder injection, msgs=%+v", msgs)
	}
}
