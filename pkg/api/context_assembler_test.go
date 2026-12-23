package api

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// assemblerSeedHistory 构造带稳定 UID 的测试历史：真实 user 回合起点 + 带图
// 块/文档块/思考内容的 assistant + 带长结果的 tool + 新回合 user。
func assemblerSeedHistory(t *testing.T) (*message.History, []message.Message) {
	t.Helper()
	hist := message.NewHistory()
	hist.Append(message.Message{Role: "user", Content: "turn 1"})
	hist.Append(message.Message{
		Role:             "assistant",
		Content:          "analysis",
		ReasoningContent: "private chain of thought",
		ContentBlocks: []message.ContentBlock{
			{Type: message.ContentBlockText, Text: "see this"},
			{Type: message.ContentBlockImage, MediaType: "image/png", Data: "img-bytes"},
			{Type: message.ContentBlockDocument, MediaType: "application/pdf", Data: "doc-bytes"},
		},
	})
	hist.Append(message.Message{
		Role: "tool",
		ToolCalls: []message.ToolCall{{
			ID:     "t1",
			Name:   "read",
			Result: strings.Repeat("result", 200),
		}},
	})
	hist.Append(message.Message{Role: "user", Content: "turn 2"})
	return hist, hist.All()
}

// TestContextAssemblerSummarySegmentPassesThrough 固化组装公式第一段：压缩
// 摘要消息是全量压缩水位线锚，原样出现在组装产物头部，其后消息照常进入
// 过滤作用域（阈值/反应式压缩 Replace 后的历史形态）。
func TestContextAssemblerSummarySegmentPassesThrough(t *testing.T) {
	t.Parallel()

	hist := message.NewHistory()
	hist.Append(message.Message{Role: "user", Content: "old request"})
	hist.Append(message.Message{Role: "assistant", Content: "old answer"})
	hist.Replace([]message.Message{
		compactSummaryMessage("earlier work summary"),
		{Role: "user", Content: "next request"},
	})
	hist.Append(message.Message{Role: "assistant", Content: "working"})

	a := newContextAssembler(newSessionPruneStates())
	out := a.assemble("sess", hist)

	if len(out) != 3 {
		t.Fatalf("assembled %d messages, want 3", len(out))
	}
	if !isCompactSummaryMessage(out[0]) {
		t.Fatalf("first assembled message must be the compact summary: role=%s", out[0].Role)
	}
	if !strings.HasPrefix(out[0].Content, compactSummaryWrapper) || !strings.Contains(out[0].Content, "earlier work summary") {
		t.Fatalf("summary message altered: %q", out[0].Content)
	}
	if out[1].Content != "next request" || out[2].Content != "working" {
		t.Fatalf("post-watermark messages must pass through: %+v", out[1:])
	}
}

// TestContextAssemblerIsCompactSummaryMessage 固化摘要锚判定：只有
// compactSummaryMessage 的构造形态命中，普通 assistant 消息与模型原文不误判。
func TestContextAssemblerIsCompactSummaryMessage(t *testing.T) {
	t.Parallel()

	summary := compactSummaryMessage("body")
	if !isCompactSummaryMessage(summary) {
		t.Fatal("compactSummaryMessage output must be recognized")
	}
	if isCompactSummaryMessage(message.Message{Role: "assistant", Content: "note\n\n" + compactSummaryWrapper}) {
		t.Fatal("assistant content merely containing the wrapper must not match")
	}
	if isCompactSummaryMessage(message.Message{Role: "user", Content: compactSummaryWrapper + "x"}) {
		t.Fatal("non-assistant role must not match")
	}
}

// TestContextAssemblerAppliesRecordedPruneDecisions 固化组装公式第二段：账本
// 中已记录的决策决定消息的模型可见形态（图/文档块原位替换为「已看过」注记、
// 消息内保留块原样、tool 结果占位、思考内容清空），且历史本体零改动——
// transcript 是唯一事实源，组装层只定义「给模型看什么」。
func TestContextAssemblerAppliesRecordedPruneDecisions(t *testing.T) {
	t.Parallel()

	hist, msgs := assemblerSeedHistory(t)
	prunes := newSessionPruneStates()
	if err := prunes.forSession("sess").Record(msgs[1].UID, PruneActionImageBlocks); err != nil {
		t.Fatalf("record image blocks: %v", err)
	}
	if err := prunes.forSession("sess").Record(msgs[1].UID, PruneActionReasoning); err != nil {
		t.Fatalf("record reasoning: %v", err)
	}
	if err := prunes.forSession("sess").Record(msgs[2].UID, PruneActionToolResult); err != nil {
		t.Fatalf("record tool result: %v", err)
	}

	a := newContextAssembler(prunes)
	out := a.assemble("sess", hist)

	if len(out) != len(msgs) {
		t.Fatalf("assembled %d messages, want %d (decisions filter content, not messages)", len(out), len(msgs))
	}
	prunedAssistant := out[1]
	if len(prunedAssistant.ContentBlocks) != 2 ||
		prunedAssistant.ContentBlocks[0].Type != message.ContentBlockText || prunedAssistant.ContentBlocks[0].Text != "see this" ||
		prunedAssistant.ContentBlocks[1].Type != message.ContentBlockText || prunedAssistant.ContentBlocks[1].Text != seenContentNote {
		t.Fatalf("image/document blocks must be replaced by the seen-note with kept text intact: %+v", prunedAssistant.ContentBlocks)
	}
	if prunedAssistant.ReasoningContent != "" {
		t.Fatalf("reasoning must be cleared in assembled view: %q", prunedAssistant.ReasoningContent)
	}
	want := "[output truncated, " + itoa(len([]rune(msgs[2].ToolCalls[0].Result))) + " chars]"
	if got := out[2].ToolCalls[0].Result; got != want {
		t.Fatalf("tool result = %q, want placeholder %q", got, want)
	}
	// 决策不落回历史：transcript 完整性（父 spec 测试决策断言 1 的组装层半边）。
	full := hist.All()
	if len(full[1].ContentBlocks) != 3 || full[1].ReasoningContent != "private chain of thought" {
		t.Fatalf("history body must stay intact: %+v", full[1])
	}
	if full[2].ToolCalls[0].Result != msgs[2].ToolCalls[0].Result {
		t.Fatalf("history tool result must keep full text: %q", full[2].ToolCalls[0].Result)
	}
}

// TestContextAssemblerDecisionsStableAcrossRequests 固化验收第 3 条：修剪决策
// 是 UID 的纯函数 + 单调——跨请求稳定复用、不回弹；新到的消息只构成尾部追加，
// 已组装前缀（含被滤形态）逐字节稳定。
func TestContextAssemblerDecisionsStableAcrossRequests(t *testing.T) {
	t.Parallel()

	hist, msgs := assemblerSeedHistory(t)
	prunes := newSessionPruneStates()
	a := newContextAssembler(prunes)

	first := a.assemble("sess", hist)
	if first[1].ContentBlocks[1].Type != message.ContentBlockImage {
		t.Fatalf("no decision recorded yet: image must be visible, got %+v", first[1].ContentBlocks)
	}

	if err := prunes.forSession("sess").Record(msgs[1].UID, PruneActionImageBlocks); err != nil {
		t.Fatalf("record: %v", err)
	}
	second := a.assemble("sess", hist)
	if len(second[1].ContentBlocks) != 2 {
		t.Fatalf("recorded decision must apply on next request (kept text + seen-note): %+v", second[1].ContentBlocks)
	}

	// 增量：历史尾部追加新消息后，组装产物 = 上一请求产物 + 新消息。
	hist.Append(message.Message{Role: "user", Content: "turn 3"})
	third := a.assemble("sess", hist)
	if len(third) != len(second)+1 {
		t.Fatalf("assembled len=%d, want previous %d + 1 appended", len(third), len(second))
	}
	for i := range second {
		if !reflect.DeepEqual(second[i], third[i]) {
			t.Fatalf("prefix must stay byte-stable across requests (no rebound):\nprev[%d]=%+v\nnow [%d]=%+v", i, second[i], i, third[i])
		}
	}
	if third[len(third)-1].Content != "turn 3" {
		t.Fatalf("appended message missing from assembled tail: %+v", third[len(third)-1])
	}

	// 单调：再记第二个动作，已生效的动作不被撤销。
	if err := prunes.forSession("sess").Record(msgs[1].UID, PruneActionReasoning); err != nil {
		t.Fatalf("record reasoning: %v", err)
	}
	fourth := a.assemble("sess", hist)
	if len(fourth[1].ContentBlocks) != 2 {
		t.Fatalf("image decision must not rebound (kept text + seen-note): %+v", fourth[1].ContentBlocks)
	}
	if fourth[1].ReasoningContent != "" {
		t.Fatalf("newly recorded action must apply: %q", fourth[1].ReasoningContent)
	}
}

// TestContextAssemblerUIDLessMessagesExempt 固化保守兼容：无 UID 的消息
// （存量历史经 Replace 装载、压缩摘要）不参与修剪，组装产物原样保留——
// 旧会话行为等价于现状全量保留。
func TestContextAssemblerUIDLessMessagesExempt(t *testing.T) {
	t.Parallel()

	legacy := message.Message{
		Role: "assistant",
		ContentBlocks: []message.ContentBlock{
			{Type: message.ContentBlockText, Text: "legacy"},
			{Type: message.ContentBlockImage, Data: "legacy-img"},
		},
	}
	hist := message.NewHistory()
	hist.Replace([]message.Message{legacy}) // Replace 不分配 UID
	if hist.All()[0].UID != "" {
		t.Fatal("precondition: Replace must not assign UIDs")
	}

	prunes := newSessionPruneStates()
	a := newContextAssembler(prunes)
	out := a.assemble("sess", hist)
	if len(out) != 1 || len(out[0].ContentBlocks) != 2 {
		t.Fatalf("UID-less message must pass through unpruned: %+v", out)
	}
}

// TestContextAssemblerSeenNoteTellsModelImageWasSeen 固化决策 6（票 07 验收
// 第 1 条，单元半边）：账本记图剥离后，该消息在组装产物原位以「已看过」文本
// 注记告知模型——图片已看过、已从上下文移除，防止模型重复读取。注记是组装层
// 产物：落在剥离后 ContentBlocks 的 text 块里，历史本体零改写（图块原样）。
func TestContextAssemblerSeenNoteTellsModelImageWasSeen(t *testing.T) {
	t.Parallel()

	hist := message.NewHistory()
	hist.Append(message.Message{
		Role:          "user",
		Content:       "warmup",
		ContentBlocks: []message.ContentBlock{{Type: message.ContentBlockImage, MediaType: "image/png", Data: "img-bytes"}},
	})
	hist.Append(message.Message{Role: "user", Content: "turn 2"})
	msgs := hist.All()

	prunes := newSessionPruneStates()
	if err := prunes.forSession("sess").Record(msgs[0].UID, PruneActionImageBlocks); err != nil {
		t.Fatalf("record: %v", err)
	}

	a := newContextAssembler(prunes)
	out := a.assemble("sess", hist)

	// 原位「图片→注记」替换：组装产物带一个 text 注记块，模型可见。
	if len(out[0].ContentBlocks) != 1 || out[0].ContentBlocks[0].Type != message.ContentBlockText {
		t.Fatalf("assembled view must replace the image with one text note: %+v", out[0].ContentBlocks)
	}
	note := out[0].ContentBlocks[0].Text
	if !strings.Contains(note, "已看过") || !strings.Contains(note, "已从上下文移除") {
		t.Fatalf("seen-note must tell the model the image was seen and removed: %q", note)
	}

	// 注记是组装层产物：历史本体（落盘投影）图块原样，注记零泄漏。
	body := hist.All()[0].ContentBlocks
	if len(body) != 1 || body[0].Type != message.ContentBlockImage || body[0].Data != "img-bytes" {
		t.Fatalf("history body must keep the image (note is assembly-only): %+v", body)
	}
}

// TestContextAssemblerSeenNoteCoexistsAndNeverStacks 固化注记的三条边界：
// ① 与保留块共存（剥图不吞消息内其他内容，注记附加在剥离后的块列表尾部）；
// ② 幂等不叠加（重复组装恒一条注记——每条消息修剪至多一次的组装侧呈现）；
// ③ 只记 Reasoning/ToolResult 动作的消息不产生注记（注记专属图剥离告知）。
func TestContextAssemblerSeenNoteCoexistsAndNeverStacks(t *testing.T) {
	t.Parallel()

	hist := message.NewHistory()
	hist.Append(message.Message{
		Role:             "assistant",
		Content:          "analysis",
		ReasoningContent: "chain of thought",
		ContentBlocks: []message.ContentBlock{
			{Type: message.ContentBlockText, Text: "see this"},
			{Type: message.ContentBlockImage, Data: "img-bytes"},
		},
	})
	hist.Append(message.Message{
		Role:          "user",
		Content:       "docs",
		ContentBlocks: []message.ContentBlock{{Type: message.ContentBlockDocument, MediaType: "application/pdf", Data: "doc-bytes"}},
	})
	msgs := hist.All()

	prunes := newSessionPruneStates()
	if err := prunes.forSession("sess").Record(msgs[0].UID, PruneActionImageBlocks); err != nil {
		t.Fatalf("record image blocks: %v", err)
	}
	if err := prunes.forSession("sess").Record(msgs[0].UID, PruneActionReasoning); err != nil {
		t.Fatalf("record reasoning: %v", err)
	}
	if err := prunes.forSession("sess").Record(msgs[1].UID, PruneActionImageBlocks); err != nil {
		t.Fatalf("record document blocks: %v", err)
	}

	a := newContextAssembler(prunes)
	first := a.assemble("sess", hist)

	// ① 共存：保留的 text 块原样，注记附加其后；文档块剥离同样产出注记。
	if len(first[0].ContentBlocks) != 2 ||
		first[0].ContentBlocks[0].Type != message.ContentBlockText || first[0].ContentBlocks[0].Text != "see this" ||
		first[0].ContentBlocks[1].Type != message.ContentBlockText || !strings.Contains(first[0].ContentBlocks[1].Text, "已看过") {
		t.Fatalf("kept text block must survive with the note appended: %+v", first[0].ContentBlocks)
	}
	if len(first[1].ContentBlocks) != 1 || first[1].ContentBlocks[0].Type != message.ContentBlockText || !strings.Contains(first[1].ContentBlocks[0].Text, "已看过") {
		t.Fatalf("stripped document blocks must yield the seen-note: %+v", first[1].ContentBlocks)
	}

	// ② 幂等：重复组装注记恒一条，形态逐字节稳定。
	second := a.assemble("sess", hist)
	if len(second[0].ContentBlocks) != len(first[0].ContentBlocks) {
		t.Fatalf("repeated assembly must not stack notes: %+v", second[0].ContentBlocks)
	}
	for i := range first {
		if !reflect.DeepEqual(first[i], second[i]) {
			t.Fatalf("assembled view must be stable across requests (note never drifts):\nprev[%d]=%+v\nnow [%d]=%+v", i, first[i], i, second[i])
		}
	}

	// ③ 注记专属图剥离：只记 Reasoning 动作的消息（如 tool 结果截断同理）不产生注记。
	reasoningOnly := message.NewHistory()
	reasoningOnly.Append(message.Message{Role: "assistant", Content: "thought hard", ReasoningContent: "chain"})
	rMsgs := reasoningOnly.All()
	if err := prunes.forSession("sess2").Record(rMsgs[0].UID, PruneActionReasoning); err != nil {
		t.Fatalf("record reasoning: %v", err)
	}
	out := newContextAssembler(prunes).assemble("sess2", reasoningOnly)
	if len(out[0].ContentBlocks) != 0 {
		t.Fatalf("reasoning-only prune must not produce a seen-note: %+v", out[0].ContentBlocks)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	digits := ""
	for n > 0 {
		digits = string(rune('0'+n%10)) + digits
		n /= 10
	}
	return digits
}

// assertPrefixStable 断言相邻两次请求的组装产物满足 KV cache 四铁律（Q1 修订
// 非触发轮形态）：公共前缀逐字节稳定，尾部只追加或只裁剪。
func assertPrefixStable(t *testing.T, prev, next []model.Message, label string) {
	t.Helper()
	common := len(prev)
	if len(next) < common {
		common = len(next)
	}
	for i := 0; i < common; i++ {
		if !reflect.DeepEqual(prev[i], next[i]) {
			t.Fatalf("%s: message %d changed between requests (prefix must stay stable)\nprev=%+v\nnext=%+v", label, i, prev[i], next[i])
		}
	}
}

// TestRunLoopAssembledContextPrefixStable 固化票面验收第 2 条（Runtime 级）：
// 非触发轮相邻两次请求的组装产物严格「前缀稳定 + 尾部追加」。回合内三次模型
// 调用 + 跨回合一次调用，AutoCompact 挂在组装点上游每轮预检但不触发——证明
// 共用组装点本身不破坏前缀稳定。
func TestRunLoopAssembledContextPrefixStable(t *testing.T) {
	t.Parallel()

	root := newClaudeProject(t)
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{ID: "c1", Name: "echo", Arguments: map[string]any{"text": "one"}}}}},
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{ID: "c2", Name: "echo", Arguments: map[string]any{"text": "two"}}}}},
		{Message: model.Message{Role: "assistant", Content: "turn one final"}},
		{Message: model.Message{Role: "assistant", Content: "turn two final"}},
	}}
	rt, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       mdl,
		Tools:       []tool.Tool{&echoTool{}},
		AutoCompact: CompactConfig{Enabled: true, Threshold: 0.99, PreserveCount: 2},
		Sandbox:     SandboxOptions{AllowedPaths: []string{root}, Root: root, NetworkAllow: []string{"localhost"}},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if _, err := rt.Run(context.Background(), Request{SessionID: "s-prefix", Prompt: "start", ToolWhitelist: []string{"echo"}}); err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if _, err := rt.Run(context.Background(), Request{SessionID: "s-prefix", Prompt: "again"}); err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	if len(mdl.requests) != 4 {
		t.Fatalf("expected 4 model requests, got %d", len(mdl.requests))
	}
	for i := 1; i < len(mdl.requests); i++ {
		prev := mdl.requests[i-1].Messages
		next := mdl.requests[i].Messages
		assertPrefixStable(t, prev, next, fmt.Sprintf("requests[%d]->[%d]", i-1, i))
		if len(next) < len(prev) {
			t.Fatalf("requests[%d] shrank from %d to %d (non-trigger rounds must append, not shrink)", i, len(prev), len(next))
		}
	}
}

// TestRunLoopPruneDecisionStableAcrossRequests 固化票面验收第 3 条（Runtime
// 级）：修剪决策跨请求稳定复用不回弹——决策生效后模型请求不再见到图，历史
// 本体图块原样保留；同时固化 Q6 口径：SessionContextBreakdown 按组装产物
// 估算（被滤图块的 1600 token 不再计入，进度条不再虚高）。
func TestRunLoopPruneDecisionStableAcrossRequests(t *testing.T) {
	t.Parallel()

	root := newClaudeProject(t)
	png := injectionTestPNG(t, 6, 4)
	if err := os.WriteFile(filepath.Join(root, "pic.png"), png, 0o644); err != nil {
		t.Fatal(err)
	}
	b64 := base64.StdEncoding.EncodeToString(png)
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{ID: "v1", Name: "view_image", Arguments: map[string]any{"path": "pic.png"}}}}},
		{Message: model.Message{Role: "assistant", Content: "first done"}},
		{Message: model.Message{Role: "assistant", Content: "second done"}},
		{Message: model.Message{Role: "assistant", Content: "third done"}},
	}}
	rt, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       mdl,
		Sandbox:     SandboxOptions{AllowedPaths: []string{root}, Root: root, NetworkAllow: []string{"localhost"}},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	sid := "s-prune-stable"
	if _, err := rt.Run(context.Background(), Request{SessionID: sid, Prompt: "look", ToolWhitelist: []string{"view_image"}}); err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	// 回合 1 第二次请求可见注入图（决策尚未做出）。
	if !requestCarriesImage(mdl.requests[1], b64) {
		t.Fatal("turn-1 request must still carry the injected image before any decision")
	}

	hist, ok := rt.histories.Loaded(sid)
	if !ok {
		t.Fatal("session history missing")
	}
	var injectionUID string
	for _, m := range hist.All() {
		if m.Metadata["kind"] == "tool_image" {
			injectionUID = m.UID
		}
	}
	if injectionUID == "" {
		t.Fatal("tool_image injection missing or UID-less")
	}
	if err := rt.prunes.forSession(sid).Record(injectionUID, PruneActionImageBlocks); err != nil {
		t.Fatalf("record: %v", err)
	}

	// 两个后续回合：决策必须跨请求稳定复用（不回弹）。
	for turn := 2; turn <= 3; turn++ {
		before := len(mdl.requests)
		if _, err := rt.Run(context.Background(), Request{SessionID: sid, Prompt: fmt.Sprintf("again %d", turn)}); err != nil {
			t.Fatalf("turn %d: %v", turn, err)
		}
		for i := before; i < len(mdl.requests); i++ {
			if requestCarriesImage(mdl.requests[i], b64) {
				t.Fatalf("turn-%d request %d must not carry the pruned image (decision rebound)", turn, i)
			}
		}
	}

	// transcript 完整性：历史本体的图块原样保留。
	for _, m := range hist.All() {
		if m.Metadata["kind"] != "tool_image" {
			continue
		}
		if len(m.ContentBlocks) != 1 || m.ContentBlocks[0].Type != message.ContentBlockImage || m.ContentBlocks[0].Data != b64 {
			t.Fatalf("history body must keep the image (append-only transcript): %+v", m.ContentBlocks)
		}
	}

	// Q6 口径：Breakdown 按组装产物估算 = 全量历史 token − 被滤图块（1600）
	// + 「已看过」注记 text 块（NaiveCounter 对 text 块按 len/4 计）。
	bd, ok := rt.SessionContextBreakdown(sid)
	if !ok {
		t.Fatal("breakdown missing")
	}
	fullTokens := hist.TokenCount()
	if want := fullTokens - 1600 + len(seenContentNote)/4; bd.Messages != want {
		t.Fatalf("breakdown.Messages=%d, want assembled-basis %d (full %d - 1600 image + note)", bd.Messages, want, fullTokens)
	}
	if bd.Used != bd.Messages+bd.SystemPrompt+bd.Tools {
		t.Fatalf("Used=%d must equal sum of parts", bd.Used)
	}
}

// TestReactiveCompactRetryUsesAssembler 固化反应式压缩路径共用同一组装层：
// prompt_too_long 兜底压缩后的重试请求必须经组装层产出——摘要消息在头部
// （水位线锚），被滤图块缺席；触发轮历史本体经 Replace 后图块仍在保留段。
func TestReactiveCompactRetryUsesAssembler(t *testing.T) {
	t.Parallel()

	root := newClaudeProject(t)
	mdl := &sequenceModel{steps: []sequenceStep{
		{err: errors.New("413 prompt_too_long: request context too long")},
		{resp: &model.Response{Message: model.Message{Role: "assistant", Content: "<summary>earlier work</summary>"}}},
		{resp: &model.Response{Message: model.Message{Role: "assistant", Content: "recovered"}}},
	}}
	rt, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       mdl,
		Sandbox:     SandboxOptions{AllowedPaths: []string{root}, Root: root, NetworkAllow: []string{"localhost"}},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	sid := "s-reactive"
	hist, err := rt.histories.Get(sid)
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	// 布局保证注入消息落在反应式压缩的保留段（preserve=2 ⇒ 裁头 4 条）：
	// 折进摘要的是旧回合材料，注入本体随保留段原样留存。
	hist.Append(message.Message{Role: "user", Content: "look"})
	hist.Append(message.Message{Role: "assistant", Content: "checking", ToolCalls: []message.ToolCall{{ID: "v1", Name: "view_image"}}})
	hist.Append(message.Message{Role: "tool", ToolCalls: []message.ToolCall{{ID: "v1", Name: "view_image", Result: "pic loaded"}}})
	hist.Append(message.Message{Role: "assistant", Content: "noted"})
	hist.Append(message.Message{
		Role:    "user",
		Content: "[system] 工具 view_image 返回的 1 张图片已注入本条消息",
		Metadata: map[string]any{
			"kind":            "tool_image",
			metadataSynthetic: true,
			metadataTimestamp: time.Now().UnixMilli(),
		},
		ContentBlocks: []message.ContentBlock{{Type: message.ContentBlockImage, Data: "imgdata"}},
	})
	injectionUID := hist.All()[4].UID
	if err := rt.prunes.forSession(sid).Record(injectionUID, PruneActionImageBlocks); err != nil {
		t.Fatalf("record: %v", err)
	}

	if _, err := rt.Run(context.Background(), Request{SessionID: sid, Prompt: "again"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(mdl.requests) != 3 {
		t.Fatalf("expected fail->summary->retry sequence, got %d calls", len(mdl.requests))
	}
	if requestCarriesImage(mdl.requests[0], "imgdata") {
		t.Fatal("first request must already apply the recorded decision")
	}
	retry := mdl.requests[2].Messages
	if len(retry) == 0 || !isCompactSummaryMessage(message.Message{Role: retry[0].Role, Content: retry[0].Content}) {
		t.Fatalf("retry request must start with the compact summary, got %+v", firstMessage(retry))
	}
	if requestCarriesImage(mdl.requests[2], "imgdata") {
		t.Fatal("retry request must go through the assembler (image stays filtered)")
	}
	// 触发轮 transcript 完整性：注入消息随保留段留存，Replace 不改写其本体，
	// 图块与 UID 原样保留（决策因此跨触发轮继续生效）。
	var kept *message.Message
	for _, m := range hist.All() {
		if m.Metadata["kind"] == "tool_image" {
			kept = &m
		}
	}
	if kept == nil || kept.UID != injectionUID || len(kept.ContentBlocks) != 1 || kept.ContentBlocks[0].Data != "imgdata" {
		t.Fatalf("history body must keep the injection intact after reactive compaction: %+v", kept)
	}
}

// sequenceModel 按预排步骤序列应答的 fake model：每步要么返回错误，要么返回
// 响应。供反应式压缩的「失败→摘要→重试」三段序列驱动。
type sequenceStep struct {
	resp *model.Response
	err  error
}

type sequenceModel struct {
	steps    []sequenceStep
	requests []model.Request
}

func (m *sequenceModel) step() (sequenceStep, bool) {
	if len(m.requests) >= len(m.steps) {
		return sequenceStep{}, false
	}
	return m.steps[len(m.requests)], true
}

func (m *sequenceModel) Complete(_ context.Context, req model.Request) (*model.Response, error) {
	step, ok := m.step()
	if !ok {
		return nil, errors.New("sequenceModel: unexpected call")
	}
	m.requests = append(m.requests, req)
	return step.resp, step.err
}

func (m *sequenceModel) CompleteStream(ctx context.Context, req model.Request, cb model.StreamHandler) error {
	resp, err := m.Complete(ctx, req)
	if err != nil {
		return err
	}
	return cb(model.StreamResult{Final: true, Response: resp})
}

func requestCarriesImage(req model.Request, data string) bool {
	for _, m := range req.Messages {
		for _, blk := range m.ContentBlocks {
			if blk.Type == model.ContentBlockImage && blk.Data == data {
				return true
			}
		}
	}
	return false
}

func firstMessage(msgs []model.Message) *model.Message {
	if len(msgs) == 0 {
		return nil
	}
	return &msgs[0]
}
