package api

import (
	"context"
	"sync"

	"github.com/lzq70112/agentsdk-go/pkg/hooks"
)

// sessionThrashingStates 记录会话 → 连续自动压缩失败计数（票 06 熔断）。
// 语义：连续失败 N 次（ThrashingLimit，默认 3）后本会话禁用自动压缩，并
// 一次性发 Notification 告知用户「压缩连续失败已暂停，建议 /clear 或手动
// 检查」；任何一次成功压缩（自动或手动）清零计数并解除熔断。手动
// CompactSession 不受熔断限制。表随 compactor 生命周期存在，不做跨重启
// 持久化——熔断是「本进程内连续失败」的运行时保护，重启后重新计数。
type sessionThrashingStates struct {
	mu       sync.Mutex
	state    map[string]*thrashingState
	notified map[string]bool
}

// maxTrackedSessions 是 thrashing/idle 记账 map 的条目上限（票 30 #79）：
// 长寿宿主会话 ID 无限增长会把 map 撑爆，超限后整体重置（熔断/空闲记账是
// 运行时保护态，重置代价只是重新计数，远小于内存泄漏）。
const maxTrackedSessions = 4096

// capTracked 当 map 超过 maxTrackedSessions 时整体清空。调用方必须已持 s.mu。
func capTracked[T any](m map[string]T) {
	if len(m) >= maxTrackedSessions {
		for k := range m {
			delete(m, k)
		}
	}
}

type thrashingState struct {
	failures int
}

func newSessionThrashingStates() *sessionThrashingStates {
	return &sessionThrashingStates{
		state:    map[string]*thrashingState{},
		notified: map[string]bool{},
	}
}

// tripped 报告该会话是否已达熔断阈值（只读，不推进计数）。
func (s *sessionThrashingStates) tripped(sessionID string, limit int) bool {
	if s == nil || limit <= 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.state[sessionID]
	return ok && st.failures >= limit
}

// recordFailure 记一次失败；达到阈值后的用户反馈由 notifyOnce 在下一次
// 自动压缩被短路时发出（不在失败点即时发：失败可能发生在回合深处）。
func (s *sessionThrashingStates) recordFailure(sessionID string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	capTracked(s.state)
	st := s.state[sessionID]
	if st == nil {
		st = &thrashingState{}
		s.state[sessionID] = st
	}
	st.failures++
	s.mu.Unlock()
}

// notifyOnce 在熔断生效后发一次用户可见反馈（重复触发不再发）。是否通知与
// 熔断状态（state）在同一锁窗口内判定（票 12 ①）：若 recordSuccess 已先清零
// 该会话（恢复），这里直接放弃发送——恢复后的会话不得再收到「熔断」通知，
// 避免「判定在锁内、发送在锁外」的竞态窗口错发。
func (s *sessionThrashingStates) notifyOnce(sessionID string, h *runtimeHookAdapter) {
	if s == nil || h == nil {
		return
	}
	s.mu.Lock()
	if st, ok := s.state[sessionID]; !ok || st == nil || st.failures <= 0 {
		// 已恢复（state 被清）或从未熔断：不发通知。
		s.mu.Unlock()
		return
	}
	already := s.notified[sessionID]
	s.notified[sessionID] = true
	capTracked(s.notified)
	s.mu.Unlock()
	if already {
		return
	}
	ctx := context.Background()
	if err := h.Notification(ctx, hooks.NotificationPayload{
		SessionID: sessionID,
		Message:   "自动压缩连续失败已暂停（thrashing 熔断）。建议执行 /clear 或手动 /compact 检查；手动压缩不受影响，成功后自动压缩恢复。",
	}); err != nil {
		runtimeLogger.warnf("agentsdk: thrashing notification failed: session=%s err=%v", sessionID, err)
	}
}

// recordSuccess 清零会话的连续失败计数并解除熔断（自动/手动成功共用）。
func (s *sessionThrashingStates) recordSuccess(sessionID string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.state, sessionID)
	delete(s.notified, sessionID)
}

// failureCount 返回当前连续失败计数（测试观测用）。
func (c *compactor) failureCount(sessionID string) int {
	if c == nil || c.thrashings == nil {
		return 0
	}
	c.thrashings.mu.Lock()
	defer c.thrashings.mu.Unlock()
	if st, ok := c.thrashings.state[sessionID]; ok {
		return st.failures
	}
	return 0
}

// compactionBreakerTripped 报告该会话的自动压缩是否已被熔断（测试观测用）。
func (c *compactor) compactionBreakerTripped(sessionID string) bool {
	if c == nil || c.thrashings == nil {
		return false
	}
	return c.thrashings.tripped(sessionID, c.cfg.ThrashingLimit)
}
