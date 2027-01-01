package api

import (
	"context"
	"strings"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/model"
)

func isPromptTooLongError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "prompt_too_long") || strings.Contains(msg, "http 413") || strings.Contains(msg, " 413")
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
		return false, nil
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
