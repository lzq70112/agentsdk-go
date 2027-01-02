package api

import (
	"context"
	"errors"
	"net/http"
	"strings"

	anthropicsdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/openai/openai-go"
)

// errPromptTooLong 是空摘要降级路径返回的可诊断错误：调用方据此知道反应式
// 压缩未能产出摘要、爆窗请求不应原样重发（票 08 #28）。
var errPromptTooLongDegraded = errors.New("api: reactive compaction produced empty summary, degraded to head-trim")

// errReactiveNotPossible 是降级裁头也无空间（cut<=0）时返回的可诊断错误。
var errReactiveNotPossible = errors.New("api: reactive compaction cannot trim history below turn boundary")

// isPromptTooLongError 判定模型调用错误是否为上下文爆窗。判定优先级：
// ① HTTP status 结构化字段（anthropic/openai SDK 的 *apierror.Error 均携带
// StatusCode，errors.As 取回 413）——字符串匹配误伤面大（错误文案里碰巧
// 含 "413" 或 "prompt_too_long" 的非爆窗错误会被误判）；
// ② 字符串匹配兜底（覆盖流式错误被包装丢失类型、以及 OpenAI "context_length_exceeded"、
// Gemini "input token limit" 等非 413 措辞）（票 08 #28）。
func isPromptTooLongError(err error) bool {
	if err == nil {
		return false
	}
	var anthErr *anthropicsdk.Error
	if errors.As(err, &anthErr) {
		return anthErr.StatusCode == http.StatusRequestEntityTooLarge
	}
	var oaiErr *openai.Error
	if errors.As(err, &oaiErr) {
		return oaiErr.StatusCode == http.StatusRequestEntityTooLarge
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "prompt_too_long") ||
		strings.Contains(msg, "http 413") ||
		strings.Contains(msg, " 413") ||
		strings.Contains(msg, "statuscode: 413") ||
		strings.Contains(msg, "context_length_exceeded") ||
		strings.Contains(msg, "context length exceeded") ||
		strings.Contains(msg, "input token limit") ||
		strings.Contains(msg, "request too large")
}

func (c *compactor) reactiveCompact(ctx context.Context, hist *message.History, mdl model.Model, sessionID string) (bool, error) {
	if c == nil || hist == nil || mdl == nil {
		return false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	snapshot := hist.All()
	preserve := c.cfg.PreserveCount / 2
	if preserve < 1 {
		preserve = 1
	}
	if preserve >= len(snapshot) {
		return false, nil
	}

	cut := len(snapshot) - preserve
	for _, span := range toolTransactionSpans(snapshot) {
		if span.start < cut && cut < span.end {
			cut = span.start
			break
		}
	}
	if cut <= 0 {
		return false, nil
	}

	// 票 12 P2：PreCompact 事件（reactive 触发）。
	c.emitPreCompact(sessionID, CompactTriggerReactive)

	// 与阈值压缩路径同语义：待压缩区间全量送摘要（含真实 user 与 synthetic
	// 注入，stripToolIO 保留其原文供九段转述），不按类型豁免回填。
	// prompt too long 兜底压缩更要断崖回收——它触发时上下文已经爆窗。
	// 微压缩（记账式修剪）不挂在反应式路径上：它是热事件，修剪只走空闲
	// 边界事件（票 04），爆窗空间回收由本路径的裁头断崖兜底。
	// 票 01 验收后小修（L1）：兜底压缩同样注入 CLAUDE.md "Compact
	// Instructions" 侧重——本 compactor（reactiveCompactor 兜底构造）已携带
	// compactInstructions，消费入口必须与阈值路径同通道，否则声明与实现不符。
	summary, err := compressMessagesWithExtra(ctx, mdl, stripToolIO(snapshot[:cut]), buildCompactExtraPrompt("", c.compactInstructions))
	if err != nil {
		return false, err
	}
	summary = strings.TrimSpace(summary)
	if summary == "" {
		// 票 08 #28：摘要为空时绝不能原样重发爆窗请求（旧版 return false,nil
		// 会让调用方无限重试直到再爆窗）。降级走裁头路径：跳过摘要，直接用
		// 占位摘要消息替换被裁区间，断崖回收空间并给调用方可诊断错误。
		runtimeLogger.warnf("[compact] reactive: empty summary, degrading to head-trim session=%s cut=%d", sessionID, cut)
		degraded := make([]message.Message, 0, 1+preserve)
		degraded = append(degraded, compactSummaryMessage("[Reactive compaction placeholder: summary generation returned empty content; earlier conversation was trimmed to recover context space.]"))
		degraded = append(degraded, snapshot[cut:]...)
		hist.Replace(degraded)
		c.notifyArchive(sessionID, CompactTriggerReactive, snapshot[:cut], snapshot[cut:])
		c.emitPostCompact(sessionID, CompactTriggerReactive, 0)
		runtimeLogger.printf("[compact] reactive degraded: before=%d after=%d session=%s", len(snapshot), len(degraded), sessionID)
		return true, errPromptTooLongDegraded
	}

	out := make([]message.Message, 0, 1+preserve)
	out = append(out, compactSummaryMessage(summary))
	out = append(out, snapshot[cut:]...)
	hist.Replace(out)
	// 归档提交点：反应式压缩与阈值压缩同语义，被替换的原始区间（含工具消息）
	// 一并递给宿主。
	c.notifyArchive(sessionID, CompactTriggerReactive, snapshot[:cut], snapshot[cut:])
	// 票 12 P2：PostCompact 事件（reactive 触发）。
	c.emitPostCompact(sessionID, CompactTriggerReactive, len(summary))
	// 票 19 / GB-401：reactive 压缩与 manual/threshold 路径同构的 before/after
	// 观测日志——prompt too long 兜底压缩是爆窗自愈行为，缺日志时宿主无法事后
	// 定位上下文断崖回收（threshold 路径见 compact.go executed、manual 见
	// slash_commands.go）。
	runtimeLogger.printf("[compact] reactive: before=%d after=%d summaryChars=%d session=%s", len(snapshot), len(out), len(summary), sessionID)
	return true, nil
}
