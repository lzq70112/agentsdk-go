package api

// 票 07（gap-fix）：hooks 桥接与 options 单测。覆盖 #16 SessionStart 接线、
// #24 modelHint 消费 + 非法 matcher 日志、#53 Timeout/ErrConcurrentExecution。

import (
	"context"
	"errors"
	"testing"
	"time"

	hooks "github.com/lzq70112/agentsdk-go/pkg/hooks"
	config "github.com/lzq70112/agentsdk-go/pkg/config"
	"github.com/lzq70112/agentsdk-go/pkg/model"
)

// #16：Run 启动时 SessionStart hook 被发布，载荷携带会话 ID。
func TestSessionStartHookFiresOnRun(t *testing.T) {
	mdl := &stubModel{responses: []*model.Response{{Message: model.Message{Role: "assistant", Content: "ok"}}}}
	rt, err := New(context.Background(), Options{Model: mdl, ProjectRoot: newClaudeProject(t)})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer rt.Close()
	_ = &hookRecorder{}
	// 用 recorder 侧断言：SessionStart 事件经 prep.recorder 录制进响应载荷。
	resp, err := rt.Run(context.Background(), Request{SessionID: "s-ss", Prompt: "hi"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	found := false
	for _, evt := range resp.HookEvents {
		if evt.Type == hooks.SessionStart {
			found = true
			if p, ok := evt.Payload.(hooks.SessionStartPayload); !ok || p.SessionID != "s-ss" {
				t.Fatalf("unexpected SessionStart payload: %+v", evt.Payload)
			}
		}
	}
	if !found {
		t.Fatalf("expected SessionStart event in response HookEvents, got %v", resp.HookEvents)
	}
}

// #24：hookDef.Model 经 PromptRunner 的 modelHint 落到请求 Model 字段。
func TestHookModelHintConsumed(t *testing.T) {
	var gotModel string
	mdl := &captureModel{onRequest: func(req model.Request) { gotModel = req.Model }}
	opts := Options{Model: mdl}
	settings := configSettingsWithHooks(t, "PreToolUse", "model-sonnet-4-5")
	exec := newHookExecutor(opts, settings, nil)
	if exec == nil {
		t.Fatal("expected executor")
	}
	results, err := exec.Execute(context.Background(), hooks.Event{
		Type:    hooks.PreToolUse,
		Payload: hooks.ToolUsePayload{Name: "Bash", Params: map[string]any{"command": "echo hi"}},
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	_ = results
	if gotModel == "" {
		t.Fatalf("expected prompt hook request issued with model hint")
	}
	if gotModel != "model-sonnet-4-5" {
		t.Fatalf("expected request model = model-sonnet-4-5 (hookDef.Model), got %q", gotModel)
	}
}

// #24：非法 matcher 丢弃 entry 时记录 warn 日志（不静默）。
func TestInvalidMatcherLogsWarning(t *testing.T) {
	var logged []string
	restore := captureRuntimeLogger(t, &logged)
	defer restore()
	settings := configSettingsWithHooks(t, "PreToolUse", "model-x")
	settings.Hooks.PreToolUse[0].Matcher = "invalid(matcher!"
	hooksList := buildSettingsHooks(settings, "")
	if len(hooksList) != 0 {
		t.Fatalf("expected invalid matcher entry dropped, got %d", len(hooksList))
	}
	if len(logged) == 0 {
		t.Fatalf("expected warn log for invalid matcher, got none")
	}
}

// #53：同会话并发 Run 返回 ErrConcurrentExecution。
func TestConcurrentRunReturnsErrConcurrentExecution(t *testing.T) {
	mdl := &blockingModel{}
	rt, err := New(context.Background(), Options{Model: mdl, ProjectRoot: newClaudeProject(t)})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer rt.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = rt.Run(context.Background(), Request{SessionID: "s-lock", Prompt: "first"})
	}()
	// 等首回合登记为在途回合。
	deadline := time.After(5 * time.Second)
	for {
		if rt.hasActiveRun("s-lock") {
			break
		}
		select {
		case <-deadline:
			t.Fatal("first run never became active")
		case <-time.After(10 * time.Millisecond):
		}
	}
	_, err = rt.Run(context.Background(), Request{SessionID: "s-lock", Prompt: "second"})
	if !errors.Is(err, ErrConcurrentExecution) {
		t.Fatalf("expected ErrConcurrentExecution, got %v", err)
	}
	// 首回合模型挂在 ctx 上（blockCh 已被 Complete 阻塞消费），取消 rt 让其收尾。
	rt.CancelSession("s-lock")
	<-done
}

// #53：Options.Timeout 消费为单回合 deadline，到点回合带 ctx 错误收尾。
func TestOptionsTimeoutBoundsTurn(t *testing.T) {
	mdl := &blockingModel{}
	rt, err := New(context.Background(), Options{Model: mdl, ProjectRoot: newClaudeProject(t), Timeout: 100 * time.Millisecond})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer rt.Close()
	start := time.Now()
	_, err = rt.Run(context.Background(), Request{SessionID: "s-timeout", Prompt: "hi"})
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("turn not bounded by Timeout: took %v", elapsed)
	}
}

func configSettingsWithHooks(t *testing.T, event, hookModel string) *config.Settings {
	t.Helper()
	return &config.Settings{
		Hooks: &config.HooksConfig{
			PreToolUse: []config.HookMatcherEntry{{
				Matcher: "Bash",
				Hooks: []config.HookDefinition{{
					Type:   "prompt",
					Prompt: "decide",
					Model:  hookModel,
				}},
			}},
		},
	}
}

type captureModel struct {
	onRequest func(model.Request)
}

func (c *captureModel) Complete(ctx context.Context, req model.Request) (*model.Response, error) {
	if c.onRequest != nil {
		c.onRequest(req)
	}
	return &model.Response{Message: model.Message{Role: "assistant", Content: "{\"decision\":\"allow\"}"}}, nil
}

func (c *captureModel) CompleteStream(ctx context.Context, req model.Request, cb model.StreamHandler) error {
	resp, err := c.Complete(ctx, req)
	if err != nil {
		return err
	}
	return cb(model.StreamResult{Final: true, Response: resp})
}

type blockingModel struct{}

func (b *blockingModel) Complete(ctx context.Context, req model.Request) (*model.Response, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (b *blockingModel) CompleteStream(ctx context.Context, req model.Request, cb model.StreamHandler) error {
	resp, err := b.Complete(ctx, req)
	if err != nil {
		return err
	}
	return cb(model.StreamResult{Final: true, Response: resp})
}

