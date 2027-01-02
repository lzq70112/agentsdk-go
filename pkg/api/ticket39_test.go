package api

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/hooks"
	"github.com/lzq70112/agentsdk-go/pkg/message"
)

// ---- 票 39 ①：deferred_names 解析对 "]" 注入的鲁棒性 ----
// 锁定意图：历史消息里激活标记之后可能被追加任意文本（含 "]" 字符），
// 旧 LastIndex("]") 解析会把垃圾文本并进 JSON 导致 unmarshal 失败、
// 已激活工具被漏推导而重复注入定义。结构化配对解析必须在这些污染下仍取到
// 首个平衡数组。

func TestDeferredNamesFromMessagesToleratesBracketPollution(t *testing.T) {
	t.Parallel()

	payload := `[{"name":"foo","description":"d","parameters":{}}]`
	cases := map[string]string{
		"trailing brackets":  deferredActivationTag + "\n" + payload + "]]]]\n</deferred-tools-activated>",
		"trailing prose":     deferredActivationTag + "\n" + payload + " misc ] text\n",
		"bracketed tail":     deferredActivationTag + "\n" + payload + "\n[post] tail]\n",
		"nested in payload":  deferredActivationTag + "\n" + `[{"name":"f[oo","description":"x\"]y","parameters":{}}]` + "]]\n",
	}
	for name, content := range cases {
		msgs := []message.Message{{Role: "user", Content: content}}
		got := deferredNamesFromMessages(msgs)
		// 嵌套括号在字符串字面量内不影响配对，名字按 JSON 原样解析。
		want := "foo"
		if name == "nested in payload" {
			want = "f[oo"
		}
		if len(got) != 1 || got[0] != want {
			t.Fatalf("%s: expected [%s], got %v", name, want, got)
		}
	}
}

func TestDeferredNamesFromMessagesSkipsUnbalanced(t *testing.T) {
	t.Parallel()

	msgs := []message.Message{
		{Role: "user", Content: deferredActivationTag + "\n[{\"name\":\"foo\"}"},          // 截断：无配对 ]
		{Role: "user", Content: deferredActivationTag + "\nnot json"},                     // 无数组
		{Role: "user", Content: deferredActivationTag + "\n[]]"},                          // 空数组合法：无名字
	}
	for i, m := range msgs {
		if got := deferredNamesFromMessages([]message.Message{m}); len(got) != 0 {
			t.Fatalf("case %d: expected no names, got %v", i, got)
		}
	}
}

// ---- 票 39 ②：compact focus 标题识别尾随注释 ----
// 锁定意图：用户在 CLAUDE.md 标题行尾写注释（// 或 /* */）不应让
// "Compact Instructions" 段漏识别，导致侧重指令丢失。

func TestCompactInstructionsHeadingToleratesTrailingComment(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"line comment":  "## Compact Instructions // from ops\nbody",
		"block comment": "## Compact Instructions /* note */\nbody",
		"inline block":  "## Compact /* x */ Instructions // y\nbody",
		"colon+comment": "## Compact Instructions: // note\nbody",
	}
	for name, md := range cases {
		if s := compactInstructionsFromClaudeMd(md); s != "body" {
			t.Fatalf("%s: expected body, got %q", name, s)
		}
	}
	// 注释剥完标题文本为空、或伪标题带注释时仍须不误命中。
	// （"## Compact Instructions //" 剥注释后标题仍是合法的 "compact
	// instructions"，会命中——命中的是标题而非注释，此为期望行为。）
	for _, md := range []string{
		"##Compact // note\nbody", // 伪标题
		"## // note\nbody",        // 剥完为空标题
	} {
		if s := compactInstructionsFromClaudeMd(md); s != "" {
			t.Fatalf("should not match %q: got %q", md, s)
		}
	}
	if s := compactInstructionsFromClaudeMd("## Compact Instructions\nbody"); s != "body" {
		t.Fatalf("plain heading broken: %q", s)
	}
}

// ---- 票 39 ③：手动压缩预订的并发互斥 ----
// 锁定意图：busy 检查+预订必须原子——并发 manualCompact 抢同一会话时恰好
// 一个成功，其余一律 ErrSessionBusy；释放后可再次预订；会话有在途回合时
// 预订被拒。若退回 check-then-act（TOCTOU），并发断言在 -race/高并发下会
// 出现多个成功，本测试挂。

func TestTryReserveCompactConcurrentOnlyOneWins(t *testing.T) {
	t.Parallel()

	rt := newTestRuntime(t, staticModel{content: "ok"}, CompactConfig{Enabled: true})
	const n = 32
	wins := make(chan struct{}, n)
	errs := make(chan error, n)
	var wg sync.WaitGroup
	var releaseOnce sync.Once
	var winnerRelease func()
	releaseDone := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, err := rt.tryReserveCompact("s")
			if err != nil {
				errs <- err
				return
			}
			wins <- struct{}{}
			// 赢家持有预订直到所有并发尝试结束再释放，保证「同时抢」语义；
			// 释放时机的正确性由 TestTryReserveCompactReleaseAllowsReReserve 单测。
			releaseOnce.Do(func() {
				winnerRelease = release
				close(releaseDone)
			})
		}()
	}
	wg.Wait()
	if winnerRelease != nil {
		winnerRelease()
	}
	<-releaseDone
	close(wins)
	close(errs)
	winCount := 0
	for range wins {
		winCount++
	}
	if winCount != 1 {
		t.Fatalf("expected exactly 1 winner, got %d", winCount)
	}
	for err := range errs {
		if !errors.Is(err, ErrSessionBusy) {
			t.Fatalf("losers must get ErrSessionBusy, got %v", err)
		}
	}
}

func TestTryReserveCompactReleaseAllowsReReserve(t *testing.T) {
	t.Parallel()

	rt := newTestRuntime(t, staticModel{content: "ok"}, CompactConfig{Enabled: true})
	release, err := rt.tryReserveCompact("s")
	if err != nil {
		t.Fatalf("first reserve: %v", err)
	}
	if _, err := rt.tryReserveCompact("s"); !errors.Is(err, ErrSessionBusy) {
		t.Fatalf("double reserve must be rejected, got %v", err)
	}
	release()
	release2, err := rt.tryReserveCompact("s")
	if err != nil {
		t.Fatalf("re-reserve after release: %v", err)
	}
	release2()
}

func TestTryReserveCompactRejectedWhileRunActive(t *testing.T) {
	t.Parallel()

	rt := newTestRuntime(t, staticModel{content: "ok"}, CompactConfig{Enabled: true})
	run := rt.beginActiveRun("s", func() {}, nil)
	defer rt.endActiveRun(run)
	if _, err := rt.tryReserveCompact("s"); !errors.Is(err, ErrSessionBusy) {
		t.Fatalf("reserve during active run must be rejected, got %v", err)
	}
	if _, err := rt.tryReserveCompact("other"); err != nil {
		t.Fatalf("other session unaffected: %v", err)
	}
}

// 端到端意图：CompactSession 并发调用同一会话时互斥——任意时刻至多一个
// compaction 在执行（busy 检查+预订原子化的核心保证）。成功数 ≥1 且不报
// ErrCompactNothingToCompact 之外的错误；「恰好 1 个成功」不是票面目标：
// 赢家 release 落库后，后到的 goroutine 再预订成功属合法串行化结果。
// 旧 check-then-act（SessionBusy 只查 activeRuns，无预订位）下，两个
// goroutine 可同时通过 busy 检查、都在 compact 执行体内——并发峰值 >1，
// 本断言即挂。
func TestCompactSessionConcurrentManualOnlyOneCompacts(t *testing.T) {
	t.Parallel()

	// compacting 峰值观测点：PreCompact 与 PostCompact 事件之间即压缩执行体
	// 在途窗口（两事件由 manualCompactWithFocus 在入口/出口发出）。经
	// Options.HookMiddleware 挂全局中间件观测（对齐 compact_thrashing_test.go
	// 的 recordingNotices 模式）。
	var mu sync.Mutex
	cur, peak := 0, 0
	observeCompact := hooks.Middleware(func(next hooks.MiddlewareHandler) hooks.MiddlewareHandler {
		return func(ctx context.Context, evt hooks.Event) error {
			switch evt.Type {
			case hooks.PreCompact:
				mu.Lock()
				cur++
				if cur > peak {
					peak = cur
				}
				mu.Unlock()
			case hooks.PostCompact:
				mu.Lock()
				cur--
				mu.Unlock()
			}
			return next(ctx, evt)
		}
	})
	root := t.TempDir()
	rt, err := New(context.Background(), Options{
		ProjectRoot:         root,
		Model:               staticModel{content: "<summary>ok</summary>"},
		EnabledBuiltinTools: []string{},
		RulesEnabled:        boolPtr(false),
		AutoCompact:         CompactConfig{Enabled: true, Threshold: 0.8, PreserveCount: 1},
		TokenLimit:          50,
		HookMiddleware:      []hooks.Middleware{observeCompact},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	hist, err := rt.histories.Get("s")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	for i := 0; i < 5; i++ {
		hist.Append(msgWithTokens("user", 5))
		hist.Append(msgWithTokens("assistant", 5))
	}
	const n = 8
	var wg sync.WaitGroup
	start := make(chan struct{})
	results := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start // barrier：8 个 goroutine 尽量同时起跑
			_, _, err := rt.CompactSession(context.Background(), "s")
			results <- err
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	okCount := 0
	for err := range results {
		if err == nil {
			okCount++
			continue
		}
		if !errors.Is(err, ErrSessionBusy) {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if okCount < 1 {
		t.Fatalf("expected at least 1 compaction, got %d", okCount)
	}
	mu.Lock()
	p := peak
	mu.Unlock()
	if p != 1 {
		t.Fatalf("concurrent compaction peak must be 1 (mutual exclusion), got %d", p)
	}
}
