package api

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

// 票 13：Runtime 手动压缩面（宿主 /compact 命令的 SDK 执行体）验收——
// 无条件压缩（不受 token 水位门槛约束）、会话忙拒绝、无事可压明确报错、
// 归档与事件以 trigger="manual" 走既有链路。测试验证宿主命令依赖的意图：
// 用户敲 /compact 必须立刻回收上下文空间，而不是等水位。
func TestCompactSessionManualCompactsBelowThreshold(t *testing.T) {
	rt := newTestRuntime(t, staticModel{content: "<summary>ok</summary>"}, CompactConfig{Enabled: true, Threshold: 0.8, PreserveCount: 1})
	hist, err := rt.histories.Get("s")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	for i := 0; i < 5; i++ {
		hist.Append(msgWithTokens("user", 5))
		hist.Append(msgWithTokens("assistant", 5))
	}

	compacted, chars, err := rt.CompactSession(context.Background(), "s")
	if err != nil || !compacted {
		t.Fatalf("CompactSession: compacted=%v err=%v", compacted, err)
	}
	if chars <= 0 {
		t.Fatalf("expected summary chars > 0, got %d", chars)
	}
	got := hist.All()
	if len(got) != 2 { // summary + preserve 1
		t.Fatalf("expected compacted history len=2, got %d", len(got))
	}
	if got[0].Role != "assistant" {
		t.Fatalf("expected summary message first, got %+v", got[0])
	}
}

// 票 12 ②：历史无可压缩区间改为幂等成功（compacted=false、无错）——并发 /
// 先行请求已压缩过属正常成功路径；宿主不再回「没有可压缩」误导文案。
func TestCompactSessionNothingToCompact(t *testing.T) {
	rt := newTestRuntime(t, staticModel{content: "<summary>ok</summary>"}, CompactConfig{Enabled: true, PreserveCount: 5})
	hist, _ := rt.histories.Get("s")
	hist.Append(msgWithTokens("user", 5))

	compacted, _, err := rt.CompactSession(context.Background(), "s")
	if err != nil {
		t.Fatalf("expected idempotent success, got err %v", err)
	}
	if compacted {
		t.Fatalf("expected compacted=false, got true")
	}
}

func TestCompactSessionNotLoaded(t *testing.T) {
	rt := newTestRuntime(t, staticModel{content: "<summary>ok</summary>"}, CompactConfig{Enabled: true, PreserveCount: 5})
	_, _, err := rt.CompactSession(context.Background(), "missing")
	if !errors.Is(err, ErrCompactNothingToCompact) {
		t.Fatalf("expected ErrCompactNothingToCompact for unloaded session, got %v", err)
	}
}

func TestCompactSessionBusyRejected(t *testing.T) {
	rt := newTestRuntime(t, staticModel{content: "<summary>ok</summary>"}, CompactConfig{Enabled: true, PreserveCount: 1})
	hist, _ := rt.histories.Get("s")
	for i := 0; i < 6; i++ {
		hist.Append(msgWithTokens("user", 5))
	}
	run := rt.beginActiveRun("s", func() {}, nil)

	_, _, err := rt.CompactSession(context.Background(), "s")
	if !errors.Is(err, ErrSessionBusy) {
		t.Fatalf("expected ErrSessionBusy, got %v", err)
	}
	rt.endActiveRun(run)
}

// MemoryBucketDir：Memory 默认派生（ProjectRoot 非空即启用）时返回会话桶
// 目录；空会话 ID 明确不可用（宿主 /memory 据此回复）。
func TestMemoryBucketDir(t *testing.T) {
	rt := newTestRuntime(t, staticModel{content: "ok"}, CompactConfig{})
	dir, ok := rt.MemoryBucketDir("s")
	if !ok || dir == "" {
		t.Fatalf("expected derived bucket dir, ok=%v dir=%q", ok, dir)
	}
	if !strings.Contains(filepath.ToSlash(dir), "memory") {
		t.Fatalf("expected bucket dir under memory/, got %q", dir)
	}
	if _, ok := rt.MemoryBucketDir("  "); ok {
		t.Fatalf("empty session id should be unavailable")
	}
}

// MCPPromptCommands：无 MCP server 时返回空（nil/empty 均可），不 panic。
func TestMCPPromptCommandsEmpty(t *testing.T) {
	rt := newTestRuntime(t, staticModel{content: "ok"}, CompactConfig{})
	if got := rt.MCPPromptCommands(); len(got) != 0 {
		t.Fatalf("expected empty prompt commands, got %+v", got)
	}
}

func TestExecuteMCPPromptUnknownTool(t *testing.T) {
	rt := newTestRuntime(t, staticModel{content: "ok"}, CompactConfig{})
	_, err := rt.ExecuteMCPPrompt(context.Background(), "prompt__nope__x", nil)
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected not-found error, got %v", err)
	}
}
