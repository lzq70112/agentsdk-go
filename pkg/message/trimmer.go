package message

import "strings"

// TokenCounter returns an estimated token cost for a message.
type TokenCounter interface {
	Count(msg Message) int
}

// NaiveCounter approximates tokens using byte length. It intentionally
// errs on the side of overestimation to avoid exceeding upstream context
// limits. 注意与 pkg/tool/builtin read 工具的 estimateTokens（CJK rune ≈
// 1 token）口径不同属有意选择：这里做整条消息的保守高估，勿合并两处口径。
type NaiveCounter struct{}

// EstimateStringTokens 估算纯文本（system prompt、工具定义等非 Message 载体）
// 的 token 成本，口径与 NaiveCounter 同源（字节长 / 4）。压缩水位体系的所有
// 字符串估算必须走本函数单一实现——pkg/api 曾有独立 len/3 估算，与 NaiveCounter
// len/4 双源驱动同一压缩水位，产生系统性偏移（票 08 #27，勿再分裂口径）。
func EstimateStringTokens(s string) int {
	return len(s) / 4
}

// Count implements TokenCounter.
func (NaiveCounter) Count(msg Message) int {
	tokens := len(msg.Content)/4 + len(msg.Role)/10
	// Include assistant reasoning/thinking content so compact decisions can
	// account for providers that keep thinking blocks in context.
	tokens += len(msg.ReasoningContent) / 4
	for _, block := range msg.ContentBlocks {
		switch block.Type {
		case ContentBlockText:
			tokens += len(block.Text) / 4
		case ContentBlockImage:
			// Anthropic images cost ~1000-1600 tokens depending on resolution; use upper bound
			tokens += 1600
		case ContentBlockDocument:
			// Base64 inflates ~33%; divide by 6 ≈ original_bytes/4.5 tokens, plus structure overhead
			tokens += len(block.Data)/6 + 500
		default:
			tokens += 1
		}
	}
	for _, call := range msg.ToolCalls {
		tokens += len(call.Name)
		// Tool results are often long and dominate context growth in tool-heavy
		// sessions; include them in the estimate.
		tokens += len(call.Result) / 4
		for k, v := range call.Arguments {
			tokens += len(k)
			switch val := v.(type) {
			case string:
				tokens += len(val) / 4
			default:
				_ = val
				tokens += 1
			}
		}
	}
	if tokens == 0 {
		tokens = 1
	}
	return tokens
}

// Trimmer removes the oldest messages when the estimated token budget exceeds
// MaxTokens. The newest messages are preserved.
type Trimmer struct {
	MaxTokens int
	Counter   TokenCounter
}

// NewTrimmer constructs a Trimmer with the provided token limit. When counter
// is nil a NaiveCounter is used.
func NewTrimmer(limit int, counter TokenCounter) *Trimmer {
	if counter == nil {
		counter = NaiveCounter{}
	}
	return &Trimmer{MaxTokens: limit, Counter: counter}
}

// Trim returns a trimmed copy of messages that fits within the token limit. If
// the limit is zero or negative an empty slice is returned.
//
// The newest user message (the current query) is always preserved, along with
// the newest messages that follow it. Older messages are kept only while they
// fit within the remaining budget. This prevents token-constrained compaction
// from dropping the user's current question.
func (t *Trimmer) Trim(history []Message) []Message {
	if t == nil || t.MaxTokens <= 0 {
		return []Message{}
	}

	counter := t.Counter
	if counter == nil {
		counter = NaiveCounter{}
	}

	// Find the newest user message. If there is none, fall back to keeping the
	// newest messages from the end of the history.
	newestUserIdx := -1
	for i := len(history) - 1; i >= 0; i-- {
		if strings.EqualFold(strings.TrimSpace(history[i].Role), "user") {
			newestUserIdx = i
			break
		}
	}
	if newestUserIdx < 0 {
		return t.trimFromEnd(history, counter)
	}

	tokens := 0
	kept := make([]Message, 0, len(history)-newestUserIdx)

	// Preserve the newest user query and every message after it, stopping when
	// a non-user message no longer fits. The user query itself is always kept
	// so that the model never receives a conversation with no current question.
	for i := newestUserIdx; i < len(history); i++ {
		cost := counter.Count(history[i])
		if tokens+cost > t.MaxTokens && i > newestUserIdx {
			break
		}
		kept = append(kept, CloneMessage(history[i]))
		tokens += cost
	}

	// Fill remaining budget with older messages in chronological order.
	for i := newestUserIdx - 1; i >= 0; i-- {
		cost := counter.Count(history[i])
		if tokens+cost > t.MaxTokens {
			break
		}
		kept = append([]Message{CloneMessage(history[i])}, kept...)
		tokens += cost
	}
	return kept
}

func (t *Trimmer) trimFromEnd(history []Message, counter TokenCounter) []Message {
	tokens := 0
	kept := make([]Message, 0, len(history))
	for i := len(history) - 1; i >= 0; i-- {
		candidate := history[i]
		cost := counter.Count(candidate)
		if tokens+cost > t.MaxTokens {
			break
		}
		kept = append(kept, CloneMessage(candidate))
		tokens += cost
	}

	// Reverse to restore chronological order.
	for i, j := 0, len(kept)-1; i < j; i, j = i+1, j-1 {
		kept[i], kept[j] = kept[j], kept[i]
	}
	return kept
}
