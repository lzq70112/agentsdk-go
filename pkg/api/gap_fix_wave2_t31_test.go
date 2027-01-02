package api

// 票 T31（gap-fix wave2）：#82 sync Run SessionEnd + FallbackEnabled 三态、
// #83 Fork 并发竞窗 + session_sandbox 基线拒绝原因透出。

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/config"
	hooks "github.com/lzq70112/agentsdk-go/pkg/hooks"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
)

// --- #82：sync Run 退出路径补发 SessionEnd hook（与 RunStream 收尾同语义） ---

// endEventRecorder 捕获 SessionEnd 事件（经 HookMiddleware 观察 Publish 总线，
// 参照 eventRecorder 模式；收尾 defer 在 Run 返回前执行，无并发读）。
type endEventRecorder struct {
	mu     sync.Mutex
	events []hooks.Event
}

func (r *endEventRecorder) middleware() hooks.Middleware {
	return func(next hooks.MiddlewareHandler) hooks.MiddlewareHandler {
		return func(ctx context.Context, evt hooks.Event) error {
			if evt.Type == hooks.SessionEnd {
				r.mu.Lock()
				r.events = append(r.events, evt)
				r.mu.Unlock()
			}
			return next(ctx, evt)
		}
	}
}

func (r *endEventRecorder) endPayloads() []hooks.SessionEndPayload {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]hooks.SessionEndPayload, 0, len(r.events))
	for _, evt := range r.events {
		if p, ok := evt.Payload.(hooks.SessionEndPayload); ok {
			out = append(out, p)
		}
	}
	return out
}

// T31 #82：sync Run 正常结束后 SessionEnd hook 收到回调（reason=completed），
// 修复前 sync 路径不发 SessionEnd（仅 RunStream 收尾发）。
func TestSyncRunEmitsSessionEndHook(t *testing.T) {
	rec := &endEventRecorder{}
	rt, err := New(context.Background(), Options{
		ProjectRoot:    newClaudeProject(t),
		Model:          &stubModel{responses: []*model.Response{{Message: model.Message{Role: "assistant", Content: "ok"}}}},
		HookMiddleware: []hooks.Middleware{rec.middleware()},
		AutoCompact:    CompactConfig{Enabled: false},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer rt.Close()
	if _, err := rt.Run(context.Background(), Request{SessionID: "s-t31-end", Prompt: "hi"}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	ends := rec.endPayloads()
	if len(ends) != 1 {
		t.Fatalf("expected exactly 1 SessionEnd event, got %d", len(ends))
	}
	if ends[0].SessionID != "s-t31-end" || ends[0].Reason != "completed" {
		t.Fatalf("payload = %+v, want session=s-t31-end reason=completed", ends[0])
	}
}

// T31 #82：sync Run 失败路径 SessionEnd reason=error（与 RunStream 收尾语义对齐）。
func TestSyncRunSessionEndReasonError(t *testing.T) {
	rec := &endEventRecorder{}
	rt, err := New(context.Background(), Options{
		ProjectRoot:    newClaudeProject(t),
		Model:          &stubModel{err: errors.New("boom")},
		HookMiddleware: []hooks.Middleware{rec.middleware()},
		AutoCompact:    CompactConfig{Enabled: false},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer rt.Close()
	if _, err := rt.Run(context.Background(), Request{SessionID: "s-t31-err", Prompt: "hi"}); err == nil {
		t.Fatal("expected run error")
	}
	ends := rec.endPayloads()
	if len(ends) != 1 || ends[0].Reason != "error" {
		t.Fatalf("payloads = %+v, want one reason=error", ends)
	}
}

// --- #82：FallbackEnabled 三态——未显式配置时 fallback 不被关闭 ---

// T31 #82：显式配置 Timeout 而未配置 fallback 时，fallback 必须保持默认启用。
// 修复前 bool 零值被当作「显式关闭」，streamStall fallback 被静默关。
func TestStreamStallFallbackDefaultsOnWhenUnset(t *testing.T) {
	cfg := StreamStallConfig{Timeout: 5 * time.Second}.withDefaults()
	if cfg.Timeout != 5*time.Second {
		t.Fatalf("explicit timeout must be preserved, got %v", cfg.Timeout)
	}
	if !cfg.FallbackEnabled {
		t.Fatal("fallback must stay enabled when not explicitly configured")
	}

	// 显式 false 才关闭（三态：未配置 ≠ 显式 false）。
	explicitOff := StreamStallConfig{Timeout: 5 * time.Second, FallbackSet: boolPtr(false)}.withDefaults()
	if explicitOff.FallbackEnabled {
		t.Fatal("explicit FallbackSet=false must disable fallback")
	}
	explicitOn := StreamStallConfig{FallbackSet: boolPtr(true)}.withDefaults()
	if !explicitOn.FallbackEnabled {
		t.Fatal("explicit FallbackSet=true must enable fallback")
	}
}

// T31 #82：settings 配置面同语义——settings 只配 Timeout 时 fallback 不被关闭；
// settings 显式 false 时关闭。
func TestApplyStreamStallFromSettingsFallbackThreeState(t *testing.T) {
	base := Options{}.withDefaults()
	if !base.StreamStall.FallbackEnabled {
		t.Fatal("sanity: default fallback enabled")
	}
	settings := &config.Settings{}
	settings.StreamStall = &config.StreamStallConfig{Timeout: "120s"}
	merged := applyStreamStallFromSettings(base, settings)
	if merged.StreamStall.Timeout != 120*time.Second {
		t.Fatalf("timeout = %v, want 120s", merged.StreamStall.Timeout)
	}
	if !merged.StreamStall.FallbackEnabled {
		t.Fatal("settings 配置 Timeout 而未配置 fallback 时 fallback 不得被零值关闭")
	}
	off := false
	settings.StreamStall.FallbackEnabled = &off
	merged = applyStreamStallFromSettings(base, settings)
	if merged.StreamStall.FallbackEnabled {
		t.Fatal("settings 显式 false 必须关闭 fallback")
	}
}

// --- #83：Fork 并发竞窗——空缓存被 Clear 抽走回合历史 ---

// T31 #83：并发 Fork+Clear 压力下无数据竞争（-race），且竞态后源会话历史
// 重建再 fork，fork 出的会话必须带全部回合历史（修复前 Fork 的快照读取与
// 注册跨锁，Clear 可在中间抽走缓存，fork 空历史）。
func TestForkSession_ConcurrentClearDoesNotLoseHistory(t *testing.T) {
	rt := newTestRuntime(t, staticModel{content: "ok"}, CompactConfig{})
	if _, err := rt.Run(context.Background(), Request{SessionID: "s-fc", Prompt: "turn-1"}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = rt.ForkSession("s-fc") // 竞态下可能报「源会话不存在」，可接受
		}()
		go func() {
			defer wg.Done()
			rt.ClearSession("s-fc")
		}()
	}
	wg.Wait()

	// 竞态后重建源会话历史（Clear 会话终止语义下，新 Run 从干净状态起步），
	// 再 fork 一次：fork 出的会话必须带全回合历史（1 回合 user+assistant=2 条）。
	if _, err := rt.Run(context.Background(), Request{SessionID: "s-fc", Prompt: "turn-2"}); err != nil {
		t.Fatalf("Run after races: %v", err)
	}
	src, ok := rt.SessionHistory("s-fc")
	if !ok || len(src) != 2 {
		t.Fatalf("source history = %d msgs ok=%v, want 2", len(src), ok)
	}
	forkID, err := rt.ForkSession("s-fc")
	if err != nil {
		t.Fatalf("ForkSession after races: %v", err)
	}
	forked, ok := rt.SessionHistory(forkID)
	if !ok || len(forked) != 2 {
		t.Fatalf("fork history = %d msgs ok=%v, want 2 (并发竞窗不得抽走回合历史)", len(forked), ok)
	}
}

// --- #83：session_sandbox 拒绝错误信息带上基线拒绝原因 ---

// T31 #83：基线拒绝 + 会话策略也未放行时，错误信息必须包含基线策略的拒绝
// 原因（sandbox.ErrPathDenied 文本），不能只给笼统的「基线外」文案。
func TestSessionSandboxDenyIncludesBaselineReason(t *testing.T) {
	extra := t.TempDir()
	exec := newSandboxGateTestExecutor(t, func(string) *SessionSandboxPolicy {
		return &SessionSandboxPolicy{AllowedPaths: []string{extra}}
	})
	err := exec.enforceSessionSandbox(modelToolCall("read", map[string]any{"file_path": "E:\\elsewhere\\f.txt"}))
	if err == nil || !errors.Is(err, ErrToolUseDenied) {
		t.Fatalf("expected ErrToolUseDenied, got %v", err)
	}
	if !strings.Contains(err.Error(), sandbox.ErrPathDenied.Error()) {
		t.Fatalf("拒绝错误必须带基线拒绝原因 (%s): %v", sandbox.ErrPathDenied.Error(), err)
	}
}
