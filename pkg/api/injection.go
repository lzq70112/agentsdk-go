package api

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/message"
)

// InjectionKind 显式枚举注入来源。switch 分发处（Inject 的 kind 校验、
// 消费侧转发）必须显式列出全部登记类型，default 拒绝——新增 kind 必须
// 加分支，防止未登记类型绕过路由语义。
type InjectionKind string

const (
	InjectionKindUser           InjectionKind = "user"
	InjectionKindExternal       InjectionKind = "external"
	InjectionKindScheduled      InjectionKind = "scheduled"
	InjectionKindSubagentResult InjectionKind = "subagent_result"
	InjectionKindReminder       InjectionKind = "reminder"
)

// BarrierPolicy 约定会话忙（该会话有在途回合）时注入的处置语义。
type BarrierPolicy int

const (
	// BarrierDefer 排队，当前回合结束后写入 history（下一轮模型可见）。
	BarrierDefer BarrierPolicy = iota
	// BarrierReject 拒绝并回报 ErrSessionBusy，由调用方决定如何告知来源。
	BarrierReject
	// BarrierDrop 静默丢弃，适用于可合并、可再生的提醒类注入。
	BarrierDrop
)

// ErrSessionBusy 是 BarrierReject 在会话忙时返回的错误。
var ErrSessionBusy = errors.New("api: session busy, injection rejected")

// ErrInjectionQueued 是 BarrierDefer 在会话忙时注入进入 DEFER 队列的哨兵：
// 调用方（reminder 引擎）收到它意味着注入尚未落到 history——不能当作已
// commit 记触发冷却；应等待队列实际裁决（投递或丢弃）后再定。调用方可用
// errors.Is 判别（票 08 #52）。ErrSessionBusy 仍保持独立语义（REJECT 被拒）。
var ErrInjectionQueued = errors.New("api: session busy, injection deferred to queue")

// Injection 描述一次框架向会话 history 的注入。
type Injection struct {
	Kind    InjectionKind
	Policy  BarrierPolicy
	Message message.Message
}

// Inject 是框架往会话里塞回合消息的唯一入口。所有跨 goroutine 的注入源
// （子 agent 完成回注、定时任务、提醒引擎、宿主外部事件）都必须经此路由，
// 禁止直连 history.Append——防多个注入源并发写坏会话历史。
//
// 非 user kind 的消息强制携带 synthetic 标记（缺失时补齐），与压缩豁免
// （compact_preserve.go）联动：注入的环境事实永不压缩。
func (rt *Runtime) Inject(sessionID string, in Injection) error {
	if rt == nil {
		return errors.New("api: runtime is nil")
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return errors.New("api: injection requires session id")
	}
	switch in.Kind {
	case InjectionKindUser, InjectionKindExternal, InjectionKindScheduled,
		InjectionKindSubagentResult, InjectionKindReminder:
	default:
		return fmt.Errorf("api: unknown injection kind %q", in.Kind)
	}
	// 非 user kind 的消息强制携带 synthetic 标记（缺失时补齐），与压缩豁免
	// （compact_preserve.go）联动：注入的环境事实永不压缩。
	// 全部注入消息统一打时间戳（与 runLoop 的 user/assistant Append 一致），
	// 使注入的环境事实在历史里也有可渲染的时间位置。
	if in.Message.Metadata == nil {
		in.Message.Metadata = map[string]any{}
	}
	in.Message.Metadata[metadataTimestamp] = time.Now().UnixMilli()
	if in.Kind != InjectionKindUser && !isSyntheticMessage(in.Message) {
		in.Message.Metadata[metadataSynthetic] = true
		in.Message.Metadata[metadataSyntheticKey] = string(in.Kind)
	}

	rt.activeMu.Lock()
	busy := rt.activeRuns[sessionID] != nil
	rt.activeMu.Unlock()
	if busy {
		switch in.Policy {
		case BarrierDrop:
			// 静默丢弃也是一次"裁决"：推进投递序号并广播，让等待队列裁决的
			// reminder 引擎（票 08 #52）能区分 Drop 与仍在途。测试直构
			// Runtime 未挂条件变量时跳过（nil 检查，避免 panic）。
			rt.injectMu.Lock()
			if rt.injectCond != nil {
				rt.injectDelivery++
				rt.injectCond.Broadcast()
			}
			rt.injectMu.Unlock()
			return nil
		case BarrierReject:
			return ErrSessionBusy
		default:
			rt.injectMu.Lock()
			if rt.injectQueues == nil {
				rt.injectQueues = make(map[string][]Injection)
			}
			rt.injectQueues[sessionID] = append(rt.injectQueues[sessionID], in)
			rt.injectMu.Unlock()
			return ErrInjectionQueued
		}
	}

	history, ok := rt.histories.Loaded(sessionID)
	if !ok {
		return fmt.Errorf("api: session %q history not loaded", sessionID)
	}
	history.Append(in.Message)
	if in.Kind != InjectionKindUser {
		pruneSyntheticInjections(history)
	}
	return nil
}

// maxSyntheticPerType 是每类合成注入（按 synthetic_type 分组）在会话历史中
// 的保留上限：注入新条目后，同类更早的注入直接移除。防的是长寿会话的注入
// 只进不出——relevant_memory 每回合重新召回（旧注入删了不丢信息）、子 agent
// 完成通知与提醒是历史汇报（内容已被模型消费、全量压缩时同样折进摘要）。
// charger 2026-12-07 事故里 35 条注入占会话 96% 体积，是失控回合的体积主因。
// 常量而非配置：上限语义与压缩体系强耦合，宿主无独立调整场景。
const maxSyntheticPerType = 6

// pruneSyntheticInjections 把历史里每类合成注入裁到最近 maxSyntheticPerType
// 条（从新到旧计数，超限的旧条移除，其余消息原样保留、顺序不变）。仅按
// synthetic 标记 + synthetic_type 识别；无类型键的合成消息（如压缩摘要）
// 不参与计数、不受影响。
func pruneSyntheticInjections(hist *message.History) {
	if hist == nil {
		return
	}
	snapshot := hist.All()
	seen := make(map[string]int)
	keep := make([]message.Message, 0, len(snapshot))
	removed := false
	for i := len(snapshot) - 1; i >= 0; i-- {
		msg := snapshot[i]
		if isSyntheticMessage(msg) {
			typ, _ := msg.Metadata[metadataSyntheticKey].(string)
			if typ != "" {
				seen[typ]++
				if seen[typ] > maxSyntheticPerType {
					removed = true
					continue
				}
			}
		}
		keep = append(keep, msg)
	}
	if !removed {
		return
	}
	out := make([]message.Message, len(keep))
	for i, m := range keep {
		out[len(keep)-1-i] = m
	}
	hist.Replace(out)
}

// drainDeferredInjections 取出会话上 DEFER 排队的注入并按序写入 history。
// 由回合结束（endActiveRun）调用：注销在途回合后队列整体落盘。
func (rt *Runtime) drainDeferredInjections(sessionID string) {
	if rt == nil {
		return
	}
	rt.injectMu.Lock()
	queued := rt.injectQueues[sessionID]
	delete(rt.injectQueues, sessionID)
	if rt.injectCond != nil {
		// 裁决完成广播（票 08 #52）：无论落盘还是丢弃，等待方据此结束等待。
		// 测试直构 Runtime 未挂条件变量时跳过（nil 检查，避免 panic）。
		rt.injectDelivery++
		rt.injectCond.Broadcast()
	}
	rt.injectMu.Unlock()
	if len(queued) == 0 {
		return
	}
	history, ok := rt.histories.Loaded(sessionID)
	if !ok {
		return
	}
	for _, in := range queued {
		history.Append(in.Message)
	}
	pruneSyntheticInjections(history)
}

// Steer 尝试把一条用户消息注入会话当前正在运行的回合（steering）。
//
// 会话忙（有在途回合）时消息进入轮间待投队列，runLoop 在下一次模型调用前
// 把它写入 history——模型在当前回合的下一轮即可见，返回 true。会话空闲时
// 返回 false 且不做任何写入，调用方应改走正常回合入口（Run/RunStream）发起
// 新回合。
//
// 消息按用户输入语义规范化：打时间戳、不打 synthetic 标记（真实用户消息，
// 与 runLoop 落盘的用户消息一致，参与压缩）。
//
// 时序保证：正常路径（runLoop 轮间 fold）消息在工具批次全部落盘之后、下一轮
// 模型调用之前写入，不会插进 tool_calls 与 tool result 之间破坏协议序列；
// 每轮请求相对上一轮仍是 append-only 扩展，前缀缓存命中不受影响。回合结束
// 兜底 drain（endActiveRun）写在回合收尾之后，消息对模型可见的时点是下一
// 个回合的首轮调用（票 39：注释与兜底路径对齐）。
//
// 取消语义：回合被 CancelSession 回滚时已写入的 steer 消息随快照回滚，未
// 消费的队列消息在回合结束（endActiveRun）时兜底落盘——用户插话不丢。
func (rt *Runtime) Steer(sessionID string, msg message.Message) (bool, error) {
	if rt == nil {
		return false, errors.New("api: runtime is nil")
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return false, errors.New("api: steer requires session id")
	}
	if strings.TrimSpace(msg.Content) == "" && len(msg.ContentBlocks) == 0 {
		return false, errors.New("api: steer message is empty")
	}
	if msg.Role == "" {
		msg.Role = "user"
	}
	if msg.Metadata == nil {
		msg.Metadata = map[string]any{}
	}
	msg.Metadata[metadataTimestamp] = time.Now().UnixMilli()

	rt.activeMu.Lock()
	busy := rt.activeRuns[sessionID] != nil
	rt.activeMu.Unlock()
	if !busy {
		return false, nil
	}
	rt.steerMu.Lock()
	if rt.steerQueues == nil {
		rt.steerQueues = make(map[string][]message.Message)
	}
	rt.steerQueues[sessionID] = append(rt.steerQueues[sessionID], msg)
	rt.steerMu.Unlock()
	return true, nil
}

// drainSteerQueue 取出会话轮间待投的 steer 消息并按序写入 history。由
// runLoop 每轮迭代开头（工具批次落盘后、模型调用前）与回合结束（endActiveRun
// 兜底，含取消/出错路径）调用。会话历史未加载时丢弃并告警（正常不会发生：
// 在途回合本身依赖已加载的历史）。
func (rt *Runtime) drainSteerQueue(sessionID string) {
	if rt == nil {
		return
	}
	rt.steerMu.Lock()
	queued := rt.steerQueues[sessionID]
	delete(rt.steerQueues, sessionID)
	rt.steerMu.Unlock()
	if len(queued) == 0 {
		return
	}
	history, ok := rt.histories.Loaded(sessionID)
	if !ok {
		runtimeLogger.warnf("[api:steer] session=%q history not loaded, dropping %d steer message(s)", sessionID, len(queued))
		return
	}
	for _, msg := range queued {
		history.Append(msg)
	}
}
