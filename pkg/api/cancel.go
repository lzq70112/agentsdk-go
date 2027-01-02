package api

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"

	hooks "github.com/lzq70112/agentsdk-go/pkg/hooks"
	"github.com/lzq70112/agentsdk-go/pkg/message"
)

// activeRun 表示一个正在执行的回合（Run/RunStream）。
//
// cancel 取消该回合的 context，使 runLoop 在下一个检查点（迭代开头或模型/
// 工具调用）退出；snapshot 是回合开始前的 history 快照，用户取消时据此把
// history 回滚到回合开始前；rollback 由 CancelSession 置位，用于把「用户主动
// 取消」与「调用方 ctx 取消（如客户端断开）」区分开——只有前者才回滚。
type activeRun struct {
	sessionID string
	cancel    context.CancelFunc
	snapshot  []message.Message
	rollback  atomic.Bool
}

// beginActiveRun 登记一个在途回合，返回其句柄供结束/回滚时使用。
// sessionID 为空时不登记（无法按会话定位取消），返回 nil。
func (rt *Runtime) beginActiveRun(sessionID string, cancel context.CancelFunc, snapshot []message.Message) *activeRun {
	if rt == nil || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	run := &activeRun{sessionID: sessionID, cancel: cancel, snapshot: snapshot}
	rt.activeMu.Lock()
	if rt.activeRuns == nil {
		rt.activeRuns = make(map[string]*activeRun)
	}
	rt.activeRuns[sessionID] = run
	rt.activeMu.Unlock()
	return run
}

// endActiveRun 注销在途回合。仅当注册表里仍是同一个 run 时才删除，
// 避免误删同一会话上后续登记的回合。注销后把该会话 DEFER 排队的注入
// 落入 history（回合边界交付）。
func (rt *Runtime) endActiveRun(run *activeRun) {
	if rt == nil || run == nil {
		return
	}
	rt.activeMu.Lock()
	if cur, ok := rt.activeRuns[run.sessionID]; ok && cur == run {
		delete(rt.activeRuns, run.sessionID)
	}
	rt.activeMu.Unlock()
	rt.drainDeferredInjections(run.sessionID)
	// steer 兜底：运行期间入队但未及轮间 fold 的用户插话（含取消/出错路径），
	// 回合结束统一落盘，消息不丢。
	rt.drainSteerQueue(run.sessionID)
}

// rollbackRequested 报告该回合是否被用户主动取消并要求回滚。
func (run *activeRun) rollbackRequested() bool {
	if run == nil {
		return false
	}
	return run.rollback.Load()
}

// CancelSession 取消指定会话当前在途的回合，并请求把该回合写入的历史回滚到
// 回合开始前；同时停止该会话在途的后台 subagent 任务。
//
// 返回 true 表示确实取消了一个在途回合；返回 false 表示该会话当前没有在途
// 回合（此时仍会尝试停止其后台 subagent，若有则返回 true）。
//
// 取消是协作式的：runLoop 在下一个检查点退出，因此正在执行且不响应取消的
// 工具调用可能使退出略有延迟。
func (rt *Runtime) CancelSession(sessionID string) bool {
	if rt == nil {
		return false
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return false
	}

	rt.activeMu.Lock()
	run := rt.activeRuns[sessionID]
	if run != nil {
		run.rollback.Store(true)
	}
	rt.activeMu.Unlock()

	// 一并停止该会话在途的后台 subagent：取消回合不等于取消它已派发的后台任务。
	subagentsCanceled := rt.subagent.cancelTasksForSession(sessionID)

	if run == nil {
		return subagentsCanceled > 0
	}
	// 票 05：用户主动取消 → Interrupt 事件（旁路，失败仅记日志）。
	if rt.hooks != nil {
		if err := rt.hooks.Publish(hooks.Event{Type: hooks.Interrupt, Payload: hooks.InterruptPayload{
			Reason: "user_requested",
		}}); err != nil {
			runtimeLogger.warnf("[api:cancel] Interrupt hook failed: session=%s err=%v", sessionID, err)
		}
	}
	run.cancel()
	return true
}

// SessionBusy 返回会话是否有在途回合（Run/RunStream 经 beginActiveRun 登记
// 的活跃运行，覆盖一切经运行时发起的回合：IM 渠道、完成唤醒、定时任务等）。
// 只读查询、无副作用，供宿主做「运行中」状态展示；与 CancelSession 共用
// activeRuns 注册表，口径一致。
func (rt *Runtime) SessionBusy(sessionID string) bool {
	if rt == nil {
		return false
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return false
	}
	rt.activeMu.Lock()
	defer rt.activeMu.Unlock()
	return rt.activeRuns[sessionID] != nil
}

// tryReserveCompact 原子地完成「会话忙检查 + 手动压缩预订」（票 39）：同一把
// activeMu 下先查 activeRuns 在途回合，再查/登记 compactReservations——并发的
// manualCompact 只有一个能预订成功，其余收到 ErrSessionBusy，消除原
// SessionBusy check-then-act 的 TOCTOU 窗口。
// 返回 release 函数：调用方以 defer release() 在压缩结束（含失败路径）时释放
// 预订；预订失败时返回 nil release。
func (rt *Runtime) tryReserveCompact(sessionID string) (func(), error) {
	busyErr := func() error {
		rt.activeMu.Lock()
		defer rt.activeMu.Unlock()
		if rt.activeRuns[sessionID] != nil {
			return fmt.Errorf("%w: session %s has an active run", ErrSessionBusy, sessionID)
		}
		if _, reserved := rt.compactReservations[sessionID]; reserved {
			return fmt.Errorf("%w: session %s has a compact in progress", ErrSessionBusy, sessionID)
		}
		if rt.compactReservations == nil {
			rt.compactReservations = make(map[string]struct{})
		}
		rt.compactReservations[sessionID] = struct{}{}
		return nil
	}()
	if busyErr != nil {
		return nil, busyErr
	}
	return func() {
		rt.activeMu.Lock()
		delete(rt.compactReservations, sessionID)
		rt.activeMu.Unlock()
	}, nil
}
