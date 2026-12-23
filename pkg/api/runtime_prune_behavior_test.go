package api

// Runtime 级行为测试 seam（票 04 验收：断言 1-4）。以 fake model 驱动完整
// 多轮回合（先例 view_image_injection_test.go），在同一场景上分别固化：
//
//	断言 1 transcript 完整性：触发修剪后 History 本体（含落盘投影）字节不变
//	断言 2 组装单调性：非触发轮「前缀稳定 + 尾部追加」；触发轮差异恰为一次性
//	       单调修剪点集合，之后重新稳定不回弹（全量压缩触发轮豁免见
//	       TestRuntimePruneSeamFullCompactReset）
//	断言 3 修剪不可逆：图一旦从组装产物消失，后续请求不再出现
//	断言 4 回合内材料保留：回合结束前图片与 tool 结果在组装产物中原样可见
//
// 场景布局（4 回合，stubModel.requests 共 6 次组装产物）：
//
//	回合 1 "warmup"（带图 ContentBlocks）→ warm ok + 24000 字符 reasoning
//	回合 2 "look"（view_image ×2，注入图 ×2）→ v1/v2 tool 调用 + done
//	回合 3 "again" → final；回合 4 "one more" → end
//
//	req[0]=[warmup(图)]；req[1]=触发轮（warmup 剥图 + warm ok 清 reasoning，
//	尾部追加 warm ok/look）；req[2..3]=非触发轮（前缀稳定 + 尾部追加工具批次）；
//	req[4]=第二触发轮（材料已记光，幂等无新修剪点 → 重新稳定）；req[5]=非触发轮。
// 回合间隔显式 sleep：空闲时长 = 回合结束 touch 到下一轮开始的时间差，Windows
// 时钟粒度下紧连两次 Run 差值可能为 0（见 tool_image_synthetic_test.go 同注）。

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/model"
)

// seamSig 是组装产物中一条 model.Message 的可见形态签名（convertMessages 保留
// 的五个字段；块签名编码 Type:Text:Data，注记块因此可被精确断言），断言 2/3/5
// 据此做跨请求对比。
type seamSig struct {
	role      string
	content   string
	reasoning string
	blocks    string
	tools     string
}

func seamSignature(m model.Message) seamSig {
	var b strings.Builder
	for i, blk := range m.ContentBlocks {
		if i > 0 {
			b.WriteString("|")
		}
		fmt.Fprintf(&b, "%s:%s:%s", blk.Type, blk.Text, blk.Data)
	}
	var tc strings.Builder
	for i, call := range m.ToolCalls {
		if i > 0 {
			tc.WriteString("|")
		}
		fmt.Fprintf(&tc, "%s:%s:%s", call.ID, call.Name, call.Result)
	}
	return seamSig{role: m.Role, content: m.Content, reasoning: m.ReasoningContent, blocks: b.String(), tools: tc.String()}
}

func seamSignatures(req model.Request) []seamSig {
	out := make([]seamSig, 0, len(req.Messages))
	for _, m := range req.Messages {
		out = append(out, seamSignature(m))
	}
	return out
}

// assertSeamPrefixStable 断言 next 的前 len(prev) 条签名与 prev 逐条一致
// （非触发轮：前缀稳定 + 尾部追加/尾部裁剪，KV cache 前缀不失效）。
func assertSeamPrefixStable(t *testing.T, prev, next []seamSig, label string) {
	t.Helper()
	if len(next) < len(prev) {
		t.Fatalf("%s: assembly shrank: %d -> %d", label, len(prev), len(next))
	}
	for i := range prev {
		if prev[i] != next[i] {
			t.Fatalf("%s: prefix broke at message %d\nprev=%+v\nnext=%+v", label, i, prev[i], next[i])
		}
	}
}

type pruneSeamEnv struct {
	rt           *Runtime
	mdl          *stubModel
	sid          string
	pngB64       string
	bigReasoning string
}

// runPruneSeamScenario 驱动上述 4 回合场景到结束，返回环境供各断言测试检查。
func runPruneSeamScenario(t *testing.T) *pruneSeamEnv {
	t.Helper()

	root := newClaudeProject(t)
	png := injectionTestPNG(t, 6, 4)
	if err := os.WriteFile(filepath.Join(root, "pic.png"), png, 0o644); err != nil {
		t.Fatal(err)
	}
	b64 := base64.StdEncoding.EncodeToString(png)
	bigReasoning := strings.Repeat("r", 24000) // 6000 tok，过记账门槛
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", Content: "warm ok", ReasoningContent: bigReasoning}},
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{
			{ID: "v1", Name: "view_image", Arguments: map[string]any{"path": "pic.png"}},
		}}},
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{
			{ID: "v2", Name: "view_image", Arguments: map[string]any{"path": "pic.png"}},
		}}},
		{Message: model.Message{Role: "assistant", Content: "done"}},
		{Message: model.Message{Role: "assistant", Content: "final"}},
		{Message: model.Message{Role: "assistant", Content: "end"}},
	}}
	rt, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       mdl,
		AutoCompact: CompactConfig{Enabled: true, Threshold: 0.99, PreserveCount: 2, IdlePruneGap: time.Microsecond},
		Sandbox:     SandboxOptions{AllowedPaths: []string{root}, Root: root, NetworkAllow: []string{"localhost"}},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	const sid = "s-seam"
	turns := []struct {
		prompt    string
		blocks    []model.ContentBlock
		whitelist []string
	}{
		{prompt: "warmup", blocks: []model.ContentBlock{{Type: model.ContentBlockImage, MediaType: "image/png", Data: b64}}},
		{prompt: "look", whitelist: []string{"view_image"}},
		{prompt: "again"},
		{prompt: "one more"},
	}
	for i, turn := range turns {
		if _, err := rt.Run(context.Background(), Request{
			SessionID:     sid,
			Prompt:        turn.prompt,
			ContentBlocks: turn.blocks,
			ToolWhitelist: turn.whitelist,
		}); err != nil {
			t.Fatalf("turn %d (%s): %v", i, turn.prompt, err)
		}
		if i < len(turns)-1 {
			time.Sleep(5 * time.Millisecond)
		}
	}
	return &pruneSeamEnv{rt: rt, mdl: mdl, sid: sid, pngB64: b64, bigReasoning: bigReasoning}
}

// TestRuntimePruneSeamTranscriptIntegrity 断言 1：触发修剪后 History 本体零改写
// （图块、reasoning、tool 结果、注入图全部原样）——落盘是本体的序列化投影，
// 本体不变即落盘字节不变；修剪只体现在修剪状态账本（UID → 动作）里。
func TestRuntimePruneSeamTranscriptIntegrity(t *testing.T) {
	t.Parallel()

	env := runPruneSeamScenario(t)
	hist, ok := env.rt.SessionHistory(env.sid)
	if !ok {
		t.Fatal("session history missing")
	}

	seenWarmupImg, seenReasoning, seenInjections := false, false, 0
	for _, m := range hist {
		switch {
		case m.Role == "user" && m.Content == "warmup":
			if len(m.ContentBlocks) != 1 || m.ContentBlocks[0].Type != message.ContentBlockImage || m.ContentBlocks[0].Data != env.pngB64 {
				t.Fatalf("warmup image block was rewritten: %+v", m.ContentBlocks)
			}
			seenWarmupImg = true
		case m.Role == "assistant" && m.Content == "warm ok":
			if m.ReasoningContent != env.bigReasoning {
				t.Fatalf("warm ok reasoning was rewritten: %d chars", len(m.ReasoningContent))
			}
			seenReasoning = true
		case m.Role == "user" && strings.Contains(m.Content, "已注入本条消息"):
			seenInjections++
			if len(m.ContentBlocks) != 1 || m.ContentBlocks[0].Data != env.pngB64 {
				t.Fatalf("injection image was rewritten: %+v", m.ContentBlocks)
			}
		case m.Role == "tool":
			if strings.Contains(m.ToolCalls[0].Result, "truncated") {
				t.Fatalf("tool result was rewritten in history: %q", m.ToolCalls[0].Result)
			}
		}
	}
	if !seenWarmupImg || !seenReasoning || seenInjections != 2 {
		t.Fatalf("scenario shape wrong: warmupImg=%v reasoning=%v injections=%d", seenWarmupImg, seenReasoning, seenInjections)
	}

	// 修剪只写账本：warmup 记图剥离、warm ok 记 reasoning 清空。
	st := env.rt.prunes.forSession(env.sid)
	msgs := hist
	var warmupActions, warmActions []PruneAction
	for _, m := range msgs {
		switch {
		case m.Role == "user" && m.Content == "warmup":
			warmupActions = st.Actions(m.UID)
		case m.Role == "assistant" && m.Content == "warm ok":
			warmActions = st.Actions(m.UID)
		}
	}
	if len(warmupActions) != 1 || warmupActions[0] != PruneActionImageBlocks {
		t.Fatalf("warmup ledger actions = %v, want [image_blocks_stripped]", warmupActions)
	}
	if len(warmActions) != 1 || warmActions[0] != PruneActionReasoning {
		t.Fatalf("warm ok ledger actions = %v, want [reasoning_cleared]", warmActions)
	}
}

// TestRuntimePruneSeamPruneIrreversible 断言 3：修剪不可逆——warmup 的图从
// req[1] 起被「已看过」注记原位替换（图块不再出现），warm ok 的 reasoning 同步
// 清空，之后全部请求（含未再触发修剪的 req[4]/req[5]）持续缺席，绝不回弹。
func TestRuntimePruneSeamPruneIrreversible(t *testing.T) {
	t.Parallel()

	env := runPruneSeamScenario(t)
	if len(env.mdl.requests) != 6 {
		t.Fatalf("expected 6 assembled requests, got %d", len(env.mdl.requests))
	}
	// 前提自检：req[0]（触发前）warmup 的图还在——消失确由修剪导致。
	if sigs := seamSignatures(env.mdl.requests[0]); len(sigs) != 1 || sigs[0].blocks == "" {
		t.Fatalf("req[0] must carry the warmup image before pruning: %+v", sigs)
	}
	for i := 1; i < len(env.mdl.requests); i++ {
		for _, m := range env.mdl.requests[i].Messages {
			if m.Role == "user" && m.Content == "warmup" {
				// 图被注记原位替换：组装产物中任何 image 块再现即回弹。
				for _, blk := range m.ContentBlocks {
					if blk.Type == model.ContentBlockImage {
						t.Fatalf("req[%d]: warmup image resurfaced in assembled view", i)
					}
				}
			}
			if m.Role == "assistant" && m.Content == "warm ok" && m.ReasoningContent != "" {
				t.Fatalf("req[%d]: warm ok reasoning resurfaced in assembled view", i)
			}
		}
	}
}

// TestRuntimePruneSeamAssemblyMonotonicity 断言 2：组装单调性。req[1] 是触发
// 轮——相对 req[0] 的差异恰为一次性单调修剪点集合（warmup 图剥离、warm ok
// reasoning 清空，均发生在「上次组装后新增的消息」上）加尾部追加；req[2..5]
// 非触发轮逐条前缀稳定 + 尾部追加（req[4] 是第二次空闲事件：材料已记光、无新
// 修剪点，即「之后重新稳定不回弹」的实证）。全量压缩触发轮的前缀重置豁免由
// TestRuntimePruneSeamFullCompactReset 单独固化。
func TestRuntimePruneSeamAssemblyMonotonicity(t *testing.T) {
	t.Parallel()

	env := runPruneSeamScenario(t)
	if len(env.mdl.requests) != 6 {
		t.Fatalf("expected 6 assembled requests, got %d", len(env.mdl.requests))
	}
	sigs := make([][]seamSig, len(env.mdl.requests))
	for i, req := range env.mdl.requests {
		sigs[i] = seamSignatures(req)
	}

	// 触发轮 req[1]：warmup 原位「图片→已看过注记」替换（content 原样、恰一
	// 个 text 注记块）、warm ok 清 reasoning、look 尾部追加——差异恰为修剪点
	// 集合 + 尾部，无其他改写。
	if len(sigs[1]) != 3 {
		t.Fatalf("req[1] should have 3 messages, got %d", len(sigs[1]))
	}
	if sigs[1][0].role != "user" || sigs[1][0].content != "warmup" || sigs[1][0].blocks != "text:"+seenContentNote+":" {
		t.Fatalf("req[1][0] = %+v, want warmup with image replaced by the seen-note", sigs[1][0])
	}
	if sigs[1][1].role != "assistant" || sigs[1][1].content != "warm ok" || sigs[1][1].reasoning != "" {
		t.Fatalf("req[1][1] = %+v, want warm ok with reasoning cleared only", sigs[1][1])
	}
	if sigs[1][2].content != "look" {
		t.Fatalf("req[1][2] = %+v, want the new turn user message", sigs[1][2])
	}

	// 非触发轮 req[2..5]：前缀稳定 + 尾部追加。
	for _, i := range []int{2, 3, 4, 5} {
		assertSeamPrefixStable(t, sigs[i-1], sigs[i], fmt.Sprintf("req[%d] vs req[%d]", i, i-1))
	}
	// 尾部确为追加非裁剪：工具轮各追加 3 条（assistant 调用 + tool 结果 +
	// 注入图）；req[4] 追加回合 2 终响应 done 与回合 3 的 again；req[5] 追加
	// 回合 3 终响应 final 与回合 4 的 one more。
	if len(sigs[2])-len(sigs[1]) != 3 || len(sigs[3])-len(sigs[2]) != 3 {
		t.Fatalf("tool batch turns should append 3 messages each: %d -> %d -> %d", len(sigs[1]), len(sigs[2]), len(sigs[3]))
	}
	if len(sigs[4])-len(sigs[3]) != 2 || len(sigs[5])-len(sigs[4]) != 2 {
		t.Fatalf("idle no-op turns should append turn messages only: %d -> %d -> %d", len(sigs[3]), len(sigs[4]), len(sigs[5]))
	}
}

// TestRuntimePruneSeamCurrentTurnMaterials 断言 4（preserve_turn）：回合 2
// 结束前（req[2]/req[3] 都在该回合内），回合内的 tool 结果与注入图在组装产物
// 中原样可见——修剪切点不吃进回合内，模型在回合内反复看图/读结果不被截。
func TestRuntimePruneSeamCurrentTurnMaterials(t *testing.T) {
	t.Parallel()

	env := runPruneSeamScenario(t)
	if len(env.mdl.requests) != 6 {
		t.Fatalf("expected 6 assembled requests, got %d", len(env.mdl.requests))
	}
	for i, want := range map[int]string{2: "v1", 3: "v2"} {
		var sawToolResult, sawInjection bool
		for _, m := range env.mdl.requests[i].Messages {
			if m.Role == "tool" && len(m.ToolCalls) > 0 && m.ToolCalls[0].ID == want {
				result := m.ToolCalls[0].Result
				if !strings.Contains(result, "pic.png") || strings.Contains(result, "truncated") {
					t.Fatalf("req[%d]: current-turn tool result was pruned: %q", i, result)
				}
				sawToolResult = true
			}
			if m.Role == "user" && strings.Contains(m.Content, "已注入本条消息") {
				if len(m.ContentBlocks) != 1 || m.ContentBlocks[0].Type != model.ContentBlockImage || m.ContentBlocks[0].Data != env.pngB64 {
					t.Fatalf("req[%d]: current-turn injection image was pruned: %+v", i, m.ContentBlocks)
				}
				sawInjection = true
			}
		}
		if !sawToolResult || !sawInjection {
			t.Fatalf("req[%d] missing current-turn materials: tool=%v injection=%v", i, sawToolResult, sawInjection)
		}
	}
}

// TestRuntimePruneSeamModelToldOfDroppedImage 断言 5（告知语义，票 07）：
// 图被剥后模型可见「已看过」注记。req[0]（触发前）无注记；触发轮 req[1] 起
// warmup 消息原位「图片→注记」替换；之后全部请求（含未再触发修剪的
// req[4]/req[5]）注记恒定出现且内容逐字稳定——每条消息修剪至多一次，触发轮
// 之后组装产物重新稳定不回弹。注记是组装层产物：历史本体（落盘投影）不带注记。
func TestRuntimePruneSeamModelToldOfDroppedImage(t *testing.T) {
	t.Parallel()

	env := runPruneSeamScenario(t)
	if len(env.mdl.requests) != 6 {
		t.Fatalf("expected 6 assembled requests, got %d", len(env.mdl.requests))
	}

	// 前提自检：req[0] 触发前 warmup 只有图块，无「已看过」注记——注记的
	// 出现确由修剪导致。
	for _, m := range env.mdl.requests[0].Messages {
		if m.Role == "user" && m.Content == "warmup" {
			for _, blk := range m.ContentBlocks {
				if blk.Type == model.ContentBlockText && strings.Contains(blk.Text, "已看过") {
					t.Fatalf("req[0] must not carry the seen-note before any decision: %q", blk.Text)
				}
			}
		}
	}

	// 触发轮起：warmup 消息位置恰有一条「已看过」注记，跨请求内容逐字稳定。
	var note string
	for i := 1; i < len(env.mdl.requests); i++ {
		found := false
		for _, m := range env.mdl.requests[i].Messages {
			if m.Role != "user" || m.Content != "warmup" {
				continue
			}
			found = true
			var notes []string
			for _, blk := range m.ContentBlocks {
				if blk.Type == model.ContentBlockText {
					notes = append(notes, blk.Text)
				}
			}
			if len(notes) != 1 || !strings.Contains(notes[0], "已看过") || !strings.Contains(notes[0], "已从上下文移除") {
				t.Fatalf("req[%d]: warmup must carry exactly one seen-note, got %+v", i, notes)
			}
			if note == "" {
				note = notes[0]
			} else if note != notes[0] {
				t.Fatalf("seen-note drifted between requests: %q vs %q", note, notes[0])
			}
		}
		if !found {
			t.Fatalf("req[%d]: warmup message missing from assembled view", i)
		}
	}

	// 注记零泄漏：历史本体（落盘投影）warmup 的图块原样，没有 text 注记块。
	hist, ok := env.rt.SessionHistory(env.sid)
	if !ok {
		t.Fatal("session history missing")
	}
	sawWarmup := false
	for _, m := range hist {
		if m.Role == "user" && m.Content == "warmup" {
			sawWarmup = true
			if len(m.ContentBlocks) != 1 || m.ContentBlocks[0].Type != message.ContentBlockImage || m.ContentBlocks[0].Data != env.pngB64 {
				t.Fatalf("history body must keep the image; seen-note must not leak into the transcript: %+v", m.ContentBlocks)
			}
		}
	}
	if !sawWarmup {
		t.Fatal("warmup message missing from session history")
	}
}

// TestRuntimePruneSeamFullCompactReset 断言 2 的豁免半边：全量压缩触发轮整段
// 前缀重置（历史被摘要替换，不要求前缀稳定），且修剪决策穿透压缩存活——
// warm ok 的 UID 随消息保留进压缩后历史，账本记录继续生效（reasoning 在压缩
// 触发轮的组装产物中仍被滤）。这也是「记账优于改写」的结构性收益：压缩
// Replace 重建历史不会丢失修剪状态。
func TestRuntimePruneSeamFullCompactReset(t *testing.T) {
	t.Parallel()

	root := newClaudeProject(t)
	bigReasoning := strings.Repeat("r", 24000)
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", Content: "warm ok", ReasoningContent: bigReasoning}},
		{Message: model.Message{Role: "assistant", Content: "<summary>earlier work summary</summary>"}}, // 压缩摘要调用槽
		{Message: model.Message{Role: "assistant", Content: "done"}},
	}}
	rt, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       mdl,
		TokenLimit:  30000,
		AutoCompact: CompactConfig{Enabled: true, Threshold: 0.01, PreserveCount: 2, IdlePruneGap: time.Microsecond},
		Sandbox:     SandboxOptions{AllowedPaths: []string{root}, Root: root, NetworkAllow: []string{"localhost"}},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	const sid = "s-seam-compact"
	if _, err := rt.Run(context.Background(), Request{SessionID: sid, Prompt: "warmup"}); err != nil {
		t.Fatalf("warmup run: %v", err)
	}
	time.Sleep(5 * time.Millisecond)
	if _, err := rt.Run(context.Background(), Request{SessionID: sid, Prompt: "again"}); err != nil {
		t.Fatalf("run: %v", err)
	}

	// requests = [回合1 组装, 压缩摘要调用, 回合2 组装（压缩触发轮）]。
	if len(mdl.requests) != 3 {
		t.Fatalf("expected 3 model requests (turn1 + compact + turn2), got %d", len(mdl.requests))
	}
	compactReq := mdl.requests[1]
	if n := len(compactReq.Messages); n == 0 || !strings.HasPrefix(compactReq.Messages[n-1].Content, "Compress the above") {
		t.Fatalf("requests[1] must be the compact summary call, got %d messages", n)
	}
	assembled := mdl.requests[2].Messages
	if len(assembled) < 3 {
		t.Fatalf("compact-triggered assembly too short: %d", len(assembled))
	}
	if assembled[0].Role != "assistant" || !strings.HasPrefix(assembled[0].Content, compactSummaryWrapper) {
		t.Fatalf("compact-triggered turn must start with the summary message (prefix reset exempt), got %+v", assembled[0])
	}
	if assembled[1].Role != "assistant" || assembled[1].Content != "warm ok" || assembled[1].ReasoningContent != "" {
		t.Fatalf("prune decision must survive full compaction via UID ledger: %+v", assembled[1])
	}
}
