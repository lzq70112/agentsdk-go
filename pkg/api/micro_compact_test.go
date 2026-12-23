package api

import (
	"strings"
	"testing"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	toolbuiltin "github.com/lzq70112/agentsdk-go/pkg/tool/builtin"
)

// newIdlePruneCompactor 构造启用空闲修剪的 compactor 并装配独立账本。
func newIdlePruneCompactor() (*compactor, *sessionPruneStates) {
	prunes := newSessionPruneStates()
	comp := newCompactor(CompactConfig{Enabled: true, Threshold: 0.99, PreserveCount: 2}, defaultClaudeContextLimit).withPrunes(prunes)
	return comp, prunes
}

// markIdle 把会话的最近活动时刻拨到 ago 之前，模拟空闲已满（测试白盒：空闲
// 起算点是回合结束时刻，真实路径由 runLoop 结束时 touch 维护）。
func markIdle(comp *compactor, sessionID string, ago time.Duration) {
	comp.idles.last[sessionID] = time.Now().Add(-ago)
}

func bigReasoning() string { return strings.Repeat("r", 24000) }
func bigResult() string    { return strings.Repeat("x", 24000) }

// TestCompactor_IdlePruneRecordsWithoutRewriting 固化票面验收第 1 条（单元半
// 边）：空闲修剪是「记账」不是「改写」——过门槛的旧回合材料以 UID → 动作写入
// 修剪状态账本，History 本体零改写；组装层（context_assembler_test.go）按账本
// 过滤生成模型可见上下文。
func TestCompactor_IdlePruneRecordsWithoutRewriting(t *testing.T) {
	t.Parallel()

	comp, prunes := newIdlePruneCompactor()
	hist := message.NewHistory()
	hist.Append(message.Message{Role: "user", Content: "old turn"})
	hist.Append(message.Message{
		Role:             "assistant",
		Content:          "old analysis",
		ReasoningContent: bigReasoning(),
		ContentBlocks: []message.ContentBlock{
			{Type: message.ContentBlockText, Text: "see this"},
			{Type: message.ContentBlockImage, Data: "img-bytes"},
		},
	})
	hist.Append(message.Message{Role: "user", Content: "turn start"}) // 旧回合到此为止

	markIdle(comp, "sess", defaultIdlePruneGap)
	did, err := comp.maybeIdlePrune("sess", hist)
	if err != nil {
		t.Fatalf("maybeIdlePrune: %v", err)
	}
	if !did {
		t.Fatal("expected idle prune to record decisions")
	}

	snapshot := hist.All()
	// transcript 完整性：本体零改写（图片块在、reasoning 在）。
	if snapshot[1].ReasoningContent != bigReasoning() {
		t.Fatalf("history reasoning must stay intact, got %d chars", len(snapshot[1].ReasoningContent))
	}
	if len(snapshot[1].ContentBlocks) != 2 {
		t.Fatalf("history image blocks must stay intact: %+v", snapshot[1].ContentBlocks)
	}
	// 账本：assistant 记 reasoning + image 两个动作。
	got := prunes.forSession("sess").Actions(snapshot[1].UID)
	if len(got) != 2 || got[0] != PruneActionImageBlocks || got[1] != PruneActionReasoning {
		t.Fatalf("expected [image_blocks_stripped reasoning_cleared], got %v", got)
	}
	// 回合锚（真实 user）与旧回合起点 user 无可修剪材料，不入账。
	if n := prunes.forSession("sess").Len(); n != 1 {
		t.Fatalf("expected exactly 1 recorded message, got %d", n)
	}
}

// TestCompactor_IdlePruneAppliesViaAssembler 闭环固化记账的生效路径：账本
// 记录后组装产物中被滤（图缺席、结果占位、reasoning 清空），而历史本体原样
// ——「写什么落盘」与「给模型看什么」分离。
func TestCompactor_IdlePruneAppliesViaAssembler(t *testing.T) {
	t.Parallel()

	comp, prunes := newIdlePruneCompactor()
	hist := message.NewHistory()
	hist.Append(message.Message{Role: "user", Content: "old turn"})
	hist.Append(message.Message{Role: "tool", ToolCalls: []message.ToolCall{{ID: "t1", Name: "read", Result: bigResult()}}})
	// 5 条小 tool 推开「最近 5 条工具结果」保护窗口，让 t1 获得记账资格。
	for i := 0; i < 5; i++ {
		hist.Append(message.Message{Role: "tool", ToolCalls: []message.ToolCall{{ID: string(rune('a' + i)), Name: "read", Result: "small"}}})
	}
	hist.Append(message.Message{Role: "user", Content: "turn start"})
	hist.Append(message.Message{Role: "assistant", Content: "recent"})

	markIdle(comp, "sess", defaultIdlePruneGap)
	if did, err := comp.maybeIdlePrune("sess", hist); err != nil || !did {
		t.Fatalf("maybeIdlePrune did=%v err=%v", did, err)
	}

	a := newContextAssembler(prunes)
	out := a.assemble("sess", hist)
	want := "[output truncated, 24000 chars]"
	if got := out[1].ToolCalls[0].Result; got != want {
		t.Fatalf("assembled tool result = %q, want placeholder %q", got, want)
	}
	if got := hist.All()[1].ToolCalls[0].Result; got != bigResult() {
		t.Fatalf("history tool result must keep full text, got %d chars", len(got))
	}
}

// TestCompactor_IdlePruneIsIdempotent 固化记账幂等：第一次事件记账后，材料
// 收益耗尽，下一次空闲事件不再记账，历史本体两次一致（不回弹的经济性前提）。
func TestCompactor_IdlePruneIsIdempotent(t *testing.T) {
	t.Parallel()

	comp, _ := newIdlePruneCompactor()
	hist := message.NewHistory()
	hist.Append(message.Message{Role: "user", Content: "old turn"})
	hist.Append(message.Message{Role: "tool", ToolCalls: []message.ToolCall{{ID: "t1", Name: "read", Result: bigResult()}}})
	// 5 条小 tool 推开「最近 5 条工具结果」保护窗口，让 t1 获得记账资格。
	for i := 0; i < 5; i++ {
		hist.Append(message.Message{Role: "tool", ToolCalls: []message.ToolCall{{ID: string(rune('a' + i)), Name: "read", Result: "small"}}})
	}
	hist.Append(message.Message{Role: "user", Content: "turn start"})
	hist.Append(message.Message{Role: "assistant", Content: "recent"})

	markIdle(comp, "sess", defaultIdlePruneGap)
	if did, err := comp.maybeIdlePrune("sess", hist); err != nil || !did {
		t.Fatalf("first maybeIdlePrune did=%v err=%v", did, err)
	}
	first := hist.All()
	if did, err := comp.maybeIdlePrune("sess", hist); err != nil {
		t.Fatalf("second maybeIdlePrune err=%v", err)
	} else if did {
		t.Fatal("expected second idle prune to be a no-op (gains exhausted)")
	}
	second := hist.All()
	if len(first) != len(second) {
		t.Fatalf("history length changed: %d -> %d", len(first), len(second))
	}
}

// TestCompactor_IdlePruneKeepsRecentToolResults 固化门槛之三：最近 5 条工具
// 结果永不截断（无论多旧、多大）；更早的 tool 结果照常记账。
func TestCompactor_IdlePruneKeepsRecentToolResults(t *testing.T) {
	t.Parallel()

	comp, prunes := newIdlePruneCompactor()
	hist := message.NewHistory()
	hist.Append(message.Message{Role: "user", Content: "old turn"})
	// 1 条足够大的旧 tool（落在最近 5 条窗口之外）+ 5 条小 tool（窗口内）。
	hist.Append(message.Message{Role: "tool", ToolCalls: []message.ToolCall{{ID: "t-old", Name: "read", Result: bigResult()}}})
	for i := 0; i < 5; i++ {
		hist.Append(message.Message{Role: "tool", ToolCalls: []message.ToolCall{{ID: string(rune('a' + i)), Name: "read", Result: "small"}}})
	}
	hist.Append(message.Message{Role: "user", Content: "turn start"})
	hist.Append(message.Message{Role: "assistant", Content: "recent"})

	markIdle(comp, "sess", defaultIdlePruneGap)
	did, err := comp.maybeIdlePrune("sess", hist)
	if err != nil {
		t.Fatalf("maybeIdlePrune: %v", err)
	}
	if !did {
		t.Fatal("expected idle prune to record the old tool result")
	}
	msgs := hist.All()
	st := prunes.forSession("sess")
	if got := st.Actions(msgs[1].UID); len(got) != 1 || got[0] != PruneActionToolResult {
		t.Fatalf("old tool result must be recorded, got %v", got)
	}
	for i := 2; i <= 6; i++ {
		if actions := st.Actions(msgs[i].UID); len(actions) != 0 {
			t.Fatalf("recent tool result %d must stay exempt, got %v", i-2, actions)
		}
	}
}

// TestCompactor_IdlePruneNeverCutsIntoCurrentTurn 固化回合边界：候选区间不得
// 越过当前回合起点（最后一条真实 user 消息），回合内材料不入账；合成注入
// （api.synthetic）整体豁免。
func TestCompactor_IdlePruneNeverCutsIntoCurrentTurn(t *testing.T) {
	t.Parallel()

	comp, prunes := newIdlePruneCompactor()
	hist := message.NewHistory()
	hist.Append(message.Message{Role: "user", Content: "old turn"})
	hist.Append(message.Message{Role: "assistant", Content: "old", ReasoningContent: bigReasoning()})
	hist.Append(message.Message{Role: "user", Content: "turn start"})
	hist.Append(syntheticFact("injected fact"))
	hist.Append(message.Message{Role: "assistant", Content: "in-turn", ReasoningContent: bigReasoning()})

	markIdle(comp, "sess", defaultIdlePruneGap)
	did, err := comp.maybeIdlePrune("sess", hist)
	if err != nil {
		t.Fatalf("maybeIdlePrune: %v", err)
	}
	if !did {
		t.Fatal("expected old-turn reasoning to be recorded")
	}
	st := prunes.forSession("sess")
	msgs := hist.All()
	if got := st.Actions(msgs[1].UID); len(got) != 1 || got[0] != PruneActionReasoning {
		t.Fatalf("old-turn reasoning must be recorded, got %v", got)
	}
	if st.Len() != 1 {
		t.Fatalf("current-turn material must stay exempt, recorded %d messages", st.Len())
	}
	// 注入消息本体零改写（回合内材料 + synthetic 双重豁免）。
	if msgs[3].Content != "injected fact" {
		t.Fatalf("synthetic injection must stay intact: %+v", msgs[3])
	}
}

// TestCompactor_IdlePruneExemptsUIDLessMessages 固化保守兼容：无 UID 的存量
// 消息（Replace 装载的旧落盘历史）不参与记账，组装层同样豁免（见
// context_assembler_test.go）——旧会话行为等价于现状全量保留。
func TestCompactor_IdlePruneExemptsUIDLessMessages(t *testing.T) {
	t.Parallel()

	comp, prunes := newIdlePruneCompactor()
	hist := message.NewHistory()
	hist.Replace([]message.Message{
		{Role: "user", Content: "old turn"},
		{Role: "assistant", Content: "legacy", ReasoningContent: bigReasoning()},
		{Role: "user", Content: "turn start"},
	})
	markIdle(comp, "sess", defaultIdlePruneGap)
	if did, err := comp.maybeIdlePrune("sess", hist); err != nil || did {
		t.Fatalf("UID-less history must not be recorded, did=%v err=%v", did, err)
	}
	if prunes.forSession("sess").Len() != 0 {
		t.Fatal("UID-less messages must stay exempt from recording")
	}
}

// TestCompactor_IdlePruneSkipsEdgeHistories 固化两端保守保险丝：整个历史还在
// 同一回合内没有可修剪区间；历史里不存在真实 user 消息（全量压缩把用户输入
// 折进摘要后的形态）时回合边界无从定位——宁可放弃修剪也不把工作材料压掉
// （2026-12-02 生产事故防线，空闲触发下依旧成立）。
func TestCompactor_IdlePruneSkipsEdgeHistories(t *testing.T) {
	t.Parallel()

	t.Run("single turn history", func(t *testing.T) {
		t.Parallel()
		comp, prunes := newIdlePruneCompactor()
		hist := message.NewHistory()
		hist.Append(message.Message{Role: "user", Content: "single turn"})
		hist.Append(message.Message{Role: "assistant", Content: "step", ReasoningContent: bigReasoning()})
		markIdle(comp, "sess", defaultIdlePruneGap)
		if did, err := comp.maybeIdlePrune("sess", hist); err != nil || did {
			t.Fatalf("expected no prune on single-turn history, did=%v err=%v", did, err)
		}
		if prunes.forSession("sess").Len() != 0 {
			t.Fatal("single-turn history must record nothing")
		}
	})
	t.Run("no real user anchor", func(t *testing.T) {
		t.Parallel()
		comp, prunes := newIdlePruneCompactor()
		hist := message.NewHistory()
		hist.Append(compactSummaryMessage("earlier summary"))
		hist.Append(message.Message{Role: "assistant", Content: "working", ReasoningContent: bigReasoning()})
		markIdle(comp, "sess", defaultIdlePruneGap)
		if did, err := comp.maybeIdlePrune("sess", hist); err != nil || did {
			t.Fatalf("expected no prune without a real user anchor, did=%v err=%v", did, err)
		}
		if prunes.forSession("sess").Len() != 0 {
			t.Fatal("anchor-less history must record nothing")
		}
	})
}

// TestCompactor_IdlePruneSkipsOffloadedToolResult 固化意图：bash 溢写占位符
// 携带落盘路径与头尾预览，再截断会把路径截掉、模型永远拿不回全文——记账
// 路径同样豁免；普通大结果照常记账。
func TestCompactor_IdlePruneSkipsOffloadedToolResult(t *testing.T) {
	t.Parallel()

	comp, prunes := newIdlePruneCompactor()
	offloaded := toolbuiltin.BashOutputReferencePrefix + "/tmp/session/out.txt (123456 bytes). First/last lines preview:\n--- head ---\nLINE_HEAD\n--- tail ---\nLINE_TAIL\n]"
	// 6 条 tool：只有旧窗口外的那条有记账资格；offloaded 豁免后无合格候选，
	// 再补一条普通大结果凑总门槛。
	hist := message.NewHistory()
	hist.Append(message.Message{Role: "user", Content: "old turn"})
	hist.Append(message.Message{Role: "tool", ToolCalls: []message.ToolCall{{ID: "t-offload", Name: "bash", Result: offloaded}}})
	hist.Append(message.Message{Role: "tool", ToolCalls: []message.ToolCall{{ID: "t-plain", Name: "bash", Result: bigResult()}}})
	for i := 0; i < 5; i++ {
		hist.Append(message.Message{Role: "tool", ToolCalls: []message.ToolCall{{ID: string(rune('a' + i)), Name: "read", Result: "small"}}})
	}
	hist.Append(message.Message{Role: "user", Content: "turn start"})

	markIdle(comp, "sess", defaultIdlePruneGap)
	did, err := comp.maybeIdlePrune("sess", hist)
	if err != nil {
		t.Fatalf("maybeIdlePrune: %v", err)
	}
	if !did {
		t.Fatal("expected the plain big result to be recorded")
	}
	st := prunes.forSession("sess")
	msgs := hist.All()
	if actions := st.Actions(msgs[1].UID); len(actions) != 0 {
		t.Fatalf("offloaded placeholder must stay exempt, got %v", actions)
	}
	if got := st.Actions(msgs[2].UID); len(got) != 1 || got[0] != PruneActionToolResult {
		t.Fatalf("plain big result must be recorded, got %v", got)
	}
	if got := msgs[1].ToolCalls[0].Result; got != offloaded {
		t.Fatal("offloaded placeholder must stay byte-identical in history")
	}
}

// TestCompactor_IdlePruneGainThresholds 固化收益门槛：单条消息收益
// ≥ 200 token 才入账；一次事件总收益 ≥ 5000 token 才提交——不足则整体放弃
// （一条不记），避免为碎收益打掉前缀缓存尾部。
func TestCompactor_IdlePruneGainThresholds(t *testing.T) {
	t.Parallel()

	t.Run("item below 200 tokens is skipped", func(t *testing.T) {
		t.Parallel()
		comp, prunes := newIdlePruneCompactor()
		hist := message.NewHistory()
		hist.Append(message.Message{Role: "assistant", Content: "tiny", ReasoningContent: strings.Repeat("r", 800)}) // 200 tok 边界下不足
		hist.Append(message.Message{Role: "user", Content: "turn start"})
		markIdle(comp, "sess", defaultIdlePruneGap)
		if did, err := comp.maybeIdlePrune("sess", hist); err != nil || did {
			t.Fatalf("sub-threshold item must not trigger, did=%v err=%v", did, err)
		}
		if prunes.forSession("sess").Len() != 0 {
			t.Fatal("sub-threshold item must not be recorded")
		}
	})
	t.Run("total below 5000 tokens aborts whole event", func(t *testing.T) {
		t.Parallel()
		comp, prunes := newIdlePruneCompactor()
		hist := message.NewHistory()
		// 三条各 ~600 tok（均过单项门槛），总 ~1800 < 5000 → 整体放弃。
		for i := 0; i < 3; i++ {
			hist.Append(message.Message{Role: "assistant", Content: "old", ReasoningContent: strings.Repeat("r", 2400)})
			hist.Append(message.Message{Role: "user", Content: "turn boundary"})
		}
		markIdle(comp, "sess", defaultIdlePruneGap)
		if did, err := comp.maybeIdlePrune("sess", hist); err != nil || did {
			t.Fatalf("sub-threshold total must abort, did=%v err=%v", did, err)
		}
		if prunes.forSession("sess").Len() != 0 {
			t.Fatal("aborted event must record nothing (all-or-nothing)")
		}
	})
}

// TestCompactor_IdlePruneIdleGate 固化空闲门全链路：无活动记录不触发；回合
// 结束不久（空闲未满）不触发；空闲 ≥ 阈值触发；负阈值显式禁用。
func TestCompactor_IdlePruneIdleGate(t *testing.T) {
	t.Parallel()

	build := func() (*compactor, *message.History, *sessionPruneStates) {
		comp, prunes := newIdlePruneCompactor()
		hist := message.NewHistory()
		hist.Append(message.Message{Role: "user", Content: "old turn"})
		hist.Append(message.Message{Role: "tool", ToolCalls: []message.ToolCall{{ID: "t1", Name: "read", Result: bigResult()}}})
		// 5 条小 tool 推开「最近 5 条工具结果」保护窗口，让 t1 有记账资格。
		for i := 0; i < 5; i++ {
			hist.Append(message.Message{Role: "tool", ToolCalls: []message.ToolCall{{ID: string(rune('a' + i)), Name: "read", Result: "small"}}})
		}
		hist.Append(message.Message{Role: "user", Content: "turn start"})
		return comp, hist, prunes
	}

	t.Run("no activity record never prunes", func(t *testing.T) {
		t.Parallel()
		comp, hist, prunes := build()
		if did, err := comp.maybeIdlePrune("sess", hist); err != nil || did {
			t.Fatalf("first-turn session must not prune, did=%v err=%v", did, err)
		}
		if prunes.forSession("sess").Len() != 0 {
			t.Fatal("hot first turn must record nothing")
		}
	})
	t.Run("idle below gap never prunes", func(t *testing.T) {
		t.Parallel()
		comp, hist, prunes := build()
		comp.idles.touch("sess") // 上一回合刚结束
		if did, err := comp.maybeIdlePrune("sess", hist); err != nil || did {
			t.Fatalf("hot session must not prune, did=%v err=%v", did, err)
		}
		if prunes.forSession("sess").Len() != 0 {
			t.Fatal("hot session must record nothing")
		}
	})
	t.Run("idle past gap prunes once", func(t *testing.T) {
		t.Parallel()
		comp, hist, prunes := build()
		comp.idles.touch("sess")
		markIdle(comp, "sess", defaultIdlePruneGap)
		if did, err := comp.maybeIdlePrune("sess", hist); err != nil || !did {
			t.Fatalf("idle session must prune, did=%v err=%v", did, err)
		}
		if prunes.forSession("sess").Len() == 0 {
			t.Fatal("idle session must record decisions")
		}
	})
	t.Run("negative gap disables", func(t *testing.T) {
		t.Parallel()
		comp, prunes := newIdlePruneCompactor()
		comp.cfg.IdlePruneGap = -1
		hist := message.NewHistory()
		hist.Append(message.Message{Role: "user", Content: "old turn"})
		hist.Append(message.Message{Role: "tool", ToolCalls: []message.ToolCall{{ID: "t1", Name: "read", Result: bigResult()}}})
		hist.Append(message.Message{Role: "user", Content: "turn start"})
		markIdle(comp, "sess", 10*defaultIdlePruneGap)
		if did, err := comp.maybeIdlePrune("sess", hist); err != nil || did {
			t.Fatalf("negative gap must disable pruning, did=%v err=%v", did, err)
		}
		if prunes.forSession("sess").Len() != 0 {
			t.Fatal("disabled pruning must record nothing")
		}
	})
	t.Run("missing ledger disables", func(t *testing.T) {
		t.Parallel()
		comp := newCompactor(CompactConfig{Enabled: true}, defaultClaudeContextLimit)
		hist := message.NewHistory()
		hist.Append(message.Message{Role: "user", Content: "old turn"})
		hist.Append(message.Message{Role: "tool", ToolCalls: []message.ToolCall{{ID: "t1", Name: "read", Result: bigResult()}}})
		hist.Append(message.Message{Role: "user", Content: "turn start"})
		markIdle(comp, "sess", defaultIdlePruneGap)
		if did, err := comp.maybeIdlePrune("sess", hist); err != nil || did {
			t.Fatalf("missing ledger must disable pruning, did=%v err=%v", did, err)
		}
	})
}
