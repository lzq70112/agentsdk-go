package api

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// ApprovalInfo 是待审批工具调用的宿主可见快照：宿主（IM 审批卡、Admin UI、
// Admin API）凭 ID 决议，凭 SessionID 定位来源会话。与 QuestionInfo 同型——
// 审批通道（票 02）与提问通道共用「登记→事件→挂起→直投决议」骨架。
type ApprovalInfo struct {
	ID        string         `json:"id"`
	SessionID string         `json:"session_id"`
	ToolName  string         `json:"tool_name"`
	Params    map[string]any `json:"params,omitempty"`
	Reason    string         `json:"reason,omitempty"`
	AskedAt   time.Time      `json:"asked_at"`
	Timeout   time.Duration  `json:"timeout"`
}

// pendingApproval 是 registry 内的待审批条目：decided 缓冲 1，决议方投递后
// 无需等待挂起方收取。
type pendingApproval struct {
	info    ApprovalInfo
	decided chan approvalDecision
}

// approvalDecision 是一次审批决议：approve 布尔 + 决议备注（错误信息等）。
type approvalDecision struct {
	approve bool
	note    string
}

// approvalRegistry 维护在审批批。同一会话同一时刻至多一个待审批（回合在
// 工具上挂起时会话忙，不会有并发审批请求），但以审批 ID 为键路由，会话维度
// 查询仅供宿主恢复 UI 状态。
type approvalRegistry struct {
	mu      sync.Mutex
	pending map[string]*pendingApproval
	seq     int
}

func newApprovalRegistry() *approvalRegistry {
	return &approvalRegistry{pending: map[string]*pendingApproval{}}
}

func (r *approvalRegistry) register(info ApprovalInfo) *pendingApproval {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	info.ID = fmt.Sprintf("apr-%d", r.seq)
	p := &pendingApproval{
		info:    info,
		decided: make(chan approvalDecision, 1),
	}
	r.pending[p.info.ID] = p
	return p
}

// remove 幂等摘除：超时、取消、决议三条路径竞争时先到先得。
func (r *approvalRegistry) remove(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.pending, id)
}

// decide 摘除并投递决议；审批不存在或已过期时报错。
func (r *approvalRegistry) decide(id string, d approvalDecision) error {
	r.mu.Lock()
	p, ok := r.pending[id]
	if ok {
		delete(r.pending, id)
	}
	r.mu.Unlock()
	if !ok {
		return fmt.Errorf("api: 审批 %s 不存在或已过期", id)
	}
	// decided 缓冲 1 且本方法是唯一投递点（投递前已摘除登记，同一审批不会
	// 二次投递），直接投递不会阻塞。
	p.decided <- d
	return nil
}

func (r *approvalRegistry) bySession(sessionID string) (ApprovalInfo, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range r.pending {
		if p.info.SessionID == sessionID {
			return p.info, true
		}
	}
	return ApprovalInfo{}, false
}

// toolApprovalRequestedEventType 是工具审批挂起事件的协议类型，负载为
// ApprovalInfo。api 层在审批登记后经事件流管道透传给消费方（IM 审批卡、
// Admin UI 等）。
const toolApprovalRequestedEventType = "tool_approval_requested"

// ErrApprovalTimeout 表示审批在限时内未获决议。executor 侧据此按默认拒绝
// 落 tool result（错误文本携带超时原因），回合不悬挂。未显式限时（
// ToolApprovalTimeout <= 0）的审批永远等待，不会走到此错误。
var ErrApprovalTimeout = errors.New("api: tool approval timeout")

// approvalBridgeAdapter 把内建审批原语接到 runtime：登记待审批 → 经事件流
// 管道推送 tool_approval_requested（emit 为 nil 时仅登记，宿主可经
// PendingApproval 轮询）→ 阻塞等待决议/超时/取消，退出路径全部清理登记。
type approvalBridgeAdapter struct {
	registry  *approvalRegistry
	sessionID string
	reason    string
	timeout   time.Duration
	emit      streamEmitFunc
}

// Request 返回 approved=false + 错误的语义：超时（ErrApprovalTimeout）与用户
// 拒绝都由 executor 侧按 approved=false 落拒绝 tool result，错误文本携带原因。
func (a *approvalBridgeAdapter) Request(ctx context.Context, toolName string, params map[string]any) (bool, error) {
	info := ApprovalInfo{
		SessionID: a.sessionID,
		ToolName:  toolName,
		Params:    params,
		Reason:    a.reason,
		AskedAt:   time.Now(),
		Timeout:   a.timeout,
	}
	pending := a.registry.register(info)
	if a.emit != nil {
		a.emit(ctx, StreamEvent{
			Type:      toolApprovalRequestedEventType,
			Name:      toolName,
			Output:    pending.info,
			SessionID: a.sessionID,
		})
	}
	// 未显式限时的审批无限等待：nil channel 在 select 中永不就绪，无需起
	// 定时器分支。显式限时（ToolApprovalTimeout > 0）的审批超时摘除并按
	// 默认拒绝返回。
	var timer *time.Timer
	var timeoutC <-chan time.Time
	if pending.info.Timeout > 0 {
		timer = time.NewTimer(pending.info.Timeout)
		defer timer.Stop()
		timeoutC = timer.C
	}
	select {
	case d := <-pending.decided:
		if d.approve {
			return true, nil
		}
		if d.note != "" {
			return false, errors.New(d.note)
		}
		return false, nil
	case <-timeoutC:
		a.registry.remove(pending.info.ID)
		return false, fmt.Errorf("%w: 审批在 %s 内未决议，按默认拒绝处理", ErrApprovalTimeout, pending.info.Timeout)
	case <-ctx.Done():
		a.registry.remove(pending.info.ID)
		return false, ctx.Err()
	}
}

// DecideApproval 送达用户对指定审批的决议：挂起中的回合携带决议继续。
// 审批已超时/不存在时报错。
func (rt *Runtime) DecideApproval(approvalID string, approve bool) error {
	if rt == nil || rt.approvals == nil {
		return errors.New("api: runtime approval registry unavailable")
	}
	approvalID = strings.TrimSpace(approvalID)
	if approvalID == "" {
		return errors.New("api: approval id is empty")
	}
	return rt.approvals.decide(approvalID, approvalDecision{approve: approve})
}

// PendingApproval 返回会话当前待审批（审批挂起期间会话忙，至多一个）；
// 无待审批时返回 false。
func (rt *Runtime) PendingApproval(sessionID string) (ApprovalInfo, bool) {
	if rt == nil || rt.approvals == nil {
		return ApprovalInfo{}, false
	}
	return rt.approvals.bySession(strings.TrimSpace(sessionID))
}

// defaultToolApprovalTimeout 是内建审批通道的默认决议超时：超时按默认拒绝，
// 无人值守会话不悬挂。
const defaultToolApprovalTimeout = 5 * time.Minute

// effectiveApprovalTimeout 解析超时配置：0 = 默认 5 分钟；负值 = 不限时
// （负值原样透传，adapter 侧按 <=0 视为无限等待）。
func effectiveApprovalTimeout(d time.Duration) time.Duration {
	if d == 0 {
		return defaultToolApprovalTimeout
	}
	return d
}
