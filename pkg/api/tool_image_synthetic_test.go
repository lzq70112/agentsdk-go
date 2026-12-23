package api

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// TestAppendImageInjectionMarksSyntheticWithoutType 固化 tool_image 注入的
// 合成标记契约：注入消息必须带 api.synthetic=true（微压缩按 isSyntheticMessage
// 整条豁免，回合内工作材料不误伤；isRealUserMessage 不再把它误判为回合
// 起点），且不带 api.synthetic_type（pruneSyntheticInjections 按 type 计数，
// 无类型即不参与——历史图片通知不删）。appendImageInjection 直连
// history.Append 绕过 Inject 路由的强制补标，必须自带该标记。
func TestAppendImageInjectionMarksSyntheticWithoutType(t *testing.T) {
	t.Parallel()

	hist := message.NewHistory()
	ex := &runtimeToolExecutor{history: hist}
	ex.appendImageInjection(
		model.ToolCall{ID: "t1", Name: "view_image"},
		&tool.CallResult{Result: &tool.ToolResult{
			Success: true,
			Output:  "image ready",
			Images:  []tool.ImageArtifact{{Data: "imgdata", MediaType: "image/png"}},
		}})

	msgs := hist.All()
	if len(msgs) != 1 {
		t.Fatalf("expected exactly 1 injection message, got %d", len(msgs))
	}
	m := msgs[0]
	if m.Role != "user" || m.Metadata["kind"] != "tool_image" {
		t.Fatalf("injection shape wrong: role=%s metadata=%v", m.Role, m.Metadata)
	}
	if _, has := m.Metadata[metadataTimestamp]; !has {
		t.Fatalf("injection must keep its timestamp: %v", m.Metadata)
	}
	if m.Metadata["tool"] != "view_image" {
		t.Fatalf("injection must keep tool metadata: %v", m.Metadata)
	}
	if m.Metadata[metadataSynthetic] != true {
		t.Fatalf("tool_image injection must carry %s=true, got %v", metadataSynthetic, m.Metadata)
	}
	if _, has := m.Metadata[metadataSyntheticKey]; has {
		t.Fatalf("tool_image injection must NOT carry %s (untyped synthetic never pruned)", metadataSyntheticKey)
	}
	if !isSyntheticMessage(m) {
		t.Fatal("isSyntheticMessage must recognize the injection (micro-compact exemption)")
	}
	if isRealUserMessage(m) {
		t.Fatal("isRealUserMessage must not misjudge the in-turn injection as a turn start")
	}
}

// TestPruneSyntheticInjectionsKeepsUntypedToolImageInjections 固化裁剪豁免：
// 无 synthetic_type 的合成消息不参与 pruneSyntheticInjections 计数——
// tool_image 注入按此形态落史后，历史「查看了图片」通知永不因同类新注入
// 被批量删除；带类型的注入照常裁到上限。
func TestPruneSyntheticInjectionsKeepsUntypedToolImageInjections(t *testing.T) {
	t.Parallel()

	hist := message.NewHistory()
	hist.Append(message.Message{Role: "user", Content: "u0"})
	for i := 0; i < 8; i++ {
		hist.Append(message.Message{
			Role:     "user",
			Content:  fmt.Sprintf("[system] 工具 view_image 返回的 1 张图片已注入本条消息 #%d", i),
			Metadata: map[string]any{metadataSynthetic: true, "kind": "tool_image"},
		})
	}
	for i := 0; i < 8; i++ {
		hist.Append(syntheticTyped("subagent_result", fmt.Sprintf("result-%d", i)))
	}

	pruneSyntheticInjections(hist)

	msgs := hist.All()
	// 8 条无类型 tool_image 注入全保留，8 条带类型 subagent_result 裁到 6。
	if len(msgs) != 1+8+maxSyntheticPerType {
		t.Fatalf("expected %d messages after prune, got %d", 1+8+maxSyntheticPerType, len(msgs))
	}
	for i := 1; i <= 8; i++ {
		if !isSyntheticMessage(msgs[i]) || msgs[i].Metadata["kind"] != "tool_image" {
			t.Fatalf("untyped tool_image injection %d must survive prune: %+v", i-1, msgs[i])
		}
	}
	if msgs[9].Content != "result-2" || msgs[len(msgs)-1].Content != "result-7" {
		t.Fatalf("typed injections must still be capped to newest %d: %+v..%+v", maxSyntheticPerType, msgs[9], msgs[len(msgs)-1])
	}
}

// TestRunLoopToolImageInjectionSurvivesMicroCompact Runtime 级固化根因修复：
// 同一回合内多次 view_image 后微压缩触发，切点必须落在真实 user 回合起点
// （注入消息带 api.synthetic 后不再误判为回合锚），回合内全部注入的图片块
// 原样保留、同回合 tool 结果不被截；同时回合外的旧材料照常被修剪（微压缩
// 确实动作了，而非没有触发）。
func TestRunLoopToolImageInjectionSurvivesMicroCompact(t *testing.T) {
	t.Parallel()

	root := newClaudeProject(t)
	png := injectionTestPNG(t, 6, 4)
	if err := os.WriteFile(filepath.Join(root, "pic.png"), png, 0o644); err != nil {
		t.Fatal(err)
	}
	b64 := base64.StdEncoding.EncodeToString(png)
	mdl := &stubModel{responses: []*model.Response{
		// 回合 1：铺垫旧历史（带 ReasoningContent，微压缩可修剪）。
		{Message: model.Message{Role: "assistant", Content: "warm ok", ReasoningContent: "private chain of thought"}},
		// 回合 2：两轮各一次 view_image，注入堆进同一回合，第二次注入落盘后
		// 下一轮模型调用前触发微压缩（每轮单调用，避开 hookRecorder 的存量
		// 并发 race——该 race 在 PreToolUse 记录路径，与本票无关）。
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{
			{ID: "v1", Name: "view_image", Arguments: map[string]any{"path": "pic.png"}},
		}}},
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{
			{ID: "v2", Name: "view_image", Arguments: map[string]any{"path": "pic.png"}},
		}}},
		{Message: model.Message{Role: "assistant", Content: "done"}},
	}}
	rt, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       mdl,
		AutoCompact: CompactConfig{Enabled: true, Threshold: 0.99, PreserveCount: 2, MicroPreserveCount: 2},
		Sandbox:     SandboxOptions{AllowedPaths: []string{root}, Root: root, NetworkAllow: []string{"localhost"}},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if _, err := rt.Run(context.Background(), Request{SessionID: "s-micro-img", Prompt: "warmup", ToolWhitelist: []string{"view_image"}}); err != nil {
		t.Fatalf("warmup run: %v", err)
	}
	if _, err := rt.Run(context.Background(), Request{SessionID: "s-micro-img", Prompt: "look", ToolWhitelist: []string{"view_image"}}); err != nil {
		t.Fatalf("run: %v", err)
	}
	hist, ok := rt.SessionHistory("s-micro-img")
	if !ok {
		t.Fatal("session history missing")
	}

	var injections []message.Message
	for _, m := range hist {
		if m.Metadata["kind"] == "tool_image" {
			injections = append(injections, m)
		}
	}
	if len(injections) != 2 {
		t.Fatalf("expected 2 tool_image injections in current turn, got %d", len(injections))
	}
	for i, m := range injections {
		if m.Metadata[metadataSynthetic] != true {
			t.Fatalf("injection %d must carry %s=true, metadata=%v", i, metadataSynthetic, m.Metadata)
		}
		if _, has := m.Metadata[metadataSyntheticKey]; has {
			t.Fatalf("injection %d must not carry %s", i, metadataSyntheticKey)
		}
		if isRealUserMessage(m) {
			t.Fatalf("injection %d misjudged as real user message (turn anchor drifted)", i)
		}
		if len(m.ContentBlocks) != 1 || m.ContentBlocks[0].Type != message.ContentBlockImage || m.ContentBlocks[0].Data != b64 {
			t.Fatalf("injection %d image block pruned or mismatched: %+v", i, m.ContentBlocks)
		}
	}
	// 微压缩确实动作了：回合 1 的 ReasoningContent 被清。
	for _, m := range hist {
		if m.Role == "assistant" && m.Content == "warm ok" && m.ReasoningContent != "" {
			t.Fatalf("micro-compaction did not run: warm-up reasoning survived: %q", m.ReasoningContent)
		}
	}
	// 当前回合的 tool 结果不被截断（切点没有吃进回合内）。
	for _, m := range hist {
		if m.Role != "tool" {
			continue
		}
		if !strings.Contains(m.ToolCalls[0].Result, "pic.png") || strings.Contains(m.ToolCalls[0].Result, "truncated") {
			t.Fatalf("current-turn tool result was pruned: %q", m.ToolCalls[0].Result)
		}
	}
}
