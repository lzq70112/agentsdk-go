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

	didMicroCompact := c.maybeMicroCompact(hist)

	snapshot := hist.All()
	preserve := c.cfg.PreserveCount / 2
	if preserve < 1 {
		preserve = 1
	}
	if preserve >= len(snapshot) {
		return didMicroCompact, nil
	}

	cut := len(snapshot) - preserve
	for _, span := range toolTransactionSpans(snapshot) {
		if span.start < cut && cut < span.end {
			cut = span.start
			break
		}
	}
	if cut <= 0 {
		return didMicroCompact, nil
	}

	// 与阈值压缩路径同语义：待压缩区间全量送摘要（含真实 user 与 synthetic
	// 注入，stripToolIO 保留其原文供九段转述），不按类型豁免回填。
	// prompt too long 兜底压缩更要断崖回收——它触发时上下文已经爆窗。
	summary, err := compressMessages(ctx, mdl, stripToolIO(snapshot[:cut]))
	if err != nil {
		return false, err
	}
	summary = strings.TrimSpace(summary)
	if summary == "" {
		return didMicroCompact, nil
	}

	out := make([]message.Message, 0, 1+preserve)
	out = append(out, compactSummaryMessage(summary))
	out = append(out, snapshot[cut:]...)
	hist.Replace(out)
	// 归档提交点：反应式压缩与阈值压缩同语义，被替换的原始区间（含工具消息）
	// 一并递给宿主。
	c.notifyArchive(sessionID, CompactTriggerReactive, snapshot[:cut], snapshot[cut:])
	return true, nil
}
