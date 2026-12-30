package api

import (
	"context"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/runtime/skills"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// allowedToolsSkill 构造一个声明 allowed-tools 的 skill（手动注册路径，Handler
// 直接返回带 allowed-tools 的 metadata，模拟 SKILL.md frontmatter 的解析产物）。
func allowedToolsSkill(name string, tools ...string) SkillRegistration {
	meta := map[string]any{}
	if len(tools) > 0 {
		meta["allowed-tools"] = append([]string(nil), tools...)
	}
	return SkillRegistration{
		Definition: skills.Definition{Name: name, Description: "test skill"},
		Handler: skills.HandlerFunc(func(context.Context, skills.ActivationContext) (skills.Result, error) {
			return skills.Result{Skill: name, Output: map[string]any{"body": "skill body"}, Metadata: meta}, nil
		}),
	}
}

// toolResultFor 从模型请求流中提取指定工具调用的 tool result 文本。
func toolResultFor(t *testing.T, mm *recordingMockModel, name string) string {
	t.Helper()
	for _, call := range mm.calls {
		for _, msg := range call.Messages {
			if msg.Role != "tool" {
				continue
			}
			for _, tc := range msg.ToolCalls {
				if tc.Name == name {
					return tc.Result
				}
			}
		}
	}
	t.Fatalf("tool result for %q not found in model requests", name)
	return ""
}

// runScripted 驱动一个会话：模型按 responses 逐轮回放。
func runScripted(t *testing.T, opts Options, sessionID, prompt string, responses ...model.Response) *recordingMockModel {
	t.Helper()
	ctx := context.Background()
	mm := &recordingMockModel{responses: responses}
	opts.ModelFactory = recordingMockModelFactory{model: mm}
	opts.ProjectRoot = t.TempDir()
	opts.AutoCompact = CompactConfig{Enabled: false}
	rt, err := New(ctx, opts)
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	defer rt.Close()
	if _, err := rt.Run(ctx, Request{SessionID: sessionID, Prompt: prompt}); err != nil {
		t.Fatalf("run: %v", err)
	}
	return mm
}

func skillWindowResponses(calls ...model.ToolCall) []model.Response {
	responses := []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{calls[0]}}, StopReason: "tool_use"},
	}
	for i := 1; i < len(calls); i++ {
		responses = append(responses, model.Response{
			Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{calls[i]}}, StopReason: "tool_use",
		})
	}
	responses = append(responses, model.Response{
		Message: model.Message{Role: "assistant", Content: "done"}, StopReason: "end_turn",
	})
	return responses
}

// TestSkillAllowedToolsRestrictsDuringExecution 验证 skill 执行期工具面收窄：
// 声明 allowed-tools: [read, grep] 的 skill 调用后，同回合内 bash 被拒（拒绝
// 原因说明不在清单）、read 直通。语义基准=官方 skills 文档「allowed-tools
// 限制 skill 执行期间可用的工具」。
func TestSkillAllowedToolsRestrictsDuringExecution(t *testing.T) {
	mm := runScripted(t, Options{
		SystemPrompt:        "main",
		EnabledBuiltinTools: []string{"skill", "bash", "read"},
		Skills:              []SkillRegistration{allowedToolsSkill("narrow", "read", "grep")},
	}, "s-narrow", "go",
		skillWindowResponses(
			model.ToolCall{ID: "c1", Name: "skill", Arguments: map[string]any{"command": "narrow"}},
			model.ToolCall{ID: "c2", Name: "bash", Arguments: map[string]any{"command": "echo hi"}},
			model.ToolCall{ID: "c3", Name: "read", Arguments: map[string]any{"file_path": "README.md"}},
		)...,
	)

	bash := toolResultFor(t, mm, "bash")
	if !strings.Contains(bash, "denied") || !strings.Contains(bash, "allowed-tools") {
		t.Fatalf("bash must be denied during skill window with reason, got: %s", bash)
	}
	read := toolResultFor(t, mm, "read")
	if strings.Contains(read, "denied") {
		t.Fatalf("read is in allowed-tools and must pass through, got: %s", read)
	}
}

// TestSkillAllowedToolsEmptyKeepsLegacy 验证 allowed-tools 为空的 skill 行为与
// 现状完全一致（回归红线）：skill 调用后 bash 照常直通。
func TestSkillAllowedToolsEmptyKeepsLegacy(t *testing.T) {
	mm := runScripted(t, Options{
		SystemPrompt:        "main",
		EnabledBuiltinTools: []string{"skill", "bash"},
		Skills:              []SkillRegistration{allowedToolsSkill("free")},
	}, "s-free", "go",
		skillWindowResponses(
			model.ToolCall{ID: "c1", Name: "skill", Arguments: map[string]any{"command": "free"}},
			model.ToolCall{ID: "c2", Name: "bash", Arguments: map[string]any{"command": "echo hi"}},
		)...,
	)

	bash := toolResultFor(t, mm, "bash")
	if strings.Contains(bash, "denied") {
		t.Fatalf("skill without allowed-tools must not narrow the tool face, got: %s", bash)
	}
}

// TestSkillAllowedToolsWindowResetsAfterRun 验证 skill 结束后工具面恢复：声明
// 收窄的 skill 在前一个 Run 生效后，同会话下一个 Run（无 skill 调用）bash 直通。
func TestSkillAllowedToolsWindowResetsAfterRun(t *testing.T) {
	ctx := context.Background()
	sessionID := "s-reset"
	mm := &recordingMockModel{responses: []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{
			{ID: "c1", Name: "skill", Arguments: map[string]any{"command": "narrow"}},
		}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: "run1 done"}, StopReason: "end_turn"},
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{
			{ID: "c2", Name: "bash", Arguments: map[string]any{"command": "echo hi"}},
		}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: "run2 done"}, StopReason: "end_turn"},
	}}
	rt, err := New(ctx, Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "main",
		EnabledBuiltinTools: []string{"skill", "bash"},
		Skills:              []SkillRegistration{allowedToolsSkill("narrow", "read")},
		AutoCompact:         CompactConfig{Enabled: false},
	})
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	defer rt.Close()

	if _, err := rt.Run(ctx, Request{SessionID: sessionID, Prompt: "run one"}); err != nil {
		t.Fatalf("run one: %v", err)
	}
	if _, err := rt.Run(ctx, Request{SessionID: sessionID, Prompt: "run two"}); err != nil {
		t.Fatalf("run two: %v", err)
	}

	bash := toolResultFor(t, mm, "bash")
	if strings.Contains(bash, "denied") {
		t.Fatalf("tool face must be restored after the skill run ends, got: %s", bash)
	}
}

// TestSubagentTool_TypeAllowedToolsNarrowsChildTools 验证 subagent 类型的
// AllowedTools 真实生效：按类型派发的子请求工具面 = 声明清单（清单外工具不下发、
// 不可调用）；对照官方 sub-agents 文档 tools 字段语义。
func TestSubagentTool_TypeAllowedToolsNarrowsChildTools(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{}
	sessionID := "test-session"
	echoName := dummyCustomTool{}.Name()
	mainOpts := Options{
		SystemPrompt:        "you are helpful",
		EnabledBuiltinTools: []string{"read", "write", "grep", "subagent"},
		CustomTools:         []tool.Tool{dummyCustomTool{}},
		AgentTypes: []AgentType{{
			Name:         "explorer",
			Description:  "只读搜索",
			AllowedTools: []string{"read", "grep", echoName},
		}},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	}
	mainOpts.ModelFactory = recordingMockModelFactory{model: mm}
	mainOpts.ProjectRoot = t.TempDir()

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()
	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "ping"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)
	res, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
		"name":        "explorer",
		"instruction": "定位登录逻辑",
		"type":        "explorer",
	})
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if !res.Success {
		t.Fatalf("expected subagent success, got: %s", res.Output)
	}

	childReq := childRequest(mm.calls, "explorer")
	if childReq == nil {
		t.Fatal("subagent runtime was not invoked")
	}
	childTools := toolNames(childReq.Tools)
	for _, want := range []string{"read", "grep", echoName} {
		if !hasTool(childTools, want) {
			t.Fatalf("child runtime missing allowed tool %q, got %v", want, childTools)
		}
	}
	if hasTool(childTools, "write") {
		t.Fatalf("child runtime must not expose tool outside AllowedTools, got %v", childTools)
	}
}
