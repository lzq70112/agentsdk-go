package api

import (
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	toolbuiltin "github.com/lzq70112/agentsdk-go/pkg/tool/builtin"
)

const microCompactToolResultPrefix = "[output truncated, "

// 空闲修剪参数（父 spec 决策 12，comate ADR-0031 同款）：修剪只发生在会话
// 空闲 ≥ IdlePruneGap（默认 3 小时）之后的下一轮开始前的一次显式边界事件，
// 且必须越过最小收益门槛——收益不足时不值得打掉一次前缀缓存尾部。热缓存
// 期间绝不修剪：热会话的上下文增长由全量压缩（token 水位维持现状）与反应式
// 压缩（prompt_too_long）兜底。
const (
	// defaultIdlePruneGap 是空闲触发阈值的默认值。
	defaultIdlePruneGap = 3 * time.Hour
	// idlePruneMinItemGain 是单条消息的修剪收益下限（tokens）。
	idlePruneMinItemGain = 200
	// idlePruneMinTotalGain 是一次修剪事件的总额外收益下限（tokens）。
	idlePruneMinTotalGain = 5000
	// idlePruneKeepRecentToolResults 是永不截断的最近工具结果条数。
	idlePruneKeepRecentToolResults = 5
)

// sessionIdleTimes 记录各会话的最近活动时刻（回合结束时刻），是空闲修剪的
// 起算点：会话空闲时长 = 当前时刻 − 最近一次回合结束。回合进行中（热缓存）
// 不产生新的起算点，也不触发修剪。
type sessionIdleTimes struct {
	mu   sync.Mutex
	last map[string]time.Time
}

func newSessionIdleTimes() *sessionIdleTimes {
	return &sessionIdleTimes{last: map[string]time.Time{}}
}

// touch 把会话的最近活动时刻推进到当前时刻（回合结束时调用）。
func (s *sessionIdleTimes) touch(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if s == nil || sessionID == "" {
		return
	}
	s.mu.Lock()
	capTracked(s.last)
	s.last[sessionID] = time.Now()
	s.mu.Unlock()
}

// since 返回会话的空闲时长；ok=false 表示该会话尚无活动记录（从未跑过回合，
// 无从起算空闲，保守不触发修剪）。
func (s *sessionIdleTimes) since(sessionID string, now time.Time) (time.Duration, bool) {
	sessionID = strings.TrimSpace(sessionID)
	if s == nil || sessionID == "" {
		return 0, false
	}
	s.mu.Lock()
	t, ok := s.last[sessionID]
	s.mu.Unlock()
	if !ok {
		return 0, false
	}
	return now.Sub(t), true
}

// maybeIdlePrune 是空闲触发的修剪边界事件（票 04）：会话空闲 ≥ cfg.IdlePruneGap
// 之后的下一轮开始前调用一次（先于压缩预检）。通过空闲门后扫描旧回合候选，
// 记账式写入修剪状态（UID → 动作），History 本体与落盘零改写——模型可见上下文
// 的裁剪由 ContextAssembler（context_assembler.go）在组装时生效。
//
// 收益门槛（token 估算沿用 NaiveCounter 口径，与组装计数同源）：单条消息修剪
// 收益 ≥ idlePruneMinItemGain 才入账；一次事件总收益 ≥ idlePruneMinTotalGain
// 才提交（否则整体放弃，一条不记）。最近 idlePruneKeepRecentToolResults 条
// 工具结果永不截断。返回是否发生了记账；记账写入失败返回错误（调用方记日志，
// 不中断回合——缺失的决策由下一次空闲事件补记）。
func (c *compactor) maybeIdlePrune(sessionID string, hist *message.History) (bool, error) {
	if c == nil || hist == nil || !c.cfg.Enabled || c.cfg.IdlePruneGap < 0 {
		return false, nil
	}
	st := c.prunes.forSession(sessionID)
	if st == nil {
		return false, nil
	}
	if idle, ok := c.idles.since(sessionID, time.Now()); !ok || idle < c.cfg.IdlePruneGap {
		return false, nil
	}

	snapshot := hist.All()
	// 回合边界：候选区间不得越过当前回合起点（最后一条真实 user 消息）。
	// 当前回合内的工具结果被压成占位符后，模型会在同一回合内反复重读同一文件
	// 而空转；对齐 comate preserve_turn 语义——回合内的工作材料在回合结束前
	// 原样保留。扫描不到真实 user 消息（如全量压缩把用户输入折进摘要后的
	// 历史）时没有可靠边界，直接不修剪：把无锚状态下的一切都当旧历史压掉，
	// 恰恰会压光当前回合的工作材料（2026-12-02 生产事故根因）。
	turnStart := -1
	for i := len(snapshot) - 1; i >= 0; i-- {
		if isRealUserMessage(snapshot[i]) {
			turnStart = i
			break
		}
	}
	if turnStart < 0 {
		return false, nil
	}

	// 最近工具结果保护线：从历史尾部数的第 N 条 tool 消息下标，其后的工具
	// 结果（含自身）永不截断。
	toolFloor := len(snapshot)
	kept := 0
	for i := len(snapshot) - 1; i >= 0 && kept < idlePruneKeepRecentToolResults; i-- {
		if snapshot[i].Role == "tool" {
			toolFloor = i
			kept++
		}
	}

	type pruneCandidate struct {
		uid     string
		actions []PruneAction
	}
	var candidates []pruneCandidate
	totalGain := 0
	for i := 0; i < turnStart; i++ {
		msg := snapshot[i]
		if isSyntheticMessage(msg) || msg.UID == "" {
			continue // 环境事实类合成消息与无 UID 的存量消息原样保留，不参与修剪
		}
		gain, actions := idlePruneMessageGain(msg, st, i < toolFloor)
		if gain < idlePruneMinItemGain || len(actions) == 0 {
			continue
		}
		candidates = append(candidates, pruneCandidate{uid: msg.UID, actions: actions})
		totalGain += gain
	}
	if totalGain < idlePruneMinTotalGain {
		return false, nil
	}
	for _, cand := range candidates {
		for _, action := range cand.actions {
			if err := st.Record(cand.uid, action); err != nil {
				return true, err
			}
		}
	}
	return true, nil
}

// idlePruneMessageGain 估算把一条消息按「尚未记录的动作」修剪后能省下多少
// token（NaiveCounter 口径：原消息与修剪后形态各计一次取差），并返回本次要
// 记入账本的动作集合。toolEligible=false 时跳过 ToolResult 动作（最近工具
// 结果保护窗口内）。已是占位符或 bash 溢写引用的结果不再二次截断。
func idlePruneMessageGain(msg message.Message, st *PruneState, toolEligible bool) (int, []PruneAction) {
	counter := message.NaiveCounter{}
	base := counter.Count(msg)
	candidate := message.CloneMessage(msg)
	var actions []PruneAction
	if !st.Has(msg.UID, PruneActionReasoning) && candidate.ReasoningContent != "" {
		candidate.ReasoningContent = ""
		actions = append(actions, PruneActionReasoning)
	}
	if !st.Has(msg.UID, PruneActionImageBlocks) && hasHeavyContentBlocks(candidate) {
		blocks := candidate.ContentBlocks[:0]
		for _, block := range candidate.ContentBlocks {
			if block.Type == message.ContentBlockImage || block.Type == message.ContentBlockDocument {
				continue
			}
			blocks = append(blocks, block)
		}
		candidate.ContentBlocks = blocks
		if len(candidate.ContentBlocks) == 0 {
			candidate.ContentBlocks = nil
		}
		actions = append(actions, PruneActionImageBlocks)
	}
	if toolEligible && candidate.Role == "tool" && !st.Has(msg.UID, PruneActionToolResult) {
		truncatedAny := false
		for i := range candidate.ToolCalls {
			result := candidate.ToolCalls[i].Result
			if strings.TrimSpace(result) == "" || isMicroCompactedToolResult(result) || isOffloadedToolResult(result) {
				continue
			}
			candidate.ToolCalls[i].Result = truncatedToolResult(result)
			truncatedAny = true
		}
		if truncatedAny {
			actions = append(actions, PruneActionToolResult)
		}
	}
	if len(actions) == 0 {
		return 0, nil
	}
	return base - counter.Count(candidate), actions
}

// hasHeavyContentBlocks 判定消息是否携带重二进制内容块（图片/文档）。与
// context_assembler.go applyPruneDecisions 的剥离集合同口径。
func hasHeavyContentBlocks(msg message.Message) bool {
	for _, block := range msg.ContentBlocks {
		if block.Type == message.ContentBlockImage || block.Type == message.ContentBlockDocument {
			return true
		}
	}
	return false
}

// isOffloadedToolResult 判定 bash 输出溢写占位符（pkg/tool/builtin
// formatBashOutputReference）。占位符携带落盘路径与头尾预览，再截断会把
// 路径截掉、模型永远拿不回全文。按前缀判定即可：退出码注释会拼在占位符
// 尾部，不能要求 "]" 结尾。
func isOffloadedToolResult(result string) bool {
	return strings.HasPrefix(result, toolbuiltin.BashOutputReferencePrefix)
}

func truncatedToolResult(result string) string {
	return fmt.Sprintf("[output truncated, %d chars]", utf8.RuneCountInString(result))
}

func isMicroCompactedToolResult(result string) bool {
	return strings.HasPrefix(result, microCompactToolResultPrefix) && strings.HasSuffix(result, " chars]")
}
