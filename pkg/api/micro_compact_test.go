package api

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	toolbuiltin "github.com/lzq70112/agentsdk-go/pkg/tool/builtin"
)

func TestCompactor_MicroCompactsOldMessagesBeforeLLMCompaction(t *testing.T) {
	t.Parallel()

	hist := message.NewHistory()
	for i := 0; i < defaultMicroTriggerBuffer+3; i++ {
		hist.Append(message.Message{Role: "user", Content: fmt.Sprintf("user-%d", i)})
	}
	hist.Append(message.Message{
		Role:             "assistant",
		Content:          "analysis",
		ReasoningContent: "private chain of thought",
		ContentBlocks: []message.ContentBlock{
			{Type: message.ContentBlockText, Text: "text"},
			{Type: message.ContentBlockImage, URL: "https://example.com/image.png"},
			{Type: message.ContentBlockDocument, URL: "https://example.com/doc.pdf"},
		},
	})
	hist.Append(message.Message{
		Role: "tool",
		ToolCalls: []message.ToolCall{{
			ID:     "t-old",
			Name:   "read",
			Result: "very old tool output that should be compacted",
		}},
	})
	// 尾部另起新回合：analysis/t-old 落在回合边界之外才会被修剪，
	// 新回合内的 recent/t-new 必须原样保留。
	hist.Append(message.Message{Role: "user", Content: "next request"})
	hist.Append(message.Message{Role: "assistant", Content: "recent", ReasoningContent: "keep me"})
	hist.Append(message.Message{
		Role: "tool",
		ToolCalls: []message.ToolCall{{
			ID:     "t-new",
			Name:   "read",
			Result: "recent tool output should stay intact",
		}},
	})

	comp := newCompactor(CompactConfig{
		Enabled:            true,
		Threshold:          0.99,
		PreserveCount:      2,
		MicroPreserveCount: 2,
	}, defaultClaudeContextLimit)

	did, err := comp.maybeCompact(context.Background(), hist, nil, "", nil, "")
	if err != nil {
		t.Fatalf("maybeCompact returned error: %v", err)
	}
	if !did {
		t.Fatal("expected micro-compaction to run")
	}

	msgs := hist.All()
	oldOutput := "very old tool output that should be compacted"
	oldAssistant := msgs[len(msgs)-5]
	if oldAssistant.ReasoningContent != "" {
		t.Fatalf("expected old reasoning stripped, got %q", oldAssistant.ReasoningContent)
	}
	if len(oldAssistant.ContentBlocks) != 1 || oldAssistant.ContentBlocks[0].Type != message.ContentBlockText {
		t.Fatalf("expected only text blocks preserved, got %+v", oldAssistant.ContentBlocks)
	}

	oldTool := msgs[len(msgs)-4]
	if got, want := oldTool.ToolCalls[0].Result, fmt.Sprintf("[output truncated, %d chars]", len([]rune(oldOutput))); got != want {
		t.Fatalf("old tool result = %q, want %q", got, want)
	}

	recentAssistant := msgs[len(msgs)-2]
	if got := recentAssistant.ReasoningContent; got != "keep me" {
		t.Fatalf("recent reasoning = %q, want keep me", got)
	}
	recentTool := msgs[len(msgs)-1]
	if got := recentTool.ToolCalls[0].Result; got != "recent tool output should stay intact" {
		t.Fatalf("recent tool result changed: %q", got)
	}
}

func TestCompactor_MicroCompactionIsIdempotent(t *testing.T) {
	t.Parallel()

	hist := message.NewHistory()
	for i := 0; i < defaultMicroTriggerBuffer+3; i++ {
		hist.Append(message.Message{Role: "user", Content: fmt.Sprintf("user-%d", i)})
	}
	hist.Append(message.Message{
		Role:             "assistant",
		Content:          "analysis",
		ReasoningContent: "private chain of thought",
	})
	hist.Append(message.Message{
		Role: "tool",
		ToolCalls: []message.ToolCall{{
			ID:     "t-old",
			Name:   "read",
			Result: "very old tool output that should be compacted",
		}},
	})
	hist.Append(message.Message{Role: "user", Content: "next request"})
	hist.Append(message.Message{Role: "assistant", Content: "recent"})
	hist.Append(message.Message{Role: "tool", ToolCalls: []message.ToolCall{{ID: "t-new", Name: "read", Result: "recent tool output should stay intact"}}})

	comp := newCompactor(CompactConfig{
		Enabled:            true,
		Threshold:          0.99,
		PreserveCount:      2,
		MicroPreserveCount: 2,
	}, defaultClaudeContextLimit)

	if did, err := comp.maybeCompact(context.Background(), hist, nil, "", nil, ""); err != nil || !did {
		t.Fatalf("first maybeCompact did=%v err=%v", did, err)
	}
	first := hist.All()
	if did, err := comp.maybeCompact(context.Background(), hist, nil, "", nil, ""); err != nil {
		t.Fatalf("second maybeCompact err=%v", err)
	} else if did {
		t.Fatal("expected second micro-compaction to be a no-op")
	}
	second := hist.All()
	if fmt.Sprintf("%+v", first) != fmt.Sprintf("%+v", second) {
		t.Fatalf("micro-compaction changed history on second pass\nfirst=%+v\nsecond=%+v", first, second)
	}
}

// TestCompactor_MicroCompactNeverCutsIntoCurrentTurn 固化回合边界：切点
// 不得越过最后一条真实 user 消息。当前回合的工具结果一旦被压成占位符，
// 模型会在同一回合内反复重读同一文件而空转；即使回合内消息数远超
// MicroPreserveCount 窗口，回合内材料也只能等回合结束后再压。
func TestCompactor_MicroCompactNeverCutsIntoCurrentTurn(t *testing.T) {
	t.Parallel()

	hist := message.NewHistory()
	for i := 0; i < defaultMicroTriggerBuffer+4; i++ {
		hist.Append(message.Message{Role: "user", Content: fmt.Sprintf("user-%d", i)})
	}
	hist.Append(message.Message{
		Role:             "assistant",
		Content:          "old turn analysis",
		ReasoningContent: "old reasoning",
	})
	hist.Append(message.Message{
		Role: "tool",
		ToolCalls: []message.ToolCall{{
			ID:     "t-old",
			Name:   "read",
			Result: "old turn output",
		}},
	})
	hist.Append(message.Message{Role: "user", Content: "current request"})
	for i := 0; i < 4; i++ {
		hist.Append(message.Message{
			Role:             "assistant",
			Content:          fmt.Sprintf("in-turn step %d", i),
			ReasoningContent: fmt.Sprintf("in-turn reasoning %d", i),
		})
		hist.Append(message.Message{
			Role: "tool",
			ToolCalls: []message.ToolCall{{
				ID:     fmt.Sprintf("t-turn-%d", i),
				Name:   "read",
				Result: fmt.Sprintf("in-turn output %d: %s", i, strings.Repeat("x", 500)),
			}},
		})
	}

	comp := newCompactor(CompactConfig{
		Enabled:            true,
		Threshold:          0.99,
		PreserveCount:      2,
		MicroPreserveCount: 2,
	}, defaultClaudeContextLimit)

	did, err := comp.maybeCompact(context.Background(), hist, nil, "", nil, "")
	if err != nil {
		t.Fatalf("maybeCompact returned error: %v", err)
	}
	if !did {
		t.Fatal("expected old-turn micro-compaction to run")
	}

	msgs := hist.All()
	if got := msgs[8].ReasoningContent; got != "" {
		t.Fatalf("old-turn reasoning should be stripped, got %q", got)
	}
	if !isMicroCompactedToolResult(msgs[9].ToolCalls[0].Result) {
		t.Fatalf("old-turn tool result should be truncated: %q", msgs[9].ToolCalls[0].Result)
	}
	// 回合边界之后的所有消息原样保留。
	turnStart := 10
	for i := turnStart + 1; i < len(msgs); i += 2 {
		step := (i - turnStart - 1) / 2
		if got := msgs[i].ReasoningContent; got != fmt.Sprintf("in-turn reasoning %d", step) {
			t.Fatalf("in-turn reasoning %d pruned: %q", step, got)
		}
		want := fmt.Sprintf("in-turn output %d: %s", step, strings.Repeat("x", 500))
		if got := msgs[i+1].ToolCalls[0].Result; got != want {
			t.Fatalf("in-turn tool result %d pruned: %q", step, got)
		}
	}
}

// TestCompactor_MicroCompactSkipsSingleTurnHistory 固化另一端：整个历史
// 还在同一个回合内（首条真实 user 消息就是历史开头）时，微压缩没有可
// 修剪的区间，必须整体不动作。
func TestCompactor_MicroCompactSkipsSingleTurnHistory(t *testing.T) {
	t.Parallel()

	hist := message.NewHistory()
	hist.Append(message.Message{Role: "user", Content: "single turn request"})
	for i := 0; i < 5; i++ {
		hist.Append(message.Message{
			Role:             "assistant",
			Content:          fmt.Sprintf("step %d", i),
			ReasoningContent: fmt.Sprintf("reasoning %d", i),
		})
		hist.Append(message.Message{
			Role: "tool",
			ToolCalls: []message.ToolCall{{
				ID:     fmt.Sprintf("t-%d", i),
				Name:   "read",
				Result: fmt.Sprintf("output %d: %s", i, strings.Repeat("y", 500)),
			}},
		})
	}

	comp := newCompactor(CompactConfig{
		Enabled:            true,
		Threshold:          0.99,
		PreserveCount:      2,
		MicroPreserveCount: 2,
	}, defaultClaudeContextLimit)

	if comp.maybeMicroCompact(hist) {
		t.Fatal("expected no micro-compaction while history is a single turn")
	}
	msgs := hist.All()
	last := msgs[len(msgs)-1]
	want := fmt.Sprintf("output 4: %s", strings.Repeat("y", 500))
	if last.ToolCalls[0].Result != want {
		t.Fatalf("in-turn tool result was pruned: %q", last.ToolCalls[0].Result)
	}
}

// TestCompactor_MicroCompactSkipsHistoryWithoutRealUser 固化无锚保险丝：
// 历史里不存在真实 user 消息（全量压缩把用户输入折进摘要后的典型形态）时，
// 回合边界无从定位，微压缩必须整体不动作——宁可放弃修剪也不把当前工作
// 材料压成占位符（2026-12-02 生产事故：无锚状态下 342 次工具调用中 338 次
// 结果被压，模型循环重读文件空转至烧光迭代上限）。
func TestCompactor_MicroCompactSkipsHistoryWithoutRealUser(t *testing.T) {
	t.Parallel()

	hist := message.NewHistory()
	hist.Append(compactSummaryMessage("earlier summary"))
	hist.Append(syntheticFact("memory surfaced for this turn"))
	for i := 0; i < 6; i++ {
		hist.Append(message.Message{
			Role:             "assistant",
			Content:          fmt.Sprintf("working step %d", i),
			ReasoningContent: fmt.Sprintf("reasoning %d", i),
		})
		hist.Append(message.Message{
			Role: "tool",
			ToolCalls: []message.ToolCall{{
				ID:     fmt.Sprintf("t-%d", i),
				Name:   "read",
				Result: fmt.Sprintf("working output %d: %s", i, strings.Repeat("z", 500)),
			}},
		})
	}

	comp := newCompactor(CompactConfig{
		Enabled:            true,
		Threshold:          0.99,
		PreserveCount:      2,
		MicroPreserveCount: 2,
	}, defaultClaudeContextLimit)

	if comp.maybeMicroCompact(hist) {
		t.Fatal("expected micro-compaction to skip history without a real user anchor")
	}
	msgs := hist.All()
	for i, m := range msgs {
		if m.Role != "tool" {
			continue
		}
		want := fmt.Sprintf("working output %d: %s", (i-3)/2, strings.Repeat("z", 500))
		if got := m.ToolCalls[0].Result; got != want {
			t.Fatalf("tool result %d pruned without anchor: %q", i, got[:40])
		}
	}
}

// TestCompactor_MicroCompactSkipsOffloadedToolResult 固化意图：bash 溢写占位
// 符携带落盘路径与头尾预览，微压缩再截断会把路径截掉、模型永远拿不回全文
// （2026-12-02 事故的教训：无恢复路径的占位符诱发重跑循环）。普通大结果照常
// 截断，退出码注释拼在占位符尾部时前缀判定依旧成立。
func TestCompactor_MicroCompactSkipsOffloadedToolResult(t *testing.T) {
	t.Parallel()

	offloaded := toolbuiltin.BashOutputReferencePrefix + "/tmp/session/out.txt (123456 bytes). First/last lines preview:\n--- head ---\nLINE_HEAD\n--- tail ---\nLINE_TAIL\nRead the file with the read tool (use offset/limit for large files) if you need more.]\nExit code: 1"
	hist := message.NewHistory()
	hist.Append(message.Message{Role: "user", Content: "turn start"})
	hist.Append(message.Message{
		Role:             "assistant",
		Content:          "working",
		ReasoningContent: "old reasoning",
	})
	hist.Append(message.Message{
		Role: "tool",
		ToolCalls: []message.ToolCall{{
			ID:     "t-offload",
			Name:   "bash",
			Result: offloaded,
		}},
	})
	hist.Append(message.Message{
		Role: "tool",
		ToolCalls: []message.ToolCall{{
			ID:     "t-plain",
			Name:   "bash",
			Result: strings.Repeat("big", 1000),
		}},
	})
	// 新回合锚：溢写占位符与普通大结果都落在旧回合，才会进微压缩区间。
	hist.Append(message.Message{Role: "user", Content: "next request"})
	hist.Append(message.Message{Role: "assistant", Content: "recent"})
	hist.Append(message.Message{
		Role: "tool",
		ToolCalls: []message.ToolCall{{
			ID:     "t-new",
			Name:   "bash",
			Result: "recent tool output should stay intact",
		}},
	})

	comp := newCompactor(CompactConfig{
		Enabled:            true,
		Threshold:          0.99,
		PreserveCount:      2,
		MicroPreserveCount: 2,
	}, defaultClaudeContextLimit)

	if !comp.maybeMicroCompact(hist) {
		t.Fatal("expected micro-compaction to run")
	}
	msgs := hist.All()
	if got := msgs[2].ToolCalls[0].Result; got != offloaded {
		t.Fatalf("offloaded placeholder must survive intact, got %q", got)
	}
	if got := msgs[3].ToolCalls[0].Result; !isMicroCompactedToolResult(got) {
		t.Fatalf("plain big result should be truncated: %q", got)
	}
	if got := msgs[6].ToolCalls[0].Result; got != "recent tool output should stay intact" {
		t.Fatalf("current-turn result must stay intact: %q", got)
	}
}
