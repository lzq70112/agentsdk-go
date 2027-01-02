package api

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/model"
)

// 票 compact-preserve-volume-guard：压缩保留窗口体积护栏。
// 生产实证（2027-01-02）：/compact 后摘要 ~4.9K 字符 + 保留窗口恰好装进两条
// 巨型消息（45.1 万 + 44.9 万字符），压缩后 90.6 万字符上下文中 99.5% 是保留
// 窗口——保留策略按条数不按体积，压缩收益归零。本文件固化修复契约：
// ①保留窗口加总量上限，超限从最旧开始挤出到摘要+归档既有路径；
// ②单条巨消息（>64K 字符）不原样保留、整体挤出（不伪造截断消息）；
// ③归档零丢失：被挤出原文照常进归档，SummarizedCount+PreserveCount 对账；
// ④普通小消息场景行为完全不变（PreserveCount 语义保持）；
// ⑤摘要输入对巨型单条截断（历史遗留巨消息的摘要耐受性），归档原文完整。

// giantMessage 构造带唯一前缀标记的巨型消息（可断言"未原样保留"）。
func giantMessage(marker string, size int) message.Message {
	return message.Message{Role: "user", Content: marker + strings.Repeat("x", size)}
}

// historyCharSize 统计历史总正文字节数（压缩后上下文体积的近似口径）。
func historyCharSize(msgs []message.Message) int {
	total := 0
	for _, m := range msgs {
		total += len(m.Content)
		for _, b := range m.ContentBlocks {
			total += len(b.Text)
		}
	}
	return total
}

// TestCompactVolumeGuardReproductionCase 复现生产案例：保留窗口含两条巨型
// 消息（45 万字符量级）。三条压缩路径（threshold/manual/reactive）都必须：
// 压缩后总上下文 ≤ 上限量级（<4 万字符）、巨文不原样保留、原文完整进归档、
// 归档对账（SummarizedCount+PreserveCount == 快照条数）与摘要首条 marker 一致。
func TestCompactVolumeGuardReproductionCase(t *testing.T) {
	t.Parallel()

	const giant1Size = 450_000
	const giant2Size = 449_000
	giant1 := giantMessage("giant-1:", giant1Size)
	giant2 := giantMessage("giant-2:", giant2Size)

	tests := []struct {
		name string
		// buildHistory 构造使保留窗口恰好包含两条巨型消息的历史。
		buildHistory func() *message.History
		// compact 驱动一次压缩，返回是否执行。
		compact func(t *testing.T, comp *compactor, hist *message.History, stub *compactStubModel) bool
		// snapshotLen 为压缩前快照条数（归档对账基准）。
		snapshotLen int
	}{
		{
			name:        "阈值自动压缩路径",
			snapshotLen: 7,
			buildHistory: func() *message.History {
				hist := message.NewHistory()
				hist.Append(message.Message{Role: "user", Content: "u0"})
				hist.Append(message.Message{Role: "user", Content: "u1"})
				hist.Append(giant1)
				hist.Append(giant2)
				hist.Append(message.Message{Role: "user", Content: "u4"})
				hist.Append(message.Message{Role: "user", Content: "u5"})
				hist.Append(message.Message{Role: "user", Content: "u6"})
				return hist
			},
			compact: func(t *testing.T, comp *compactor, hist *message.History, stub *compactStubModel) bool {
				t.Helper()
				ok, err := comp.maybeCompact(context.Background(), hist, stub, "", nil, "sess-threshold")
				if err != nil {
					t.Fatalf("maybeCompact: %v", err)
				}
				return ok
			},
		},
		{
			name:        "手动 /compact 路径（生产案例触发路径）",
			snapshotLen: 7,
			buildHistory: func() *message.History {
				hist := message.NewHistory()
				hist.Append(message.Message{Role: "user", Content: "u0"})
				hist.Append(message.Message{Role: "user", Content: "u1"})
				hist.Append(giant1)
				hist.Append(giant2)
				hist.Append(message.Message{Role: "user", Content: "u4"})
				hist.Append(message.Message{Role: "user", Content: "u5"})
				hist.Append(message.Message{Role: "user", Content: "u6"})
				return hist
			},
			compact: func(t *testing.T, comp *compactor, hist *message.History, stub *compactStubModel) bool {
				t.Helper()
				ok, _, err := comp.manualCompactWithFocus(context.Background(), hist, stub, "sess-manual", "")
				if err != nil {
					t.Fatalf("manualCompactWithFocus: %v", err)
				}
				return ok
			},
		},
		{
			name:        "反应式压缩路径",
			snapshotLen: 7,
			buildHistory: func() *message.History {
				// reactive preserve = PreserveCount/2 = 2 → 窗口 [giant2, u6]。
				hist := message.NewHistory()
				hist.Append(message.Message{Role: "user", Content: "u0"})
				hist.Append(message.Message{Role: "user", Content: "u1"})
				hist.Append(message.Message{Role: "user", Content: "u2"})
				hist.Append(message.Message{Role: "user", Content: "u3"})
				hist.Append(giant1)
				hist.Append(giant2)
				hist.Append(message.Message{Role: "user", Content: "u6"})
				return hist
			},
			compact: func(t *testing.T, comp *compactor, hist *message.History, stub *compactStubModel) bool {
				t.Helper()
				ok, err := comp.reactiveCompact(context.Background(), hist, stub, "sess-reactive")
				if err != nil {
					t.Fatalf("reactiveCompact: %v", err)
				}
				return ok
			},
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rec := &archiveRecorder{}
			comp := newCompactor(CompactConfig{Enabled: true, PreserveCount: 5, Threshold: 0.1}, 1).
				withArchiver(rec.archiver)
			stub := &compactStubModel{resp: "summary"}
			hist := tt.buildHistory()

			if !tt.compact(t, comp, hist, stub) {
				t.Fatal("expected compaction to run")
			}

			msgs := hist.All()
			// 体积护栏：压缩后总上下文必须 ≤ 上限量级（票面验收 <4 万字符；
			// 现状未护栏时仅两条巨消息就 ~90 万字节，必然挂红）。
			if got := historyCharSize(msgs); got >= 40000 {
				t.Fatalf("compacted context volume = %d bytes, want < 40000; msgs=%d", got, len(msgs))
			}
			for _, m := range msgs {
				if strings.HasPrefix(m.Content, "giant-1:") || strings.HasPrefix(m.Content, "giant-2:") {
					t.Fatalf("giant message must not be preserved verbatim: %.80q", m.Content)
				}
			}
			// 压缩后历史首条是摘要 marker（role=assistant 携带 wrapper 前言）。
			if msgs[0].Role != "assistant" || !strings.Contains(msgs[0].Content, compactSummaryWrapper) {
				t.Fatalf("expected compact summary marker first, got role=%s content=%.80q", msgs[0].Role, msgs[0].Content)
			}
			// 归档零丢失：两条巨消息原文（完整长度）必须进归档。
			if len(rec.calls) != 1 {
				t.Fatalf("expected 1 archive call, got %d", len(rec.calls))
			}
			got := rec.calls[0]
			var archivedGiant1, archivedGiant2 bool
			for _, m := range got.Messages {
				if len(m.Content) == len("giant-1:")+giant1Size {
					archivedGiant1 = true
				}
				if len(m.Content) == len("giant-2:")+giant2Size {
					archivedGiant2 = true
				}
			}
			if !archivedGiant1 || !archivedGiant2 {
				t.Fatalf("giant messages missing from archive: giant1=%v giant2=%v msgs=%d", archivedGiant1, archivedGiant2, len(got.Messages))
			}
			// 归档对账：SummarizedCount + PreserveCount == 压缩前快照条数。
			if got.SummarizedCount+got.PreserveCount != tt.snapshotLen {
				t.Fatalf("archive accounting: summarized=%d + preserved=%d != snapshot=%d",
					got.SummarizedCount, got.PreserveCount, tt.snapshotLen)
			}
			// 摘要输入侧耐受性：被挤出的巨消息进摘要输入时必须已截断（45 万
			// 字符原样进摘要请求会爆掉摘要 LLM 调用）。
			input := summaryInputText(stub)
			if strings.Contains(input, strings.Repeat("x", giant1Size)) {
				t.Fatal("giant message must be truncated in summary input")
			}
		})
	}
}

// TestCompactVolumeGuardSingleOversizeMessageDropped 固化单条巨消息（>64K
// 字符）处理：不原样保留、不伪造截断消息，整体挤出到摘要+归档。巨消息恰好
// 位于窗口最新端时保留窗口清空，压缩后历史只剩摘要消息。
func TestCompactVolumeGuardSingleOversizeMessageDropped(t *testing.T) {
	t.Parallel()

	rec := &archiveRecorder{}
	comp := newCompactor(CompactConfig{Enabled: true, PreserveCount: 5, Threshold: 0.1}, 1).
		withArchiver(rec.archiver)
	hist := message.NewHistory()
	for i := 0; i < 5; i++ {
		hist.Append(message.Message{Role: "user", Content: "u" + string(rune('0'+i))})
	}
	// >64K 阈值的单条巨消息位于窗口最新端：体积护栏必须把它整体挤出。
	giant := giantMessage("giant-tail:", 64_001)
	hist.Append(giant)

	ok, _, err := comp.manualCompactWithFocus(context.Background(), hist, &compactStubModel{resp: "summary"}, "sess-single", "")
	if err != nil || !ok {
		t.Fatalf("manualCompactWithFocus: ok=%v err=%v", ok, err)
	}

	msgs := hist.All()
	if len(msgs) != 1 {
		t.Fatalf("expected summary-only history, got %d msgs: %+v", len(msgs), msgs)
	}
	if msgs[0].Role != "assistant" || !strings.Contains(msgs[0].Content, compactSummaryWrapper) {
		t.Fatalf("expected summary message, got %+v", msgs[0])
	}
	if len(rec.calls) != 1 {
		t.Fatalf("expected 1 archive call, got %d", len(rec.calls))
	}
	got := rec.calls[0]
	if got.SummarizedCount != 6 || got.PreserveCount != 0 {
		t.Fatalf("archive accounting: summarized=%d preserved=%d, want 6/0", got.SummarizedCount, got.PreserveCount)
	}
	// 归档零丢失：巨消息原文完整进归档。
	found := false
	for _, m := range got.Messages {
		if len(m.Content) == len(giant.Content) && strings.HasPrefix(m.Content, "giant-tail:") {
			found = true
		}
	}
	if !found {
		t.Fatal("oversize message original text must be archived")
	}
}

// TestCompactVolumeGuardSmallMessagesUnchanged 固化普通小消息场景行为不变：
// 体积护栏只在超限时生效，PreserveCount 默认 5 语义保持——压缩后仍是
// 摘要 + 最近 5 条原样保留，内容逐条不变。
func TestCompactVolumeGuardSmallMessagesUnchanged(t *testing.T) {
	t.Parallel()

	rec := &archiveRecorder{}
	comp := newCompactor(CompactConfig{Enabled: true, PreserveCount: 5, Threshold: 0.1}, 1).
		withArchiver(rec.archiver)
	hist := message.NewHistory()
	for i := 0; i < 10; i++ {
		hist.Append(message.Message{Role: "user", Content: "u" + string(rune('0'+i))})
	}

	ok, err := comp.maybeCompact(context.Background(), hist, &compactStubModel{resp: "summary"}, "", nil, "")
	if err != nil || !ok {
		t.Fatalf("maybeCompact: ok=%v err=%v", ok, err)
	}

	msgs := hist.All()
	if len(msgs) != 6 {
		t.Fatalf("compacted history len = %d, want 6 (summary + 5 preserved): %+v", len(msgs), msgs)
	}
	if msgs[0].Role != "assistant" || !strings.Contains(msgs[0].Content, "summary") {
		t.Fatalf("expected summary first, got %+v", msgs[0])
	}
	for i, want := range []string{"u5", "u6", "u7", "u8", "u9"} {
		if msgs[i+1].Content != want {
			t.Fatalf("preserved window corrupted at %d: got %q want %q", i+1, msgs[i+1].Content, want)
		}
	}
	if got := rec.calls[0]; got.SummarizedCount != 5 || got.PreserveCount != 5 {
		t.Fatalf("archive accounting: summarized=%d preserved=%d, want 5/5", got.SummarizedCount, got.PreserveCount)
	}
}

// TestCompactVolumeGuardOversizeToolSpan 固化体积护栏与工具事务完整性的交互：
// 窗口内巨型 tool result 所在 span 必须整体挤出，绝不留下孤儿 tool 消息。
func TestCompactVolumeGuardOversizeToolSpan(t *testing.T) {
	t.Parallel()

	rec := &archiveRecorder{}
	comp := newCompactor(CompactConfig{Enabled: true, PreserveCount: 5, Threshold: 0.1}, 1).
		withArchiver(rec.archiver)
	hist := message.NewHistory()
	hist.Append(message.Message{Role: "user", Content: "u0"})
	hist.Append(message.Message{Role: "user", Content: "u1"})
	hist.Append(message.Message{Role: "assistant", ToolCalls: []message.ToolCall{{ID: "t1", Name: "bash", Arguments: map[string]any{"cmd": "big"}}}})
	hist.Append(message.Message{Role: "tool", ToolCalls: []message.ToolCall{{ID: "t1", Name: "bash", Result: "TOOL:" + strings.Repeat("y", 100_000)}}})
	hist.Append(message.Message{Role: "user", Content: "u4"})
	hist.Append(message.Message{Role: "user", Content: "u5"})
	hist.Append(message.Message{Role: "user", Content: "u6"})

	ok, _, err := comp.manualCompactWithFocus(context.Background(), hist, &compactStubModel{resp: "summary"}, "sess-span", "")
	if err != nil || !ok {
		t.Fatalf("manualCompactWithFocus: ok=%v err=%v", ok, err)
	}

	msgs := hist.All()
	if got := historyCharSize(msgs); got >= 40000 {
		t.Fatalf("compacted context volume = %d bytes, want < 40000", got)
	}
	// span 整体挤出：历史里不得残留 tool 消息或孤儿 assistant toolcall。
	for _, m := range msgs {
		if m.Role == "tool" {
			t.Fatalf("orphan tool message preserved: %.80q", m.Content)
		}
		if len(m.ToolCalls) > 0 {
			t.Fatalf("orphan toolcall preserved: %.80q", m.Content)
		}
	}
	// 巨型 tool result 原文进归档。
	found := false
	for _, m := range rec.calls[0].Messages {
		if m.Role == "tool" && strings.HasPrefix(m.ToolCalls[0].Result, "TOOL:") && len(m.ToolCalls[0].Result) > 100_000 {
			found = true
		}
	}
	if !found {
		t.Fatal("oversize tool result must be archived")
	}
}

// TestSummaryInputTruncatesOversizeMessage 固化摘要输入侧耐受性：单条超过
// compactSummaryInputMaxChars 的消息正文截为头部 + 省略标记，截断产物必须
// 是合法 UTF-8（中文多字节边界），完整原文不进摘要请求（由归档承载）。
func TestSummaryInputTruncatesOversizeMessage(t *testing.T) {
	t.Parallel()

	mdl := &compactSeqModel{resps: []*model.Response{{Message: model.Message{Content: "<summary>ok</summary>"}}}}
	// 中文巨消息：900,000 字节，截断点落在多字节序列上必须回退到 rune 边界。
	cjk := message.Message{Role: "user", Content: "CJK:" + strings.Repeat("长", 300_000)}
	// ASCII 巨消息：100,000 字节。
	ascii := message.Message{Role: "user", Content: "ASCII:" + strings.Repeat("a", 100_000)}

	if _, err := compressMessages(context.Background(), mdl, []message.Message{cjk, ascii}); err != nil {
		t.Fatalf("compressMessages: %v", err)
	}

	// 摘要请求的消息序列 = [cjk, ascii, user 指令]，逐条检查截断形态。
	reqMsgs := mdl.last.Messages
	if len(reqMsgs) != 3 {
		t.Fatalf("expected 3 request messages, got %d", len(reqMsgs))
	}
	for i, tc := range []struct {
		prefix string
		body   string
	}{
		{prefix: "CJK:", body: strings.Repeat("长", 300_000)},
		{prefix: "ASCII:", body: strings.Repeat("a", 100_000)},
	} {
		got := reqMsgs[i].Content
		if !utf8.ValidString(got) {
			t.Fatalf("truncated content %d is not valid UTF-8", i)
		}
		if !strings.HasPrefix(got, tc.prefix) {
			t.Fatalf("truncated content %d lost prefix: %.40q", i, got)
		}
		if !strings.Contains(got, "truncated") {
			t.Fatalf("truncated content %d missing omission marker: %.80q", i, got)
		}
		if len(got) >= len(tc.prefix)+len(tc.body) {
			t.Fatalf("oversize content %d was not truncated: len=%d", i, len(got))
		}
		// 头部片段保留（九段摘要有转述素材）。
		if !strings.Contains(got, tc.body[:64]) {
			t.Fatalf("truncated content %d lost head bytes: %.80q", i, got)
		}
		// 完整原文不得进摘要请求。
		if strings.Contains(got, tc.body) {
			t.Fatalf("content %d fed verbatim to summary request", i)
		}
	}
}
