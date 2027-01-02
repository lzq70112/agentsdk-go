package tool

import (
	"context"
	"sync"
	"time"
)

// 可暂停的单回合 deadline 上下文（票 G，官方对齐）：
//
// 官方语义 "the thread waits until you answer it"——审批桥等待与
// ask_user_question 等待期间回合 deadline 不计时；手动停止（父取消）仍然
// 生效。此前 Options.Timeout 经 context.WithTimeout 消费为单回合 deadline，
// 审批卡悬着没人批时等待期照跑预算，到点整回合被掐死（悬审批必死）。
//
// 用法：回合起点 WithTurnDeadline 替代 context.WithTimeout；等待用户输入的
// 调用点（审批桥、提问工具）Pause 包住等待、Resume 恢复剩余预算。落位
// pkg/tool 因依赖方向：pkg/api 与 pkg/tool/builtin 都要调用，而 builtin
// 不能 import api（api → tool 单向）。
//
// 线程安全：运行主 goroutine 读 Err/Done/Deadline 与等待点 Pause/Resume
// 并发，mu 保护全部可变状态。

type turnDeadlineCtxKey struct{}

// turnDeadlineCtx 包装父 ctx 提供可暂停的 deadline。构造后经
// context.WithValue 挂回查找链，派生 ctx（工具执行链逐层包装）凭
// turnDeadlineCtxKey 穿透取回。
type turnDeadlineCtx struct {
	context.Context

	mu          sync.Mutex
	timer       *time.Timer
	deadlineAbs time.Time     // 当前生效的绝对 deadline（Resume 时顺延）
	remaining   time.Duration // 暂停时冻结的剩余预算
	paused      bool          // 暂停中（等待用户输入期间）
	done        chan struct{} // 到点/取消后关闭
	err         error         // nil / DeadlineExceeded / Canceled / 父 Err
}

// WithTurnDeadline 返回带可暂停 deadline 的 ctx（timeout<=0 时原样返回父
// ctx 与 no-op cancel，调用方无需条件分支）。返回的 cancel 供回合收尾
// defer 调用（停 timer、放等待 goroutine），到点/父取消路径不依赖它。
func WithTurnDeadline(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	if timeout <= 0 {
		return parent, func() {}
	}
	p := &turnDeadlineCtx{
		Context:     parent,
		deadlineAbs: time.Now().Add(timeout),
		remaining:   timeout,
		done:        make(chan struct{}),
	}
	p.timer = time.AfterFunc(timeout, func() { p.finish(context.DeadlineExceeded) })
	go func() {
		select {
		case <-parent.Done():
			p.finish(parent.Err())
		case <-p.done:
		}
	}()
	return context.WithValue(p, turnDeadlineCtxKey{}, p), p.cancel
}

// PauseTurnDeadline 暂停 ctx 链上回合 deadline 的计时（等待用户输入前调
// 用）：剩余预算冻结，到点顺延。无 deadline、已暂停、已到点/已取消时均为
// no-op，返回是否实际暂停。
func PauseTurnDeadline(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	p, ok := ctx.Value(turnDeadlineCtxKey{}).(*turnDeadlineCtx)
	if !ok || p == nil {
		return false
	}
	return p.pause()
}

// ResumeTurnDeadline 恢复 ctx 链上回合 deadline 的计时（等待结束后调用）：
// 从冻结的剩余预算继续。与 Pause 成对使用；未暂停/已到点时 no-op。
func ResumeTurnDeadline(ctx context.Context) {
	if ctx == nil {
		return
	}
	if p, ok := ctx.Value(turnDeadlineCtxKey{}).(*turnDeadlineCtx); ok && p != nil {
		p.resume()
	}
}

func (p *turnDeadlineCtx) pause() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil || p.paused {
		return false
	}
	p.remaining = time.Until(p.deadlineAbs)
	if p.remaining <= 0 {
		p.err = context.DeadlineExceeded
		p.timer.Stop()
		close(p.done)
		return false
	}
	p.paused = true
	p.timer.Stop()
	return true
}

func (p *turnDeadlineCtx) resume() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil || !p.paused {
		return
	}
	p.paused = false
	p.deadlineAbs = time.Now().Add(p.remaining)
	p.timer.Reset(p.remaining)
}

// finish 置终态并关闭 done；到点/父取消/显式 cancel 三路竞争时先到先得，
// 后到幂等跳过。
func (p *turnDeadlineCtx) finish(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return
	}
	p.err = err
	if p.timer != nil {
		p.timer.Stop()
	}
	close(p.done)
}

func (p *turnDeadlineCtx) cancel() { p.finish(context.Canceled) }

// Done 返回回合终态信号：deadline 到点、父取消或显式 cancel 任一路径触发。
func (p *turnDeadlineCtx) Done() <-chan struct{} { return p.done }

// Err 返回终态错误：暂停期间保持 nil（回合不死），到点 DeadlineExceeded，
// 父取消传播父的 Err。
func (p *turnDeadlineCtx) Err() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

// Deadline 报告当前生效的绝对时点：暂停期间 = now+冻结剩余（随墙钟顺延，
// 冻结语义），其余与 context.WithTimeout 同款。
func (p *turnDeadlineCtx) Deadline() (time.Time, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.paused && p.err == nil {
		return time.Now().Add(p.remaining), true
	}
	return p.deadlineAbs, true
}
