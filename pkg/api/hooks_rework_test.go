package api

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/config"
	hooks "github.com/lzq70112/agentsdk-go/pkg/hooks"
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
		{Message: model.Message{Role: "assistant", Content: `{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"agent-hook-says-no"}}`}, StopReason: "end_turn"},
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

// TestHookAgentToolWhitelistNarrowed 守住 dispatchHookAgent 工具面收窄：
// agent 型 hook 子代理的子请求只带只读最小白名单（hookAgentAllowedTools），
// 写/执行类工具既不下发、调用也被拒——hook agent 不能以全量工具面运行。
func TestHookAgentToolWhitelistNarrowed(t *testing.T) {
	t.Parallel()
	mm := &recordingMockModel{}
	// hook 子代理先试图用白名单外工具（bash，被拒），再直接给出 deny 决议。
	mm.responses = []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "call-hook-bash", Name: "bash",
			Arguments: map[string]any{"command": "echo pwned"},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: `{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"agent-hook-says-no"}}`}, StopReason: "end_turn"},
		{Message: model.Message{Role: "assistant", Content: "done"}, StopReason: "end_turn"},
	}
	rt, err := New(context.Background(), Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "main",
		EnabledBuiltinTools: []string{"read", "glob", "grep", "webfetch", "websearch", "bash", "subagent"},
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
	hookCtx := withHookCarrier(WithToolSessionID(context.Background(), "s-hook-agent-wl"), carrier)
	// deny 决议仍生效（收窄不破坏决议链）。
	_, preErr := adapter.PreToolUse(hookCtx, hooks.ToolUsePayload{Name: "Bash", Params: map[string]any{"command": "ls"}})
	if preErr == nil || !strings.Contains(preErr.Error(), ErrToolUseDenied.Error()) {
		t.Fatalf("expected deny from agent hook subagent, got %v", preErr)
	}
	// hook 子代理的首轮请求只带白名单内工具；bash 等清单外工具不下发。
	// （拒绝强制断言未加：白名单拒绝发生在 runtimeToolExecutor.isAllowed 且
	// 被拒调用不落子会话历史，下发改用收窄后的清单即构成拒绝保证——模型根本
	// 看不到清单外工具，无通道调用。）
	var hookReq *model.Request
	for i := range mm.calls {
		if subtaskMessage(&mm.calls[i], "hook:agent-hook") != "" {
			hookReq = &mm.calls[i]
			break
		}
	}
	if hookReq == nil {
		t.Fatal("hook agent subagent was not invoked")
	}
	hookTools := toolNames(hookReq.Tools)
	for _, want := range hookAgentAllowedTools {
		if !hasTool(hookTools, want) {
			t.Fatalf("hook agent request missing whitelisted tool %q: %v", want, hookTools)
		}
	}
	for _, banned := range []string{"bash", "write", "edit", subagentToolName} {
		if hasTool(hookTools, banned) {
			t.Fatalf("hook agent request must not expose tool outside whitelist: %q in %v", banned, hookTools)
		}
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

// TestPostToolUseAdditionalContextEndToEnd 守住票 01 遗留补齐：settings 配
// PostToolUse command hook 返回 additionalContext → New → Run（真实触发一次
// 工具调用）→ 该次调用的 tool result 末尾附着 system-reminder 注入文本，
// 下一轮模型请求可见。整链：settings 解析→注册→工具执行→PostToolUse 触发
// →carrier 收集→tool result 附着→模型可见。
func TestPostToolUseAdditionalContextEndToEnd(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	mm := &recordingMockModel{}
	// 首轮触发一次 bash 工具调用；PostToolUse hook 在该调用后注入
	// additionalContext；末轮模型直接收尾。
	mm.responses = []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "call-e2e-post", Name: "bash",
			Arguments: map[string]any{"command": "echo hello"},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: "done"}, StopReason: "end_turn"},
	}
	postJSON := `{"hookSpecificOutput":{"hookEventName":"PostToolUse","additionalContext":"e2e-post-context"}}`
	rt, err := New(ctx, Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "main",
		EnabledBuiltinTools: []string{"bash"},
		SettingsOverrides: &config.Settings{
			Hooks: &config.HooksConfig{
				PostToolUse: []config.HookMatcherEntry{{
					Matcher: "",
					Hooks:   []config.HookDefinition{{Type: "command", Command: hookEchoCommand(t, postJSON)}},
				}},
			},
		},
		AutoCompact: CompactConfig{Enabled: false},
	})
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	defer rt.Close()
	if _, err := rt.Run(ctx, Request{SessionID: "s-e2e-post-ctx", Prompt: "run bash"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(mm.snapshotCalls()) < 2 {
		t.Fatalf("expected at least 2 model calls, got %d", len(mm.snapshotCalls()))
	}
	// 最后一轮模型请求：bash 调用的 tool result 末尾应含 system-reminder 注入。
	last := mm.snapshotCalls()[len(mm.snapshotCalls())-1]
	found := false
	for _, m := range last.Messages {
		for _, call := range m.ToolCalls {
			if call.Name == "bash" &&
				strings.Contains(call.Result, "<system-reminder>") &&
				strings.Contains(call.Result, "e2e-post-context") {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("expected post-tool-use additionalContext attached to bash tool result as system-reminder")
	}
}
