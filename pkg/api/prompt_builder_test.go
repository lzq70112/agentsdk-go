package api

import (
	"context"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/model"
)

func TestSystemPromptBuilderBuildOrdersByPriority(t *testing.T) {
	t.Parallel()

	builder := NewSystemPromptBuilder()
	builder.AddSection("tools", "tools", 30)
	builder.AddSection("rules", "rules", 10)
	builder.AddSection("skills", "skills", 20)

	got := builder.Build()
	if got != "rules\n\nskills\n\ntools" {
		t.Fatalf("unexpected build order: %q", got)
	}
}

func TestRuntimeUsesInjectedSystemPromptBuilder(t *testing.T) {
	t.Parallel()

	root := newClaudeProject(t)
	builder := NewSystemPromptBuilder()
	builder.AddSection("custom", "custom-section", 20)
	builder.AddSection(SystemPromptSectionIdentity, "identity-section", SystemPromptPriorityIdentity)

	mdl := &stubModel{responses: []*model.Response{{Message: model.Message{Role: "assistant", Content: "ok"}}}}
	rt, err := New(context.Background(), Options{
		ProjectRoot:         root,
		Model:               mdl,
		SystemPromptBuilder: builder,
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if _, err := rt.Run(context.Background(), Request{Prompt: "hello"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(mdl.requests) == 0 {
		t.Fatal("expected model request")
	}
	if !strings.Contains(mdl.requests[0].System, "identity-section") || !strings.Contains(mdl.requests[0].System, "custom-section") {
		t.Fatalf("builder content missing from system prompt: %q", mdl.requests[0].System)
	}
	if strings.Index(mdl.requests[0].System, "identity-section") > strings.Index(mdl.requests[0].System, "custom-section") {
		t.Fatalf("unexpected section order: %q", mdl.requests[0].System)
	}
}

// TestSessionSystemPromptExtraPerSession 验证会话环境附加段契约：钩子按会话
// 现读并追加到该会话每次模型调用的 system prompt，其他会话看不到——宿主
// 由此把会话级常量（工作目录/临时目录）放进 system prompt 层，替代随每条
// user 消息重复注入。钩子对每回合重新求值，无 SessionID 的调用不触发。
func TestSessionSystemPromptExtraPerSession(t *testing.T) {
	t.Parallel()

	root := newClaudeProject(t)
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", Content: "ok"}},
		{Message: model.Message{Role: "assistant", Content: "ok"}},
	}}
	rt, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       mdl,
		SessionSystemPromptExtra: func(sessionID string) string {
			return "env-for-" + sessionID
		},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if _, err := rt.Run(context.Background(), Request{SessionID: "sess-a", Prompt: "hi"}); err != nil {
		t.Fatalf("run a: %v", err)
	}
	if _, err := rt.Run(context.Background(), Request{SessionID: "sess-b", Prompt: "hi"}); err != nil {
		t.Fatalf("run b: %v", err)
	}
	if len(mdl.requests) < 2 {
		t.Fatalf("expected 2 model requests, got %d", len(mdl.requests))
	}
	sysA, sysB := mdl.requests[0].System, mdl.requests[1].System
	if !strings.Contains(sysA, "env-for-sess-a") || strings.Contains(sysA, "env-for-sess-b") {
		t.Fatalf("session a prompt should carry only its own env extra: %q", sysA)
	}
	if !strings.Contains(sysB, "env-for-sess-b") || strings.Contains(sysB, "env-for-sess-a") {
		t.Fatalf("session b prompt should carry only its own env extra: %q", sysB)
	}
}
