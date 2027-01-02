package tool

import (
	"context"
	"sync"
	"testing"
	"time"
)

// 票 G（官方对齐）：回合 deadline 在等待用户输入（审批/提问）期间不计时，
// 手动停止（父取消）仍然生效。本文件测可暂停 deadline 原语本身的行为意图：
//   - 暂停期间回合不死（官方 "the thread waits until you answer it"）；
//   - 恢复后剩余预算照跑（暂停只是冻结，不是清零重计）；
//   - 父取消穿透暂停立即生效（手动停止不能被暂停卡住）。

// TestTurnDeadlinePausesWhileWaiting 钉核心语义：Pause 后远超预算的等待期间
// 回合不死；Resume 后剩余预算继续计时到点。
func TestTurnDeadlinePausesWhileWaiting(t *testing.T) {
	base := context.Background()
	ctx, cancel := WithTurnDeadline(base, 120*time.Millisecond)
	defer cancel()

	if !PauseTurnDeadline(ctx) {
		t.Fatal("PauseTurnDeadline 应暂停成功（deadline 生效中）")
	}
	time.Sleep(300 * time.Millisecond)
	if err := ctx.Err(); err != nil {
		t.Fatalf("暂停期间回合不应超时，got %v", err)
	}
	ResumeTurnDeadline(ctx)
	// 剩余 120ms 预算恢复计时：200ms 后必到点。
	deadline := time.Now().Add(500 * time.Millisecond)
	for ctx.Err() == nil {
		if time.Now().After(deadline) {
			t.Fatal("Resume 后剩余预算应继续计时到点")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := ctx.Err(); got != context.DeadlineExceeded {
		t.Fatalf("到点后 Err 应为 DeadlineExceeded，got %v", got)
	}
}

// TestTurnDeadlineWithoutPauseExpires 对照组：不暂停时预算照常到点（证明
// 暂停才是差异来源，而非 deadline 根本没生效）。
func TestTurnDeadlineWithoutPauseExpires(t *testing.T) {
	ctx, cancel := WithTurnDeadline(context.Background(), 80*time.Millisecond)
	defer cancel()

	deadline := time.Now().Add(500 * time.Millisecond)
	for ctx.Err() == nil {
		if time.Now().After(deadline) {
			t.Fatal("未暂停的 deadline 应在预算内到点")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestTurnDeadlineParentCancelStillWorks 官方语义另一半：手动停止穿透暂停。
func TestTurnDeadlineParentCancelStillWorks(t *testing.T) {
	parent, parentCancel := context.WithCancel(context.Background())
	ctx, cancel := WithTurnDeadline(parent, time.Minute)
	defer cancel()

	if !PauseTurnDeadline(ctx) {
		t.Fatal("PauseTurnDeadline 应暂停成功")
	}
	parentCancel()
	deadline := time.Now().Add(time.Second)
	for ctx.Err() == nil {
		if time.Now().After(deadline) {
			t.Fatal("父取消（手动停止）应穿透暂停立即生效")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := ctx.Err(); got != context.Canceled {
		t.Fatalf("父取消后 Err 应为 Canceled，got %v", got)
	}
}

// TestTurnDeadlineNoTimeoutReturnsParent：无预算（timeout<=0）原样返回，
// Pause 是 no-op（等待点无需区分有无预算）。
func TestTurnDeadlineNoTimeoutReturnsParent(t *testing.T) {
	base := context.Background()
	ctx, cancel := WithTurnDeadline(base, 0)
	defer cancel()
	if ctx != base {
		t.Fatal("timeout<=0 应原样返回父 ctx")
	}
	if PauseTurnDeadline(ctx) {
		t.Fatal("无预算时 Pause 应为 no-op 返回 false")
	}
	ResumeTurnDeadline(ctx) // 不应 panic
}

// TestTurnDeadlineDerivedContextLookup：等待点拿到的是派生 ctx（工具执行链
// 逐层 WithValue/WithCancel），Pause/Resume 须穿透派生链找到 deadline。
func TestTurnDeadlineDerivedContextLookup(t *testing.T) {
	ctx, cancel := WithTurnDeadline(context.Background(), 100*time.Millisecond)
	defer cancel()
	derived := context.WithValue(ctx, ctxKeyProbe{}, "v")
	if !PauseTurnDeadline(derived) {
		t.Fatal("派生 ctx 上应能找到并暂停回合 deadline")
	}
	ResumeTurnDeadline(derived)
}

type ctxKeyProbe struct{}

// TestTurnDeadlinePauseAfterExpiryNoop：到点后等待点才 Pause/Resume（竞争
// 尾窗）不应 panic 或复活 deadline。
func TestTurnDeadlinePauseAfterExpiryNoop(t *testing.T) {
	ctx, cancel := WithTurnDeadline(context.Background(), 30*time.Millisecond)
	defer cancel()
	deadline := time.Now().Add(time.Second)
	for ctx.Err() == nil {
		if time.Now().After(deadline) {
			t.Fatal("deadline 应在预算内到点")
		}
		time.Sleep(2 * time.Millisecond)
	}
	if PauseTurnDeadline(ctx) {
		t.Fatal("已到点的 deadline 不应再暂停")
	}
	ResumeTurnDeadline(ctx)
	time.Sleep(20 * time.Millisecond)
	if got := ctx.Err(); got != context.DeadlineExceeded {
		t.Fatalf("到点态不应被改变，got %v", got)
	}
}

// TestTurnDeadlineReportedDeadlineFreezes：暂停期间 Deadline() 报告值随
// 剩余预算冻结（now+remaining 随墙钟顺延），恢复后回到原绝对时点路径。
func TestTurnDeadlineReportedDeadlineFreezes(t *testing.T) {
	ctx, cancel := WithTurnDeadline(context.Background(), 200*time.Millisecond)
	defer cancel()

	first, ok := ctx.Deadline()
	if !ok {
		t.Fatal("应有 deadline")
	}
	if !PauseTurnDeadline(ctx) {
		t.Fatal("Pause 应成功")
	}
	time.Sleep(120 * time.Millisecond)
	second, ok := ctx.Deadline()
	if !ok {
		t.Fatal("暂停期间仍应报告 deadline（now+剩余，随墙钟顺延）")
	}
	if lag := second.Sub(time.Now()); lag <= 0 {
		t.Fatalf("暂停期间报告的 deadline 不应已过期（剩余预算冻结），lag=%v", lag)
	}
	// 冻结语义：暂停期报告的 deadline 应比原绝对时点晚（原时点已过）。
	if !second.After(first) {
		t.Fatalf("暂停期间 deadline 报告应随剩余预算顺延，first=%v second=%v", first, second)
	}
	ResumeTurnDeadline(ctx)
	third, ok := ctx.Deadline()
	if !ok {
		t.Fatal("恢复后仍应有 deadline")
	}
	if lag := third.Sub(time.Now()); lag <= 0 {
		t.Fatalf("恢复后剩余预算应大于 0，lag=%v", lag)
	}
}

// TestTurnDeadlineConcurrentAccess：等待点与运行主 goroutine 并发访问
//（Err/Deadline 读 vs Pause/Resume 写）数据竞争安全（-race 验证）。
func TestTurnDeadlineConcurrentAccess(t *testing.T) {
	ctx, cancel := WithTurnDeadline(context.Background(), 100*time.Millisecond)
	defer cancel()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				_ = ctx.Err()
				_, _ = ctx.Deadline()
				PauseTurnDeadline(ctx)
				ResumeTurnDeadline(ctx)
			}
		}()
	}
	wg.Wait()
}
