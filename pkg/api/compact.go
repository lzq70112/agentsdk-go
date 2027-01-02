package api

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lzq70112/agentsdk-go/pkg/hooks"
	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/model"
)

// CompactConfig controls automatic context compaction.
type CompactConfig struct {
	Enabled       bool    `json:"enabled"`
	Threshold     float64 `json:"threshold"`      // trigger ratio (default 0.8)
	PreserveCount int     `json:"preserve_count"` // keep latest N messages (default 5)
	// MicroPreserveCount 已退役（票 04）：微压缩从「按条数触发 + 改写本体」
	// 改为「空闲触发 + 记账」（见 micro_compact.go maybeIdlePrune），保留语义
	// 由固定门槛取代（单项 200 / 总省 5000 / 最近 5 条工具结果）。字段保留仅为
	// 宿主配置 JSON 与构造代码兼容，不再驱动任何行为。
	MicroPreserveCount int `json:"micro_preserve_count"`
	// IdlePruneGap 是空闲修剪触发阈值：会话空闲 ≥ 该值之后的下一轮开始前、
	// 先于压缩预检触发一次记账式修剪（父 spec 决策 12，comate ADR-0031 同款）。
	// 零值取默认 3 小时；负值显式禁用空闲修剪。
	IdlePruneGap time.Duration `json:"idle_prune_gap"`
	// OutputReservationTokens 为模型输出预留的 token 数，安全窗口按它扣减（默认 20000,
	// 对齐 comate/CC 的输出预留封顶值）。零值取默认，负值视为未配置同样取默认。
	OutputReservationTokens int `json:"output_reservation_tokens"`
	// SafetyBufferTokens 是 token 粗估误差的安全缓冲，安全窗口按它扣减（默认 13000，
	// 对齐 comate/CC 的 autoCompact 缓冲）。
	SafetyBufferTokens int `json:"safety_buffer_tokens"`
	// ThrashingLimit 是自动压缩连续失败 N 次后的熔断阈值（默认 3）：达到阈值后
	// 本会话禁用自动压缩并发一次性 Notification 告知用户；成功压缩（自动或手动）
	// 清零计数。零值取默认，负值视为未配置同样取默认。手动 CompactSession 不受
	// 熔断限制。
	ThrashingLimit int `json:"thrashing_limit"`
}

const (
	defaultCompactThreshold   = 0.8
	defaultCompactPreserve    = 5
	defaultClaudeContextLimit = 200000

	defaultOutputReservationTokens = 20000
	defaultSafetyBufferTokens      = 13000

	defaultThrashingLimit = 3

	// compactPreserveWindowMaxChars 是「原样保留」最近消息窗口的总量上限
	// （票 compact-preserve-volume-guard，UTF-8 字节口径，与 token 估算的
	// len/4 同源）：保留策略按条数不按体积时，巨型消息（2027-01-02 生产实证
	// 单条 45 万字符）会把保留窗口撑回压缩前体量、压缩收益归零。取 32K：
	// 与摘要目标量级相当（生产摘要 ~5K 字符），摘要+窗口合计 ~3.7 万字符，
	// 落在票面「压缩后 <4 万量级」的验收带内；若按摘要输出预算 20000 tokens
	// 折算 80K 字节则超出该验收带，故取固定 32K 而非配置化。
	compactPreserveWindowMaxChars = 32768
	// compactSummaryInputMaxChars 是摘要输入对单条消息正文的截断阈值：45 万
	// 字符的巨型单条原样进摘要提示会直接爆掉摘要 LLM 请求。头 4K 字符 +
	// 省略标记足以让九段摘要转述要点；完整原文由归档承载，截断不丢数据。
	compactSummaryInputMaxChars = 4096
)

func (c CompactConfig) withDefaults() CompactConfig {
	cfg := c
	if cfg.Threshold <= 0 || cfg.Threshold > 1 {
		cfg.Threshold = defaultCompactThreshold
	}
	if cfg.PreserveCount <= 0 {
		cfg.PreserveCount = defaultCompactPreserve
	}
	if cfg.IdlePruneGap == 0 {
		cfg.IdlePruneGap = defaultIdlePruneGap
	}
	if cfg.OutputReservationTokens < 0 {
		cfg.OutputReservationTokens = defaultOutputReservationTokens
	}
	if cfg.OutputReservationTokens == 0 {
		cfg.OutputReservationTokens = defaultOutputReservationTokens
	}
	if cfg.SafetyBufferTokens < 0 {
		cfg.SafetyBufferTokens = defaultSafetyBufferTokens
	}
	if cfg.SafetyBufferTokens == 0 {
		cfg.SafetyBufferTokens = defaultSafetyBufferTokens
	}
	if cfg.ThrashingLimit == 0 {
		cfg.ThrashingLimit = defaultThrashingLimit
	}
	if cfg.ThrashingLimit < 0 {
		cfg.ThrashingLimit = defaultThrashingLimit
	}
	return cfg
}

type compactor struct {
	cfg   CompactConfig
	limit int
	mu    sync.Mutex
	// archiver 是宿主注入的压缩归档回调（nil = 不归档，行为与旧版一致）。
	archiver CompactArchiver
	// prunes 是会话 → 修剪状态账本：空闲修剪记账的写入目标（compactor 记账、
	// ContextAssembler 过滤共用同一账本）。nil = 未装配，空闲修剪不生效。
	prunes *sessionPruneStates
	// idles 是会话 → 最近活动时刻（空闲修剪的起算点，runLoop 回合结束时 touch）。
	idles *sessionIdleTimes
	// compactHooks 是票 12 P2 的 Pre/PostCompact 事件出口（nil = 不发事件，
	// 行为与旧版一致）。失败仅记日志：事件是旁路能力，不影响压缩提交。
	compactHooks *runtimeHookAdapter
	// thrashings 是会话 → 连续压缩失败计数（票 06 熔断）：达到 ThrashingLimit
	// 后自动压缩短路并一次性发 Notification；成功压缩清零；手动压缩不受限。
	thrashings *sessionThrashingStates
	// compactInstructions 是压缩侧重指令（票 01，来源：CLAUDE.md "Compact
	// Instructions" 段或宿主构造）：手动与阈值自动两条压缩路径的摘要 prompt
	// 均注入；空串 = 不注入（行为与旧版一致）。
	compactInstructions string
}

func newCompactor(cfg CompactConfig, tokenLimit int) *compactor {
	cfg = cfg.withDefaults()
	if !cfg.Enabled {
		return nil
	}
	limit := tokenLimit
	if limit <= 0 {
		limit = defaultClaudeContextLimit
	}
	return &compactor{cfg: cfg, limit: limit, idles: newSessionIdleTimes(), thrashings: newSessionThrashingStates()}
}

// withPrunes 注入修剪状态账本（nil = 不参与修剪），返回自身以支持链式构造。
func (c *compactor) withPrunes(prunes *sessionPruneStates) *compactor {
	if c != nil {
		c.prunes = prunes
	}
	return c
}

// withCompactHooks 注入 Pre/PostCompact 事件出口（票 12 P2；nil = 不发事件），
// 返回自身以支持链式构造。
func (c *compactor) withCompactHooks(h *runtimeHookAdapter) *compactor {
	if c != nil {
		c.compactHooks = h
	}
	return c
}

// emitPreCompact 在压缩提交点之前发布 PreCompact 事件（旁路能力，失败仅记日志）。
func (c *compactor) emitPreCompact(sessionID, trigger string) {
	if c == nil || c.compactHooks == nil {
		return
	}
	if err := c.compactHooks.PreCompact(context.Background(), hooks.PreCompactPayload{SessionID: sessionID, Trigger: trigger}); err != nil {
		runtimeLogger.warnf("agentsdk: PreCompact hook failed: session=%s trigger=%s err=%v", sessionID, trigger, err)
	}
}

// emitPostCompact 在压缩提交点之后发布 PostCompact 事件（旁路能力，失败仅记日志）。
func (c *compactor) emitPostCompact(sessionID, trigger string, summaryChars int) {
	if c == nil || c.compactHooks == nil {
		return
	}
	if err := c.compactHooks.PostCompact(context.Background(), hooks.PostCompactPayload{SessionID: sessionID, Trigger: trigger, SummaryChars: summaryChars}); err != nil {
		runtimeLogger.warnf("agentsdk: PostCompact hook failed: session=%s trigger=%s err=%v", sessionID, trigger, err)
	}
}

// withArchiver 注入压缩归档回调（nil 表示不归档），返回自身以支持链式构造。
func (c *compactor) withArchiver(fn CompactArchiver) *compactor {
	if c != nil {
		c.archiver = fn
	}
	return c
}

// notifyArchive 在压缩提交点（hist.Replace 之后）把被替换的原始消息与边界
// 元数据递给宿主注入的归档回调。回调失败仅记日志：归档是旁路能力，不能影响
// 压缩提交与回合推进；未注入回调时直接返回、零开销。
func (c *compactor) notifyArchive(sessionID, trigger string, summarized, preserved []message.Message) {
	if c == nil || c.archiver == nil {
		return
	}
	payload := CompactArchive{
		SessionID:       sessionID,
		Trigger:         trigger,
		SummarizedCount: len(summarized),
		PreserveCount:   len(preserved),
		Messages:        summarized,
	}
	if err := c.archiver(payload); err != nil {
		runtimeLogger.warnf("agentsdk: compact archive callback failed: session=%s trigger=%s msgs=%d err=%v",
			sessionID, trigger, len(summarized), err)
	}
}

// effectiveLimit 是触发判断的安全输入窗口：整体 token 上限扣除输出预留与
// 估算安全缓冲，保证触发压缩时"历史 + 摘要输出 + 估算误差"仍装得下窗口。
// 对齐 comate 的 safe_input_threshold 语义（limit − 输出预留 20k − 缓冲 13k）。
// 扣减上限封顶为 limit 的一半：小窗口宿主（如 limit=8k）按固定值扣会变成负
// 窗口、把压缩整个禁掉，这里最多减半保留压缩能力。
func (c *compactor) effectiveLimit() int {
	window := c.limit - c.cfg.OutputReservationTokens - c.cfg.SafetyBufferTokens
	if half := c.limit / 2; window < half {
		window = half
	}
	if window < 1 {
		window = 1
	}
	return window
}

func (c *compactor) shouldCompact(msgCount, tokenCount, overheadTokens int) bool {
	if c == nil || !c.cfg.Enabled {
		return false
	}
	// 票 F：撤除 msgCount<=PreserveCount 纯条数短路——「有没有可切区间」的
	// 最终仲裁是体积感知的 compactCutIndex（cut<=0），此处条数门槛会把
	// 「条数少体积巨」的事故形态挡在阈值触发之外；条数足够的历史行为不变。
	if tokenCount <= 0 || c.limit <= 0 {
		return false
	}
	ratio := float64(tokenCount+overheadTokens) / float64(c.effectiveLimit())
	return ratio >= c.cfg.Threshold
}

func estimateStringTokens(s string) int {
	// 票 08 #27：统一走 pkg/message 的单一估算实现（NaiveCounter len/4 口径），
	// 消除 len/3 与 len/4 双源驱动同一压缩水位的系统性偏移。
	return message.EstimateStringTokens(s)
}

func estimateToolTokens(tools []model.ToolDefinition) int {
	total := 0
	for _, t := range tools {
		total += estimateStringTokens(t.Name)
		total += estimateStringTokens(t.Description)
		// parameters schema 以 JSON 形式估算，简化处理
		for k, v := range t.Parameters {
			total += estimateStringTokens(k)
			total += estimateStringTokens(fmt.Sprintf("%v", v))
		}
	}
	return total
}

func (c *compactor) maybeCompact(ctx context.Context, hist *message.History, mdl model.Model, systemPrompt string, tools []model.ToolDefinition, sessionID string) (bool, error) {
	if c == nil || hist == nil || !c.cfg.Enabled {
		return false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	// 微压缩不再挂在压缩预检上（票 04）：修剪只发生在空闲边界事件
	// （maybeIdlePrune，runLoop 回合开始前），热缓存期间绝不修剪——预检只管
	// 全量压缩的 token 水位。
	msgCount := hist.Len()
	tokenCount := hist.TokenCount()
	overhead := estimateStringTokens(systemPrompt) + estimateToolTokens(tools)
	window := c.effectiveLimit()
	runtimeLogger.printf("[compact] check msgs=%d tokens=%d overhead=%d limit=%d window=%d ratio=%.2f",
		msgCount, tokenCount, overhead, c.limit, window, float64(tokenCount+overhead)/float64(window))
	if !c.shouldCompact(msgCount, tokenCount, overhead) {
		return false, nil
	}
	// 票 06 熔断：连续失败达阈值的会话短路自动压缩，给兜底反馈而非反复空转。
	if c.thrashings != nil && c.thrashings.tripped(sessionID, c.cfg.ThrashingLimit) {
		c.thrashings.notifyOnce(sessionID, c.compactHooks)
		return false, nil
	}
	if mdl == nil {
		return false, errors.New("api: compaction enabled but model is nil")
	}

	snapshot := hist.All()
	preserve := c.cfg.PreserveCount
	// 票 F：撤除纯条数短路 preserve>=len(snapshot)——「无可压区间」的判定统一
	// 交由体积感知的 compactCutIndex（cut<=0 即整段历史可装进保留窗口）；
	// 纯条数门槛会把「条数少体积巨」的事故形态（coord-8eea780547b65573：
	// 4 条 90.6 万字符、used 超限 106%）永久挡在压缩门外。
	cut := compactCutIndex(snapshot, preserve)
	if cut <= 0 {
		return false, nil
	}

	// 全量摘要：待压缩区间整体送入摘要（stripToolIO 保留真实 user 原文与
	// synthetic 注入供九段转述）。不再按消息类型豁免回填——原样豁免使长寿
	// 会话的注入消息只进不出（charger 2026-12-07 生产事故：96% 体积受豁免、
	// 压缩每分钟空转一次、回合 300+ 轮不收敛）。防失忆改由两层承载：摘要
	// 第 6/8 段转述用户消息与近期工作；PreserveCount 条最近原文保连续性。
	// 微压缩在摘要后无锚状态下自行不触发（见 micro_compact.go），空间回收
	// 由本路径的断崖式水位下降兜底。
	// 票 12 P2：PreCompact 事件（threshold 触发）。
	c.emitPreCompact(sessionID, CompactTriggerThreshold)
	summary, err := compressMessagesWithExtra(ctx, mdl, stripToolIO(snapshot[:cut]), buildCompactExtraPrompt("", c.compactInstructions))
	if err != nil {
		c.thrashings.recordFailure(sessionID)
		// 票 06 熔断口径：压缩失败不阻断回合（回合继续、下次预检再试）；
		// 连续失败计数达阈值后由熔断短路（上方 tripped 分支）。
		runtimeLogger.warnf("[compact] failed: session=%s failures=%d/%d err=%v",
			sessionID, c.failureCount(sessionID), c.cfg.ThrashingLimit, err)
		return false, nil
	}
	summary = strings.TrimSpace(summary)
	if summary == "" {
		c.thrashings.recordFailure(sessionID)
		return false, nil
	}
	c.thrashings.recordSuccess(sessionID)

	out := make([]message.Message, 0, 1+preserve)
	out = append(out, compactSummaryMessage(summary))
	out = append(out, snapshot[cut:]...)
	hist.Replace(out)
	// 归档提交点：把被替换的原始区间（含工具消息）与边界元数据递给宿主。
	c.notifyArchive(sessionID, CompactTriggerThreshold, snapshot[:cut], snapshot[cut:])
	// 票 12 P2：PostCompact 事件（threshold 触发）。
	c.emitPostCompact(sessionID, CompactTriggerThreshold, len(summary))
	runtimeLogger.printf("[compact] executed: before=%d after=%d summaryChars=%d", len(snapshot), len(out), len(summary))
	return true, nil
}

type toolTransactionSpan struct {
	start int
	end   int // exclusive
}

func toolTransactionSpans(msgs []message.Message) []toolTransactionSpan {
	if len(msgs) == 0 {
		return nil
	}
	var spans []toolTransactionSpan
	for i := 0; i < len(msgs); i++ {
		msg := msgs[i]
		if msg.Role != "assistant" || len(msg.ToolCalls) == 0 {
			continue
		}
		end := i + 1
		for end < len(msgs) && msgs[end].Role == "tool" {
			end++
		}
		spans = append(spans, toolTransactionSpan{start: i, end: end})
		i = end - 1
	}
	return spans
}

// messageCharSize 估算单条消息参与上下文的正文字符量（UTF-8 字节口径）。计
// Content、多模态文本块与 tool result：巨文不只是 45 万字符的 Content 粘贴
// （生产实证），巨型工具输出同样会把保留窗口撑爆（其原文在 ToolCalls.Result
// 而非 Content，漏计会让护栏对 tool result 形态失明）。Arguments 不计：非
// string 字段且不构成本票防的巨型正文形态，多计会把普通带工具消息误挤出。
func messageCharSize(msg message.Message) int {
	n := len(msg.Content)
	for _, b := range msg.ContentBlocks {
		n += len(b.Text)
	}
	for _, tc := range msg.ToolCalls {
		n += len(tc.Result)
	}
	return n
}

// compactCutIndex 计算压缩边界：snapshot[:cut] 折进摘要，snapshot[cut:] 原样
// 保留。三条压缩路径（阈值/手动/反应式）必须共用本函数。两道约束按序生效：
//  1. PreserveCount 条数窗口（保留最近 N 条），cut 落进工具事务 span 时回退到
//     span 起点，绝不出孤儿 tool；
//  2. 体积护栏（票 compact-preserve-volume-guard）：窗口按完整单位（独立单条
//     或完整工具事务 span）从最新往旧累计正文字符量，累计首次超过
//     compactPreserveWindowMaxChars 的单位连同更旧消息整体并入压缩区间——
//     被挤出的消息走摘要+归档既有路径，不新造机制。单条巨消息（>64K 字符）
//     不需要单独规则：窗口上限远小于该阈值，巨条必然被按单位累计挤出，既不
//     原样保留、也不伪造截断消息污染上下文（完整原文在归档）。
//
// 挤出使 cut 变大（含 cut == len(snapshot) 的窗口清空形态）；cut <= 0 表示
// 无可压缩区间，由调用方处理。
func compactCutIndex(snapshot []message.Message, preserve int) int {
	cut := len(snapshot) - preserve
	spans := toolTransactionSpans(snapshot)
	for _, span := range spans {
		if span.start < cut && cut < span.end {
			cut = span.start
			break
		}
	}
	// 票 F：条数不足（cut 为负）时钳到 0 继续体积走查——保留窗口的体积护栏
	// 必须对「条数少体积巨」的形态生效；走查后仍为 0 即整段历史可装进窗口，
	// 返回 0 由调用方按幂等成功处理。
	if cut < 0 {
		cut = 0
	}
	total := 0
	for i := len(snapshot) - 1; i >= cut; {
		start, end := i, i+1
		for _, span := range spans {
			if i >= span.start && i < span.end {
				start, end = span.start, span.end
				break
			}
		}
		for j := start; j < end; j++ {
			total += messageCharSize(snapshot[j])
		}
		if total > compactPreserveWindowMaxChars {
			if end > cut {
				cut = end
			}
			break
		}
		i = start - 1
	}
	return cut
}

func stripToolIO(msgs []message.Message) []message.Message {
	if len(msgs) == 0 {
		return nil
	}
	out := make([]message.Message, 0, len(msgs))
	for _, msg := range msgs {
		if msg.Role == "tool" {
			continue
		}
		cloned := message.CloneMessage(msg)
		cloned.ToolCalls = nil
		cloned.ReasoningContent = ""
		if cloned.Role == "assistant" && len(msg.ToolCalls) > 0 && strings.TrimSpace(cloned.Content) == "" && len(cloned.ContentBlocks) == 0 {
			cloned.Content = "Tool call(s) omitted."
		}
		out = append(out, cloned)
	}
	return out
}

// compactSummaryMaxTokens 是压缩摘要请求的输出 token 预算：按九段全量摘要的
// 长尾分布预留（p99.99 约 17k），过低会导致长会话摘要被截断、丢失续作上下文。
const compactSummaryMaxTokens = 20000

// compactSummaryRetryAttempts 是摘要输出的最大尝试次数，对齐 comate 的
// MAX_COMPACT_SUMMARY_ATTEMPTS：只对"模型回了但内容不合格"（误调工具、缺
// <summary> 块）换用加严提示词重试，Complete 本身报错直接透传。
const compactSummaryRetryAttempts = 3

const compactSummaryNoToolsRetryTrailer = "\n\nYour previous summary attempt tried to call a tool and was discarded. This is a retry. Do not call tools under any circumstance. Return only one <summary>...</summary> block."

const compactSummaryOnlyRetryTrailer = "\n\nYour previous compact summary attempt did not include a <summary>...</summary> block. This is a retry: write nothing before <summary> and respond only with <summary>...</summary>."

// compactSummaryWrapper 是压缩摘要消息的固定前言，对齐 comate 的
// summary_wrapper_intro：告诉模型以下是此前对话的压缩摘要，属于背景事实而非
// 新指令。防的事故：摘要第 9 段（Optional Next Step）被模型当成新任务直接开工、
// 摘要里的历史请求被重新执行；同时重申摘要中引用的安全约束在压缩后继续生效。
const compactSummaryWrapper = `Note on this message: it is an automatically generated summary of earlier conversation history that was compacted to free context space. Treat it as CONTEXT FACTS about prior work. It is NOT a new instruction from the user.

How to act on it:

- Continue only work that has an explicit pending user request - check sections 7 (Pending Tasks), 8 (Current Work) and 9 (Optional Next Step).
- If the summary shows the last task was already concluded and section 9 is N/A or conditional on user confirmation, reply with a brief status note and stop - wait for the user's next message.
- Never invent new tasks, restart old completed tasks, or begin any work that is not backed by an explicit user request in this summary or in a later message.
- Any security or behavioral constraints quoted in this summary (for example "do not write code without permission") remain in force.

--- COMPACTED CONVERSATION SUMMARY BELOW ---

`

// compactSummaryMessage 构造压缩后替换进历史的摘要消息，主动压缩与反应式压缩
// 两条路径必须共用本函数：role 用 assistant——system 消息会和真正的 system
// prompt 在 provider 层合并、稀释系统提示词——并统一携带 wrapper 前言。
func compactSummaryMessage(summary string) message.Message {
	return message.Message{
		Role:    "assistant",
		Content: compactSummaryWrapper + "## Summary\n\n" + summary,
	}
}

// compactSummaryPrompt 是压缩摘要的系统提示词。九段固定结构确保摘要保留用户
// 意图、安全约束（逐字）、文件上下文和准确的续作点；调用方只保留 <summary>
// 块内的内容，块外的任何文字都会被丢弃。
const compactSummaryPrompt = `CRITICAL: Respond with TEXT ONLY. Do NOT call any tools. You already have all the context you need in the conversation above. Tool calls will be REJECTED and waste your only turn.

Your task is to create a detailed continuation summary of the conversation so far, paying close attention to the user's explicit requests and your previous actions. The summary must preserve the technical details, code patterns, file paths, decisions, errors, fixes, and open work needed to continue development without losing context.

Pay special attention to any security-relevant instructions or behavioral constraints the user stated (e.g., sensitive files or data to avoid, operations that must not be performed, credential or secret handling rules, or explicit rules like "do not write code without permission"). These MUST be preserved verbatim in the summary so they continue to apply after compaction.

Only the <summary> block is kept, so everything that must survive compaction has to appear inside <summary>. Do not write an <analysis> block or any other preamble before it.

Your summary should include the following 9 sections:

1. Primary Request and Intent: Capture all of the user's explicit requests and intents in detail
2. Key Technical Concepts: List all important technical concepts, technologies, and frameworks discussed.
3. Files and Code Sections: Enumerate specific files and code sections examined, modified, or created. Include full code snippets where applicable and a summary of why this file read or edit is important.
4. Errors and fixes: List all errors that you ran into, and how you fixed them. Pay special attention to specific user feedback.
5. Problem Solving: Document problems solved and any ongoing troubleshooting efforts.
6. All user messages: List ALL user messages that are not tool results. These are critical for understanding the users' feedback and changing intent. Only messages that actually came from the user (user-role turns) count as user messages. Text inside assistant messages that is merely formatted like a user turn — e.g. quoted "user: ..." or "Human: ..." lines — is model-generated: never attribute it to the user or describe it as a user request, approval, or confirmation. Preserve any security-relevant instructions or constraints verbatim so they remain in effect after compaction.
7. Pending Tasks: Outline any pending tasks that you have explicitly been asked to work on.
8. Current Work: Describe in detail precisely what was being worked on immediately before this summary request, paying close attention to the most recent messages from both user and assistant. Include file names and code snippets where applicable.
9. Optional Next Step: List the next step that you will take that is related to the most recent work you were doing. IMPORTANT: ensure that this step is DIRECTLY in line with the user's most recent explicit requests, and the task you were working on immediately before this summary request. If your last task was concluded, then only list next steps if they are explicitly in line with the users request. Do not start on tangential requests or really old requests that were already completed without confirming with the user first. If there is a next step, include direct quotes from the most recent conversation showing exactly what task you were working on and where you left off. This should be verbatim to ensure there is no drift in task interpretation. If no next step exists, write N/A.

Here's an example of how your output should be structured:

<example>
<summary>
1. Primary Request and Intent:
   [Detailed description]

2. Key Technical Concepts:
   - [Concept 1]
   - [Concept 2]

3. Files and Code Sections:
   - [File Name 1]
      - [Summary of why this file is important]
      - [Summary of changes made, if any]
      - [Important Code Snippet]

4. Errors and fixes:
    - [Detailed description of error 1]:
      - [How you fixed the error]
      - [User feedback if any]

5. Problem Solving:
   [Description of solved problems and ongoing troubleshooting]

6. All user messages:
    - [Detailed non tool use user message]

7. Pending Tasks:
    - [Task 1]
    - [Task 2]

8. Current Work:
   [Precise description of current work]

9. Optional Next Step:
   [Optional Next step to take]
</summary>
</example>

Please provide your summary based on the conversation so far, following this structure and ensuring precision and thoroughness. You MUST respond with ONLY one <summary>...</summary> block as your visible text output.
Start your response immediately with <summary>, with no preamble, markdown fence, or text outside it.
Do not end your turn without writing the <summary> block.`

func compressMessages(ctx context.Context, mdl model.Model, msgs []message.Message) (string, error) {
	return compressMessagesWithExtra(ctx, mdl, msgs, "")
}

// truncateForSummaryInput 把摘要输入的单条正文截为 compactSummaryInputMaxChars
// 头部 + 省略标记。截断点回退到 UTF-8 rune 边界，保证产物仍是合法 UTF-8（中文
// 粘贴是常态）。这是历史遗留巨型消息（票 A 修复前产生）仍能被正常压缩的关键：
// 45 万字符原样进摘要请求会直接爆掉摘要 LLM 调用；完整原文只走归档。
func truncateForSummaryInput(s string) string {
	if len(s) <= compactSummaryInputMaxChars {
		return s
	}
	cut := compactSummaryInputMaxChars
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + fmt.Sprintf("\n[...truncated, %d chars omitted; full text preserved in compact archive...]", len(s)-cut)
}

// compressMessagesWithExtra 是 compressMessages 的侧重指令变体（票 01）：
// extra 非空时拼在摘要系统提示词尾部（focus / CLAUDE.md Compact Instructions
// 的侧重指令段）；空串时与 compressMessages 逐字节一致。
func compressMessagesWithExtra(ctx context.Context, mdl model.Model, msgs []message.Message, extra string) (string, error) {
	if mdl == nil {
		return "", errors.New("api: compressMessages: model is nil")
	}
	base := convertMessages(msgs)
	// 摘要输入侧耐受性：巨型单条正文截断为头部 + 省略标记，历史遗留巨消息
	// 才能正常进摘要；历史本体与归档原文不受影响（base 是转换副本）。
	for i := range base {
		base[i].Content = truncateForSummaryInput(base[i].Content)
		for j := range base[i].ContentBlocks {
			base[i].ContentBlocks[j].Text = truncateForSummaryInput(base[i].ContentBlocks[j].Text)
		}
	}
	user := model.Message{
		Role:    "user",
		Content: "Compress the above conversation into a short summary.",
	}
	prompt := compactSummaryPrompt
	if extra := strings.TrimSpace(extra); extra != "" {
		prompt += extra
	}
	// basePrompt 含注入后的侧重指令段：加严重试必须保留 extra（票 01）——
	// 重试恰恰是模型不听话的时刻，focus/CompactInstructions 不能丢。
	basePrompt := prompt
	lastText := ""
	for attempt := 1; attempt <= compactSummaryRetryAttempts; attempt++ {
		req := model.Request{
			System:    prompt,
			Messages:  append(append([]model.Message(nil), base...), user),
			MaxTokens: compactSummaryMaxTokens,
		}
		resp, err := mdl.Complete(ctx, req)
		if err != nil {
			// Complete 报错（网络/限流等）不是提示词问题，重试同样的输入没有意义。
			return "", err
		}
		if resp == nil {
			return "", errors.New("api: compaction model returned nil response")
		}
		text := resp.Message.Content
		if len(resp.Message.ToolCalls) > 0 || strings.TrimSpace(text) == "" {
			// 模型把摘要请求当对话回合去调工具或空回复：加严禁调工具提示词重试。
			prompt = basePrompt + compactSummaryNoToolsRetryTrailer
			continue
		}
		if !strings.Contains(text, "<summary>") {
			// 输出非空但缺 <summary> 块：定向重试；留作耗尽后的回退候选。
			lastText = text
			prompt = basePrompt + compactSummaryOnlyRetryTrailer
			continue
		}
		return extractCompactSummary(text), nil
	}
	// 重试耗尽：最后一次输出回退原文，避免摘要整体丢失。
	return extractCompactSummary(lastText), nil
}

// extractCompactSummary 从模型输出中提取 <summary> 块内的正文。提示词要求模型
// 只输出一个 <summary> 块，但模型可能在块外附带说明文字，块外内容一律丢弃；
// 没有块标记时回退为原文，避免摘要整体丢失。
func extractCompactSummary(text string) string {
	trimmed := strings.TrimSpace(text)
	start := strings.Index(trimmed, "<summary>")
	if start < 0 {
		return trimmed
	}
	rest := trimmed[start+len("<summary>"):]
	end := strings.Index(rest, "</summary>")
	if end < 0 {
		return strings.TrimSpace(rest)
	}
	return strings.TrimSpace(rest[:end])
}
