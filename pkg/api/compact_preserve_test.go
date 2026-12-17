package api

import (
	"context"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/message"
)

// syntheticFact 构造带压缩标记的环境事实消息（与注入路由写入 history
// 的形态一致：user 角色 + synthetic metadata）。
func syntheticFact(content string) message.Message {
	return message.Message{
		Role:     "user",
		Content:  content,
		Metadata: map[string]any{metadataSynthetic: true, metadataSyntheticKey: "subagent_result"},
	}
}

// summaryInputText 把摘要模型收到的消息拼成一串文本，供可见性断言。
func summaryInputText(stub *compactStubModel) string {
	var b strings.Builder
	for _, m := range stub.last.Messages {
		b.WriteString(m.Role)
		b.WriteString(":")
		b.WriteString(m.Content)
		b.WriteString("\n")
	}
	return b.String()
}

// TestCompactSummarizesSyntheticMessages 意图：合成注入（子 agent 结果等）
// 不再原样回填——按类型永久豁免使长寿会话的注入消息只进不出（charger
// 2026-12-07 生产事故：96% 体积受豁免，压缩空转震荡、回合 300+ 轮不收敛）。
// 防失忆的意图改由摘要承载：注入内容必须出现在摘要输入里（九段摘要有机会
// 转述它），同时压缩后历史只剩"摘要 + 最近窗口"，水位断崖下降。
func TestCompactSummarizesSyntheticMessages(t *testing.T) {
	t.Parallel()

	hist := message.NewHistory()
	hist.Append(message.Message{Role: "user", Content: "u0"})
	hist.Append(message.Message{Role: "assistant", ToolCalls: []message.ToolCall{{ID: "t1", Name: "bash", Arguments: map[string]any{"cmd": "one"}}}})
	hist.Append(message.Message{Role: "tool", ToolCalls: []message.ToolCall{{ID: "t1", Name: "bash", Result: "TOOL_OUTPUT_ONE"}}})
	hist.Append(syntheticFact("ENV_FACT_环境事实-πλü-必须进摘要"))
	hist.Append(message.Message{Role: "user", Content: "u1"})
	hist.Append(message.Message{Role: "assistant", ToolCalls: []message.ToolCall{{ID: "t2", Name: "bash", Arguments: map[string]any{"cmd": "two"}}}})
	hist.Append(message.Message{Role: "tool", ToolCalls: []message.ToolCall{{ID: "t2", Name: "bash", Result: "TOOL_OUTPUT_TWO"}}})
	hist.Append(message.Message{Role: "user", Content: "tail-1"})
	hist.Append(message.Message{Role: "user", Content: "tail-2"})

	comp := newCompactor(CompactConfig{Enabled: true, PreserveCount: 2, Threshold: 0.1}, 1)
	stub := &compactStubModel{resp: "summary"}
	ok, err := comp.maybeCompact(context.Background(), hist, stub, "", nil, "")
	if err != nil || !ok {
		t.Fatalf("maybeCompact ok=%v err=%v", ok, err)
	}

	msgs := hist.All()
	if len(msgs) != 3 {
		t.Fatalf("compacted history len = %d, want 3 (summary + 2 tail window): %+v", len(msgs), msgs)
	}
	if msgs[0].Role != "assistant" || !strings.Contains(msgs[0].Content, "summary") {
		t.Fatalf("expected summary first, got %+v", msgs[0])
	}
	if msgs[1].Content != "tail-1" || msgs[2].Content != "tail-2" {
		t.Fatalf("tail window corrupted: %+v %+v", msgs[1], msgs[2])
	}
	// 摘要输入必须看到合成事实与真实 user 原文（stripToolIO 不剥它们）——
	// 这是"压缩后不失忆"的新载体。
	input := summaryInputText(stub)
	if !strings.Contains(input, "ENV_FACT_环境事实-πλü-必须进摘要") {
		t.Fatal("synthetic fact must feed the summary input")
	}
	if !strings.Contains(input, "u0") || !strings.Contains(input, "u1") {
		t.Fatal("real user messages must feed the summary input")
	}
}

// TestCompactSummarizesRealUserMessages 意图：真实 user 消息不再原文回填，
// 而是随摘要输入供九段第 6 段逐条转述（安全约束逐字保留在摘要里）。锚点
// 防护由两条既有机制承载：PreserveCount 最近窗口保留最新锚点；锚全被折进
// 摘要后微压缩自锁不触发（micro_compact.go 无锚防护，2026-12-02 事故防线）。
func TestCompactSummarizesRealUserMessages(t *testing.T) {
	t.Parallel()

	longUser := strings.Repeat("长", 5000)
	hist := message.NewHistory()
	hist.Append(message.Message{Role: "user", Content: "u0"})
	hist.Append(message.Message{Role: "assistant", ToolCalls: []message.ToolCall{{ID: "t1", Name: "bash", Arguments: map[string]any{"cmd": "one"}}}})
	hist.Append(message.Message{Role: "tool", ToolCalls: []message.ToolCall{{ID: "t1", Name: "bash", Result: "TOOL_OUTPUT_ONE"}}})
	hist.Append(message.Message{Role: "user", Content: longUser})
	hist.Append(message.Message{Role: "assistant", ToolCalls: []message.ToolCall{{ID: "t2", Name: "bash", Arguments: map[string]any{"cmd": "two"}}}})
	hist.Append(message.Message{Role: "tool", ToolCalls: []message.ToolCall{{ID: "t2", Name: "bash", Result: "TOOL_OUTPUT_TWO"}}})
	hist.Append(message.Message{Role: "user", Content: "tail-1"})
	hist.Append(message.Message{Role: "user", Content: "tail-2"})

	comp := newCompactor(CompactConfig{Enabled: true, PreserveCount: 2, Threshold: 0.1}, 1)
	stub := &compactStubModel{resp: "summary"}
	ok, err := comp.maybeCompact(context.Background(), hist, stub, "", nil, "")
	if err != nil || !ok {
		t.Fatalf("maybeCompact ok=%v err=%v", ok, err)
	}

	msgs := hist.All()
	if len(msgs) != 3 {
		t.Fatalf("compacted history len = %d, want 3 (summary + 2 tail window): %+v", len(msgs), msgs)
	}
	for _, m := range msgs {
		if m.Role == "user" && m.Content == "u0" {
			t.Fatal("old user message must not be kept verbatim outside the summary")
		}
		for _, tc := range m.ToolCalls {
			if strings.Contains(tc.Result, "TOOL_OUTPUT") {
				t.Fatalf("tool output should have been summarized away: %q", tc.Result)
			}
		}
	}
	// 摘要输入必须包含 user 原文（含超长粘贴全文，转述素材不截断）。
	input := summaryInputText(stub)
	if !strings.Contains(input, "u0") || !strings.Contains(input, strings.Repeat("长", 5000)) {
		t.Fatal("real user messages (full text) must feed the summary input")
	}
}

// TestCompactCliffOnInjectHeavyHistory 意图：注入消息为主的会话压缩后必须
// 真正瘦身——固化 charger 事故的修复口径。压缩前 12 条里 9 条 synthetic
// （生产中占 96% 体积的形态），压缩后只剩摘要 + 保留窗口，且模型被调用
// （synthetic 正是摘要化的主体，不再有"无可压缩内容跳过"的旁路）。
func TestCompactCliffOnInjectHeavyHistory(t *testing.T) {
	t.Parallel()

	hist := message.NewHistory()
	for i := 0; i < 9; i++ {
		hist.Append(syntheticFact("fact-" + string(rune('a'+i))))
	}
	hist.Append(message.Message{Role: "user", Content: "tail-1"})
	hist.Append(message.Message{Role: "user", Content: "tail-2"})
	hist.Append(message.Message{Role: "user", Content: "tail-3"})

	comp := newCompactor(CompactConfig{Enabled: true, PreserveCount: 3, Threshold: 0.1}, 1)
	stub := &compactStubModel{resp: "summary"}
	ok, err := comp.maybeCompact(context.Background(), hist, stub, "", nil, "")
	if err != nil || !ok {
		t.Fatalf("maybeCompact ok=%v err=%v", ok, err)
	}

	msgs := hist.All()
	if len(msgs) != 4 {
		t.Fatalf("compacted history len = %d, want 4 (summary + 3 tail window): %+v", len(msgs), msgs)
	}
	if !strings.Contains(msgs[0].Content, "summary") {
		t.Fatalf("expected summary first, got %+v", msgs[0])
	}
	if !strings.Contains(summaryInputText(stub), "fact-a") {
		t.Fatal("synthetic facts must feed the summary input")
	}
}

// TestReactiveCompactSummarizesAll 固化反应式压缩（prompt too long 兜底路径）
// 同语义：user/synthetic 一并折进摘要，不豁免回填——爆窗兜底更要断崖回收。
func TestReactiveCompactSummarizesAll(t *testing.T) {
	t.Parallel()

	hist := message.NewHistory()
	hist.Append(message.Message{Role: "user", Content: "u0"})
	hist.Append(message.Message{Role: "assistant", ToolCalls: []message.ToolCall{{ID: "t1", Name: "bash", Arguments: map[string]any{"cmd": "one"}}}})
	hist.Append(message.Message{Role: "tool", ToolCalls: []message.ToolCall{{ID: "t1", Name: "bash", Result: "TOOL_OUTPUT_ONE"}}})
	hist.Append(syntheticFact("ENV_FACT_反应式路径-πλü-进摘要"))
	hist.Append(message.Message{Role: "user", Content: "u1"})
	hist.Append(message.Message{Role: "assistant", ToolCalls: []message.ToolCall{{ID: "t2", Name: "bash", Arguments: map[string]any{"cmd": "two"}}}})
	hist.Append(message.Message{Role: "tool", ToolCalls: []message.ToolCall{{ID: "t2", Name: "bash", Result: "TOOL_OUTPUT_TWO"}}})
	hist.Append(message.Message{Role: "user", Content: "tail-1"})
	hist.Append(message.Message{Role: "user", Content: "tail-2"})

	comp := newCompactor(CompactConfig{Enabled: true, PreserveCount: 4, Threshold: 0.1}, 1)
	stub := &compactStubModel{resp: "summary"}
	ok, err := comp.reactiveCompact(context.Background(), hist, stub, "")
	if err != nil || !ok {
		t.Fatalf("reactiveCompact ok=%v err=%v", ok, err)
	}

	msgs := hist.All()
	if len(msgs) != 3 {
		t.Fatalf("compacted history len = %d, want 3 (summary + 2 tail window): %+v", len(msgs), msgs)
	}
	if msgs[0].Role != "assistant" || !strings.Contains(msgs[0].Content, "summary") {
		t.Fatalf("expected summary first, got %+v", msgs[0])
	}
	input := summaryInputText(stub)
	if !strings.Contains(input, "ENV_FACT_反应式路径-πλü-进摘要") || !strings.Contains(input, "u0") || !strings.Contains(input, "u1") {
		t.Fatal("reactive compaction must feed user and synthetic content into the summary input")
	}
}

// TestMicroCompactPreservesSyntheticMessages 固化微压缩路径豁免：合成
// 消息的 ReasoningContent、多模态块不被修剪，普通消息照常修剪。
func TestMicroCompactPreservesSyntheticMessages(t *testing.T) {
	t.Parallel()

	hist := message.NewHistory()
	hist.Append(message.Message{
		Role:             "user",
		Content:          "FACT-πλü",
		ContentBlocks:    []message.ContentBlock{{Type: message.ContentBlockImage}},
		ReasoningContent: "fact-reasoning",
		Metadata:         map[string]any{metadataSynthetic: true},
	})
	hist.Append(message.Message{
		Role:             "user",
		Content:          "plain",
		ContentBlocks:    []message.ContentBlock{{Type: message.ContentBlockImage}},
		ReasoningContent: "plain-reasoning",
	})
	hist.Append(message.Message{Role: "tool", ToolCalls: []message.ToolCall{{ID: "t1", Name: "bash", Result: "big-output"}}})
	hist.Append(message.Message{Role: "user", Content: "tail-1"})
	hist.Append(message.Message{Role: "user", Content: "tail-2"})
	hist.Append(message.Message{Role: "user", Content: "tail-3"})
	hist.Append(message.Message{Role: "user", Content: "tail-4"})

	comp := newCompactor(CompactConfig{Enabled: true, PreserveCount: 2, MicroPreserveCount: 2, Threshold: 0.1}, 1)
	if !comp.maybeMicroCompact(hist) {
		t.Fatal("expected micro compaction to run")
	}

	msgs := hist.All()
	fact := msgs[0]
	if fact.Content != "FACT-πλü" || fact.ReasoningContent != "fact-reasoning" || len(fact.ContentBlocks) != 1 {
		t.Fatalf("synthetic message was pruned by micro compaction: %+v", fact)
	}
	if msgs[1].ReasoningContent != "" || len(msgs[1].ContentBlocks) != 0 {
		t.Fatalf("plain message should be pruned: %+v", msgs[1])
	}
	if !isMicroCompactedToolResult(msgs[2].ToolCalls[0].Result) {
		t.Fatalf("plain tool result should be truncated: %q", msgs[2].ToolCalls[0].Result)
	}
}
