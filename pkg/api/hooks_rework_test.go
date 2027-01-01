package api

import (
	"context"
	"strings"
	"testing"
	"time"

	hooks "github.com/lzq70112/agentsdk-go/pkg/hooks"
	"github.com/lzq70112/agentsdk-go/pkg/config"
	"github.com/lzq70112/agentsdk-go/pkg/model"
)

// 票 01 回炉补修的测试：①agent 型 hook 走真子代理；②additionalContext 的
// settings→New(Run) 端到端断言。

// hookEchoCommand 生成把 JSON 打到 stdout 的 hook 命令（unix/win 双构型，
// 复用 hooks_adapter_test 的 writeScript/shScript）。
func hookEchoCommand(t *testing.T, json string) string {
	t.Helper()
	return writeScript(t, t.TempDir(), "hook.sh", shScript(
		"#!/bin/sh\nprintf '"+json+"'\n",
		"@echo "+json+"\r\n",
	))
}

// TestAgentHookDispatchesRealSubagent 守住回炉项①：agent 型 PreToolUse hook
// 触发时经 subagentTool 派发真子代理（子代理收到 [Subtask] 指令），其 JSON
// 决议进 PreToolUse 链（deny 生效）。
func TestAgentHookDispatchesRealSubagent(t *testing.T) {
	t.Parallel()
	mm := &recordingMockModel{}
	// 子代理（agent hook）返回 deny 决议 JSON；deny 在首主模型调用前拒绝工具。
	mm.responses = []model.Response{
		{Message: model.Message{Role: "assistant", Content:
		`{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"agent-hook-says-no"}}`}, StopReason: "end_turn"},
		{Message: model.Message{Role: "assistant", Content: "done"}, StopReason: "end_turn"},
	}
	rt, err := New(context.Background(), Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "main",
		EnabledBuiltinTools: []string{"subagent"},
		SettingsOverrides:   &config.Settings{},
		AutoCompact:         CompactConfig{Enabled: false},
		HookTimeout:         30 * time.Second,
	})
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	defer rt.Close()
	rt.hooks.Register(hooks.ShellHook{
		Event:    hooks.PreToolUse,
		HookType: "agent",
		Prompt:   "decide",
		Name:     "test:agent-hook",
	})
	carrier := &hookRunCarrier{}
	adapter := &runtimeHookAdapter{executor: rt.hooks, recorder: defaultHookRecorder()}
	hookCtx := withHookCarrier(WithToolSessionID(context.Background(), "s-agent-hook-direct"), carrier)
	_, preErr := adapter.PreToolUse(hookCtx, hooks.ToolUsePayload{Name: "Bash", Params: map[string]any{"command": "ls"}})
	if preErr == nil || !strings.Contains(preErr.Error(), ErrToolUseDenied.Error()) {
		t.Fatalf("expected deny from agent hook subagent, got %v", preErr)
	}
	// 子代理确实被派发：模型收到 [Subtask] 委派消息。
	found := false
	for _, req := range mm.snapshotCalls() {
		for _, m := range req.Messages {
			if strings.Contains(m.Content, "[Subtask]") && strings.Contains(m.Content, "decide") {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("expected [Subtask] delegation message in subagent model call")
	}
}

// TestAgentHookWithoutSubagentToolDiagnosable 守住：未启用 subagent 工具时，
// agent 型 hook 触发报可诊断错误（不静默退化为 prompt 型）。
func TestAgentHookWithoutSubagentToolDiagnosable(t *testing.T) {
	t.Parallel()
	rt, err := New(context.Background(), Options{
		ModelFactory: recordingMockModelFactory{model: &recordingMockModel{}},
		ProjectRoot:  t.TempDir(),
		SystemPrompt: "main",
		// 未启用 subagent → newHookExecutor 收到 nil subagent → 无 AgentRunner。
		EnabledBuiltinTools: []string{"bash"},
		SettingsOverrides:   &config.Settings{},
		AutoCompact:         CompactConfig{Enabled: false},
	})
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	defer rt.Close()
	rt.hooks.Register(hooks.ShellHook{
		Event:    hooks.PreToolUse,
		HookType: "agent",
		Prompt:   "decide",
		Name:     "test:agent-hook",
	})
	adapter := &runtimeHookAdapter{executor: rt.hooks}
	_, err = adapter.PreToolUse(context.Background(), hooks.ToolUsePayload{Name: "Bash"})
	if err == nil || !strings.Contains(err.Error(), "agent runner") {
		t.Fatalf("expected diagnosable agent-runner error, got %v", err)
	}
}

// TestAdditionalContextEndToEnd 守住回炉项②：settings 配 UserPromptSubmit
// command hook 返回 additionalContext → New(Run) → 模型可见历史含
// system-reminder 合成消息（整链：settings 解析→注册→触发→注入）。
func TestAdditionalContextEndToEnd(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	mm := &recordingMockModel{}
	mm.responses = []model.Response{
		{Message: model.Message{Role: "assistant", Content: "done"}, StopReason: "end_turn"},
	}
	upsJSON := `{"hookSpecificOutput":{"hookEventName":"UserPromptSubmit","additionalContext":"e2e-ups-context"}}`
	rt, err := New(ctx, Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "main",
		EnabledBuiltinTools: []string{"bash"},
		SettingsOverrides: &config.Settings{
			Hooks: &config.HooksConfig{
				UserPromptSubmit: []config.HookMatcherEntry{{
					Matcher: "",
					Hooks:   []config.HookDefinition{{Type: "command", Command: hookEchoCommand(t, upsJSON)}},
				}},
			},
		},
		AutoCompact: CompactConfig{Enabled: false},
	})
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	defer rt.Close()
	if _, err := rt.Run(ctx, Request{SessionID: "s-e2e-ctx", Prompt: "hello"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	// 模型可见历史：最后一次模型请求的 Messages 里应含 system-reminder 注入。
	if len(mm.snapshotCalls()) == 0 {
		t.Fatal("no model calls")
	}
	last := mm.snapshotCalls()[len(mm.snapshotCalls())-1]
	found := false
	for _, m := range last.Messages {
		if strings.Contains(m.Content, "<system-reminder>") && strings.Contains(m.Content, "e2e-ups-context") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected ups additionalContext in model-visible history, msgs=%d", len(last.Messages))
	}
}
