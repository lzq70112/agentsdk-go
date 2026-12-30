package api

import (
	"strings"
	"sync"

	"github.com/lzq70112/agentsdk-go/pkg/message"
)

// sessionPruneStates 管理会话 → 修剪状态账本（票 01 PruneState 的会话挂载点）。
// 账本必须跨回合存活：组装层每次模型调用都按它过滤，微压缩记账（票 04）与
// 宿主 sidecar 恢复（票 05）都写这里。表随会话清理（ClearSession / 会话淘汰）。
type sessionPruneStates struct {
	mu     sync.Mutex
	states map[string]*PruneState
}

func newSessionPruneStates() *sessionPruneStates {
	return &sessionPruneStates{states: map[string]*PruneState{}}
}

// forSession 返回该会话的账本，不存在则创建。sessionID 为空返回 nil
// （无会话标识的调用方不参与修剪）。
func (s *sessionPruneStates) forSession(sessionID string) *PruneState {
	sessionID = strings.TrimSpace(sessionID)
	if s == nil || sessionID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := s.states[sessionID]; ok {
		return st
	}
	st := NewPruneState()
	s.states[sessionID] = st
	return st
}

// release 释放会话的账本（会话清空或被淘汰时调用，防泄漏）。
func (s *sessionPruneStates) release(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if s == nil || sessionID == "" {
		return
	}
	s.mu.Lock()
	delete(s.states, sessionID)
	s.mu.Unlock()
}

// fork 把源会话的修剪账本复制到 fork 出的新会话：修剪决策按消息 UID 记账，
// fork 克隆历史保留 UID，账本同步复制才能保证新会话的模型可见上下文与源会话
// 一致（否则被裁剪过的工具结果会在新会话里复活）。源无账本时跳过（新会话
// 惰性建空账本即可）。复制经 Snapshot/RestorePruneState 序列化往返，天然隔离。
func (s *sessionPruneStates) fork(source, newID string) {
	source = strings.TrimSpace(source)
	newID = strings.TrimSpace(newID)
	if s == nil || source == "" || newID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.states[source]
	if !ok {
		return
	}
	data, err := st.Snapshot()
	if err != nil {
		runtimeLogger.warnf("[api:fork] prune state snapshot failed: session=%s err=%v", source, err)
		return
	}
	restored, err := RestorePruneState(data)
	if err != nil {
		runtimeLogger.warnf("[api:fork] prune state restore failed: session=%s err=%v", source, err)
		return
	}
	s.states[newID] = restored
}

// contextAssembler 是请求组装层：runLoop 每次模型调用前经它把会话历史组装成
// 模型可见上下文，公式 = [压缩摘要消息] + [全量压缩水位线后的消息按修剪状态
// 过滤] + [自上次组装后的增量]。阈值压缩/反应式压缩/微压缩三条路径的产物都
// 经同一组装点生效——历史本体是唯一事实源，这里只定义「给模型看什么」
// （用户故事 11：修一处生效三处）。
//
// 组装是「消息 UID × 修剪状态」的纯函数：同一输入恒产出同一视图；修剪决策
// 一旦记入 PruneState 即单调固定（账本无移除路径），跨请求稳定复用、不回弹。
// KV cache 四铁律由此获得结构性保证：历史在两次压缩事件之间只尾部追加、修剪
// 状态只单调增长，故非触发轮相邻两次请求的组装产物严格「前缀稳定 + 尾部
// 追加/尾部裁剪」；全量压缩触发轮整段重置（低频前缀重置，豁免，Q1 修订）。
type contextAssembler struct {
	prunes *sessionPruneStates
}

func newContextAssembler(prunes *sessionPruneStates) *contextAssembler {
	return &contextAssembler{prunes: prunes}
}

// pruneState 返回会话的修剪状态账本；nil = 无会话标识或组装层未装配，
// 组装产物退化为历史原样。
func (a *contextAssembler) pruneState(sessionID string) *PruneState {
	if a == nil {
		return nil
	}
	return a.prunes.forSession(sessionID)
}

// assemble 返回模型可见消息视图（新切片；不修改入参与历史本体）。
// 压缩摘要消息原样通过（水位线锚，UID 为空天然免修剪）；其余消息按账本中
// 已记录的决策过滤内容——被滤掉的内容在组装产物中缺席（「已看过」注记由
// 票 07 在此位置追加）。「自上次组装后的增量」无需显式记账：两次组装之间
// 历史只尾部追加时，本次产物即上次产物加尾部增量。
func (a *contextAssembler) assemble(sessionID string, hist *message.History) []message.Message {
	if hist == nil {
		return nil
	}
	snapshot := hist.All()
	prunes := a.pruneState(sessionID)
	if prunes == nil {
		return snapshot
	}
	out := make([]message.Message, 0, len(snapshot))
	for _, msg := range snapshot {
		if isCompactSummaryMessage(msg) {
			out = append(out, msg)
			continue
		}
		out = append(out, applyPruneDecisions(msg, prunes))
	}
	return out
}

// isCompactSummaryMessage 判定全量压缩摘要消息（compact.go compactSummaryMessage
// 的唯一构造形态）。它出现在历史头部即全量压缩水位线，其后的消息才是修剪
// 过滤的作用域。
func isCompactSummaryMessage(msg message.Message) bool {
	return msg.Role == "assistant" && strings.HasPrefix(msg.Content, compactSummaryWrapper)
}

// seenContentNote 是「已看过」注记文案（父 spec 决策 6，对齐 Claude CHANGELOG
// 「Claude is told whether it has already seen a dropped image」）：图片/文件块
// 被剥的消息在组装产物中以此文本块告知模型——内容已看过、已从上下文移除，防止
// 模型因上下文缺图而重复读取。账本对图片与文档块不区分（同一动作剥离两类），
// 注记文案同粒度。注记是组装层产物，历史本体零改写。
const seenContentNote = "[已看过] 本条消息中的图片/文件已从上下文移除——你此前已看过这些内容，无需重新读取。"

// applyPruneDecisions 按账本中已记录的决策生成该消息的模型可见形态。决策是
// UID 的纯函数：Has 跨请求单调稳定（记录后永存），同一消息的可见形态因此
// 跨请求稳定复用、绝不回弹。无 UID 的消息（存量历史、压缩摘要）Has 恒
// false，整体免修剪（保守兼容）。msg 来自 History.All() 的克隆，原地修改安全。
func applyPruneDecisions(msg message.Message, prunes *PruneState) message.Message {
	if prunes == nil || msg.UID == "" {
		return msg
	}
	stripped := prunes.Has(msg.UID, PruneActionImageBlocks)
	truncated := prunes.Has(msg.UID, PruneActionToolResult)
	cleared := prunes.Has(msg.UID, PruneActionReasoning)
	if !stripped && !truncated && !cleared {
		return msg
	}
	if cleared {
		msg.ReasoningContent = ""
	}
	if stripped && len(msg.ContentBlocks) > 0 {
		// 与微压缩记账（micro_compact.go idlePruneMessageGain）同一剥离集合：
		// 图片与文档块同属重二进制内容，账本不区分（票 04 记账时按同一口径记录）。
		blocks := msg.ContentBlocks[:0]
		for _, block := range msg.ContentBlocks {
			if block.Type == message.ContentBlockImage || block.Type == message.ContentBlockDocument {
				continue
			}
			blocks = append(blocks, block)
		}
		msg.ContentBlocks = blocks
		if len(msg.ContentBlocks) == 0 {
			msg.ContentBlocks = nil
		}
		// 决策 6「被剥图告知语义」（票 07）：原位「图片→已看过注记」替换——
		// 模型在该消息位置看到注记而非空白，防止重复读取。账本 Has 单调 +
		// 本函数为纯函数 ⇒ 注记一旦出现恒定出现（触发轮之后组装产物重新稳定
		// 不回弹、重复组装不叠加），且只存在于组装产物，落盘 History 零改写。
		msg.ContentBlocks = append(msg.ContentBlocks, message.ContentBlock{Type: message.ContentBlockText, Text: seenContentNote})
	}
	if truncated && msg.Role == "tool" {
		// 账本按消息粒度记录：与空闲修剪记账（idlePruneMessageGain）同口径，
		// 消息内全部未截断结果渲染为占位符（全文在 transcript 侧）；已是
		// 占位符或 bash 溢写引用的不再二次截断。
		for i := range msg.ToolCalls {
			result := msg.ToolCalls[i].Result
			if strings.TrimSpace(result) == "" || isMicroCompactedToolResult(result) || isOffloadedToolResult(result) {
				continue
			}
			msg.ToolCalls[i].Result = truncatedToolResult(result)
		}
	}
	return msg
}
