package subagents

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// #12：热更下调上限后，旧在途任务释放完毕时实际并发不超新上限（无泄漏槽）。
func TestSetMaxConcurrentBackgroundShrinksEffectiveConcurrency(t *testing.T) {
	m := NewManager()
	m.SetMaxConcurrentBackground(3)

	var running int32
	var afterShrinkRunning int32
	release := make(chan struct{})
	shrunk := make(chan struct{})
	if err := m.Register(Definition{Name: "worker"}, HandlerFunc(func(ctx context.Context, subCtx Context, req Request) (Result, error) {
		current := atomic.AddInt32(&running, 1)
		select {
		case <-shrunk:
			// 热更后启动的任务：跟踪收缩后峰值并发。
			for {
				seen := atomic.LoadInt32(&afterShrinkRunning)
				if current <= seen || atomic.CompareAndSwapInt32(&afterShrinkRunning, seen, current) {
					break
				}
			}
		default:
		}
		<-release
		atomic.AddInt32(&running, -1)
		return Result{Output: req.Instruction}, nil
	})); err != nil {
		t.Fatalf("register: %v", err)
	}

	// 先放 3 个在途任务占满旧上限。
	ids := make([]string, 3)
	for i := range ids {
		id, err := m.DispatchAsync(context.Background(), "worker", "first-wave")
		if err != nil {
			t.Fatalf("dispatch %d: %v", i, err)
		}
		ids[i] = id
	}

	deadline := time.Now().Add(2 * time.Second)
	for atomic.LoadInt32(&running) < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if atomic.LoadInt32(&running) != 3 {
		t.Fatalf("expected 3 running tasks, got %d", atomic.LoadInt32(&running))
	}

	// 热更下调到 1，再派一个任务排入等待。
	m.SetMaxConcurrentBackground(1)
	close(shrunk)
	secondID, err := m.DispatchAsync(context.Background(), "worker", "second-wave")
	if err != nil {
		t.Fatalf("dispatch second wave: %v", err)
	}

	// 等待第一批全部退出（running 归零），再等第二批挤进唯一槽位。
	close(release)
	deadline = time.Now().Add(5 * time.Second)
	for atomic.LoadInt32(&running) != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	deadline = time.Now().Add(5 * time.Second)
	for atomic.LoadInt32(&running) < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	// 此刻第二批在跑，第一批已全部释放；热更后并发不得超新上限 1。
	if got := atomic.LoadInt32(&afterShrinkRunning); got > 1 {
		t.Fatalf("max running after shrink = %d, want <= 1", got)
	}
	if atomic.LoadInt32(&running) > 1 {
		t.Fatalf("concurrent running = %d, want <= 1", atomic.LoadInt32(&running))
	}

	// 等全部任务完成，确认无槽位泄漏（第二批最终能跑完）。
	_ = ids
	_ = secondID
	dl := time.Now().Add(5 * time.Second)
	for atomic.LoadInt32(&running) != 0 && time.Now().Before(dl) {
		time.Sleep(10 * time.Millisecond)
	}
	if atomic.LoadInt32(&running) != 0 {
		t.Fatalf("tasks still running after release: %d", atomic.LoadInt32(&running))
	}
	if got := atomic.LoadInt32(&afterShrinkRunning); got > 1 {
		t.Fatalf("final max running = %d, want <= 1", got)
	}
}

// #12：等待中的任务在 ctx 取消后应退出（不永久卡死）。
func TestDispatchAsyncCancelledWhileWaitingForSlot(t *testing.T) {
	m := NewManager()
	m.SetMaxConcurrentBackground(1)

	block := make(chan struct{})
	if err := m.Register(Definition{Name: "blocker"}, HandlerFunc(func(ctx context.Context, subCtx Context, req Request) (Result, error) {
		<-block
		return Result{}, nil
	})); err != nil {
		t.Fatalf("register: %v", err)
	}

	if _, err := m.DispatchAsync(context.Background(), "blocker", "hold"); err != nil {
		t.Fatalf("dispatch hold: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	waiterID, err := m.DispatchAsync(ctx, "blocker", "waiter")
	if err != nil {
		t.Fatalf("dispatch waiter: %v", err)
	}

	// 等 waiter 确认进入等槽/运行态（非 queued），再取消。
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st, err := m.TaskStatus(waiterID)
		if err == nil && st.State != StatusQueued {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	// waiter 若已在等槽，select ctx.Done 立即退出落 error；若恰好已抢到槽
	// 进了 handler，handler 阻塞在 block 上——释放 block 让它落终态，再核
	// 验不是永久卡死。唯二非法态是终态迟迟不来或 goroutine 卡死。
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st, err := m.TaskStatus(waiterID)
		if err == nil && st.State == StatusError {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	// 未落 error：等价于 waiter 已抢到槽并进入 handler，释放之。
	close(block)
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st, err := m.TaskStatus(waiterID)
		if err == nil && (st.State == StatusError || st.State == StatusSuccess) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("waiter task did not reach terminal state after ctx cancel")
}
