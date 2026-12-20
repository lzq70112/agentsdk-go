package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
	toolbuiltin "github.com/lzq70112/agentsdk-go/pkg/tool/builtin"
)

type deferredFooTool struct {
	calls int
}

func (t *deferredFooTool) Name() string             { return "foo" }
func (t *deferredFooTool) Description() string      { return "foo capability" }
func (t *deferredFooTool) Schema() *tool.JSONSchema { return &tool.JSONSchema{Type: "object"} }
func (t *deferredFooTool) ShouldDefer() bool        { return true }
func (t *deferredFooTool) Execute(context.Context, map[string]any) (*tool.ToolResult, error) {
	t.calls++
	return &tool.ToolResult{Success: true, Output: "foo"}, nil
}

// TestAvailableToolsForSessionExcludesDeferredAlways 锁定 KV cache 契约①：
// deferred 工具无论激活与否都不进 tools 数组——tools 一旦确定逐回合字节稳定，
// 激活的定义改经 history 末尾注入。若有人改回「激活后放行进下发」，本测试挂。
func TestAvailableToolsForSessionExcludesDeferredAlways(t *testing.T) {
	t.Parallel()

	reg := tool.NewRegistry()
	foo := &deferredFooTool{}
	if err := reg.Register(foo); err != nil {
		t.Fatalf("register foo: %v", err)
	}
	if err := reg.Register(toolbuiltin.NewToolSearchTool([]tool.Tool{foo})); err != nil {
		t.Fatalf("register search: %v", err)
	}

	state := newDeferredToolState(reg)
	initial := availableToolsForSession(reg, nil, state)
	if len(initial) != 1 || canonicalToolName(initial[0].Name) != canonicalToolName(toolbuiltin.ToolSearchName) {
		t.Fatalf("unexpected initial tools: %+v", initial)
	}

	state.activate("sess", []string{"foo"})
	after := availableToolsForSession(reg, nil, state)
	if len(after) != 1 || canonicalToolName(after[0].Name) != canonicalToolName(toolbuiltin.ToolSearchName) {
		t.Fatalf("activated deferred tool leaked into dispatch: %+v", after)
	}
}

// TestRuntimeToolSearchActivatesDeferredToolsForLaterTurns 锁定端到端激活链：
// ToolSearch 返回匹配元数据并激活 → 当回合即可执行（执行入口走注册表，与
// 下发解耦）→ 激活不改变 tools 数组 → 定义经 history 末尾追加注入。
func TestRuntimeToolSearchActivatesDeferredToolsForLaterTurns(t *testing.T) {
	t.Parallel()

	root := newClaudeProject(t)
	foo := &deferredFooTool{}
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID:        "tool_1",
			Name:      toolbuiltin.ToolSearchName,
			Arguments: map[string]any{"query": "foo"},
		}}}},
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID:        "tool_2",
			Name:      "foo",
			Arguments: map[string]any{},
		}}}},
		{Message: model.Message{Role: "assistant", Content: "done"}},
	}}

	rt, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       mdl,
		Tools:       []tool.Tool{foo},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	resp, err := rt.Run(context.Background(), Request{Prompt: "find foo"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if resp == nil || resp.Result == nil || resp.Result.Output != "done" {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if foo.calls != 1 {
		t.Fatalf("expected deferred tool execution, got %d", foo.calls)
	}
	if len(mdl.requests) != 3 {
		t.Fatalf("expected 3 model requests, got %d", len(mdl.requests))
	}
	if hasToolDef(mdl.requests[0], toolbuiltin.ToolSearchName) == false {
		t.Fatalf("ToolSearch missing from first request: %+v", mdl.requests[0].Tools)
	}
	if hasToolDef(mdl.requests[0], "foo") {
		t.Fatalf("deferred tool leaked into first request: %+v", mdl.requests[0].Tools)
	}
	// 激活后 tools 数组仍不含 foo：定义经消息流注入，下发面字节稳定。
	if hasToolDef(mdl.requests[1], "foo") {
		t.Fatalf("activated deferred tool must not join tools array: %+v", mdl.requests[1].Tools)
	}
	// system prompt 的 deferred 清单段是静态全量（name: description 行），
	// 与激活状态无关。
	if want := "<available-deferred-tools>\nfoo: foo capability\n</available-deferred-tools>"; mdl.requests[0].System == "" || !contains(mdl.requests[0].System, want) {
		t.Fatalf("missing deferred tool section: %q", mdl.requests[0].System)
	}
	if mdl.requests[1].System != mdl.requests[0].System {
		t.Fatalf("system prompt changed across activation:\nfirst=%q\nsecond=%q", mdl.requests[0].System, mdl.requests[1].System)
	}
	// 激活定义经 history 末尾追加注入：第二个请求的消息历史含激活消息。
	if !historyContainsActivation(mdl.requests[1].Messages, "foo") {
		t.Fatalf("activated tool definition not injected into message history: %+v", mdl.requests[1].Messages)
	}
}

// TestDeferredActivationKeepsToolsArrayStable 锁定 KV cache 契约①：同会话
// 连续回合 tools 数组逐字节一致（激活前后 diff=0）。
func TestDeferredActivationKeepsToolsArrayStable(t *testing.T) {
	t.Parallel()

	root := newClaudeProject(t)
	foo := &deferredFooTool{}
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID:        "tool_1",
			Name:      toolbuiltin.ToolSearchName,
			Arguments: map[string]any{"query": "foo"},
		}}}},
		{Message: model.Message{Role: "assistant", Content: "done"}},
	}}

	rt, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       mdl,
		Tools:       []tool.Tool{foo},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if _, err := rt.Run(context.Background(), Request{Prompt: "find foo"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(mdl.requests) < 2 {
		t.Fatalf("expected 2 model requests, got %d", len(mdl.requests))
	}
	before, err := json.Marshal(mdl.requests[0].Tools)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	after, err := json.Marshal(mdl.requests[1].Tools)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(before) != string(after) {
		t.Fatalf("tools array changed across activation:\nbefore=%s\nafter=%s", before, after)
	}
}

// TestDeferredActivationAppendsDefinitionAtHistoryTail 锁定 KV cache 契约②：
// 激活注入只追加 history 末尾（不改写既有消息），且尾条消息携带完整工具定义。
func TestDeferredActivationAppendsDefinitionAtHistoryTail(t *testing.T) {
	t.Parallel()

	root := newClaudeProject(t)
	foo := &deferredFooTool{}
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID:        "tool_1",
			Name:      toolbuiltin.ToolSearchName,
			Arguments: map[string]any{"query": "foo"},
		}}}},
		{Message: model.Message{Role: "assistant", Content: "done"}},
	}}

	rt, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       mdl,
		Tools:       []tool.Tool{foo},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if _, err := rt.Run(context.Background(), Request{Prompt: "find foo"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(mdl.requests) < 2 {
		t.Fatalf("expected 2 model requests, got %d", len(mdl.requests))
	}
	first := mdl.requests[0].Messages
	second := mdl.requests[1].Messages
	if len(second) <= len(first) {
		t.Fatalf("expected history to grow, first=%d second=%d", len(first), len(second))
	}
	// 不改写既有消息：前缀逐字节一致。
	for i := range first {
		a, errA := json.Marshal(first[i])
		b, errB := json.Marshal(second[i])
		if errA != nil || errB != nil || string(a) != string(b) {
			t.Fatalf("history message %d rewritten across activation", i)
		}
	}
	// 尾部新增区含激活消息（定义 JSON）。
	if !historyContainsActivation(second, "foo") {
		t.Fatalf("activation message missing from appended tail: %+v", second[len(first):])
	}
}

// historyContainsActivation 检查消息序列中是否存在含激活标记且引用 name 的
// user 消息。
func historyContainsActivation(msgs []model.Message, name string) bool {
	for _, msg := range msgs {
		if msg.Role != "user" || !contains(msg.Content, deferredActivationTag) {
			continue
		}
		if contains(msg.Content, `"name":"`+name+`"`) || contains(msg.Content, `"name": "`+name+`"`) {
			return true
		}
	}
	return false
}

// TestDeferredActivationMonotonicAndDeduped 锁定激活集合单调只增契约：同一
// 会话重复搜索同名工具，激活消息只注入一次（幂等去重），且没有任何撤销路径
// 会把定义从会话中移除。
func TestDeferredActivationMonotonicAndDeduped(t *testing.T) {
	t.Parallel()

	root := newClaudeProject(t)
	foo := &deferredFooTool{}
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID:        "tool_1",
			Name:      toolbuiltin.ToolSearchName,
			Arguments: map[string]any{"query": "foo"},
		}}}},
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID:        "tool_2",
			Name:      toolbuiltin.ToolSearchName,
			Arguments: map[string]any{"query": "foo"},
		}}}},
		{Message: model.Message{Role: "assistant", Content: "done"}},
	}}

	rt, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       mdl,
		Tools:       []tool.Tool{foo},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if _, err := rt.Run(context.Background(), Request{Prompt: "find foo"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(mdl.requests) != 3 {
		t.Fatalf("expected 3 model requests, got %d", len(mdl.requests))
	}
	count := 0
	for _, msg := range mdl.requests[2].Messages {
		if contains(msg.Content, deferredActivationTag) {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected exactly 1 activation message, got %d", count)
	}
}

// TestDeferredToolStateActivateIdempotent 在状态层锁定 activate 语义：幂等
// （重复激活返回空）、未知工具名忽略、无会话 ID 忽略——单调只增，无撤销。
func TestDeferredToolStateActivateIdempotent(t *testing.T) {
	t.Parallel()

	reg := tool.NewRegistry()
	foo := &deferredFooTool{}
	if err := reg.Register(foo); err != nil {
		t.Fatalf("register foo: %v", err)
	}
	state := newDeferredToolState(reg)

	if got := state.activate("sess", []string{"foo", "unknown", " "}); len(got) != 1 {
		t.Fatalf("expected only known tool activated, got %+v", got)
	}
	if got := state.activate("sess", []string{"foo"}); len(got) != 0 {
		t.Fatalf("expected idempotent re-activation to yield nothing, got %+v", got)
	}
	if got := state.activate("", []string{"foo"}); len(got) != 0 {
		t.Fatalf("expected empty session to be ignored, got %+v", got)
	}
}

// TestToolSearchActivatesByExactNames 锁定 ToolSearch 的 names 参数：精确按
// 名激活（不受 description 模糊匹配影响），未知名忽略。
func TestToolSearchActivatesByExactNames(t *testing.T) {
	t.Parallel()

	bar := &deferredFooTool{}
	search := toolbuiltin.NewToolSearchTool([]tool.Tool{bar})
	result, err := search.Execute(context.Background(), map[string]any{
		"query": "zzz-no-match",
		"names": []any{"foo", "nope"},
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	data, ok := result.Data.(map[string]any)
	if !ok {
		t.Fatalf("unexpected data: %+v", result.Data)
	}
	activated, _ := data["activated"].([]string)
	if len(activated) != 1 || activated[0] != "foo" {
		t.Fatalf("expected exact-name activation of foo, got %+v", activated)
	}
}

// TestNoDeferredToolsKeepsLegacyBehavior 回归锁定：无任何工具标记 deferred 时
// 行为与旧版完全一致——不附加 tool_search、全部工具全量下发、system prompt
// 无 deferred 清单段、无激活注入。
func TestNoDeferredToolsKeepsLegacyBehavior(t *testing.T) {
	t.Parallel()

	root := newClaudeProject(t)
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID:        "tool_1",
			Name:      "echo",
			Arguments: map[string]any{"text": "hi"},
		}}}},
		{Message: model.Message{Role: "assistant", Content: "done"}},
	}}

	rt, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       mdl,
		Tools:       []tool.Tool{&echoTool{}},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if _, err := rt.Run(context.Background(), Request{Prompt: "use echo"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(mdl.requests) == 0 {
		t.Fatal("expected model request")
	}
	req := mdl.requests[0]
	if hasToolDef(req, toolbuiltin.ToolSearchName) {
		t.Fatalf("tool_search must not be added without deferred tools: %+v", req.Tools)
	}
	if !hasToolDef(req, "echo") {
		t.Fatalf("regular tool must be dispatched: %+v", req.Tools)
	}
	if contains(req.System, "<available-deferred-tools>") {
		t.Fatalf("deferred section must be absent without deferred tools: %q", req.System)
	}
	for _, msg := range req.Messages {
		if contains(msg.Content, deferredActivationTag) {
			t.Fatalf("activation injection must be absent without deferred tools")
		}
	}
}

// TestDisableDeferredToolsOption 锁定宿主开关：DisableDeferredTools=true 时
// 即使工具标记了 deferred 也退回全量下发（不附加 tool_search、无激活注入），
// 宿主可整体关闭该机制。
func TestDisableDeferredToolsOption(t *testing.T) {
	t.Parallel()

	root := newClaudeProject(t)
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID:        "tool_1",
			Name:      "foo",
			Arguments: map[string]any{},
		}}}},
		{Message: model.Message{Role: "assistant", Content: "done"}},
	}}

	rt, err := New(context.Background(), Options{
		ProjectRoot:          root,
		Model:                mdl,
		Tools:                []tool.Tool{&deferredFooTool{}},
		DisableDeferredTools: true,
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if _, err := rt.Run(context.Background(), Request{Prompt: "use foo"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(mdl.requests) == 0 {
		t.Fatal("expected model request")
	}
	req := mdl.requests[0]
	if hasToolDef(req, toolbuiltin.ToolSearchName) {
		t.Fatalf("tool_search must not be added when disabled: %+v", req.Tools)
	}
	if !hasToolDef(req, "foo") {
		t.Fatalf("deferred tool must be dispatched when disabled: %+v", req.Tools)
	}
	if contains(req.System, "<available-deferred-tools>") {
		t.Fatalf("deferred section must be absent when disabled: %q", req.System)
	}
}

// TestDeferredActivationSurvivesRestart 锁定激活状态随会话历史的持久化语义：
// 重启（新 Runtime + HistoryLoader 重放历史）后激活消息保留在消息流中、重复
// 搜索不重复注入（重放推导重建去重集合）、tools 数组与重启前字节一致。
func TestDeferredActivationSurvivesRestart(t *testing.T) {
	t.Parallel()

	root := newClaudeProject(t)
	foo := &deferredFooTool{}
	mdl1 := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID:        "tool_1",
			Name:      toolbuiltin.ToolSearchName,
			Arguments: map[string]any{"query": "foo"},
		}}}},
		{Message: model.Message{Role: "assistant", Content: "done"}},
	}}

	rt1, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       mdl1,
		Tools:       []tool.Tool{foo},
	})
	if err != nil {
		t.Fatalf("runtime1: %v", err)
	}
	t.Cleanup(func() { _ = rt1.Close() })
	if _, err := rt1.Run(context.Background(), Request{Prompt: "find foo", SessionID: "persist-1"}); err != nil {
		t.Fatalf("run1: %v", err)
	}
	if len(mdl1.requests) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(mdl1.requests))
	}
	replayed := convertModelMessages(mdl1.requests[1].Messages)

	// 重启：新 Runtime，HistoryLoader 注入上一会话的持久化历史。
	mdl2 := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID:        "tool_2",
			Name:      toolbuiltin.ToolSearchName,
			Arguments: map[string]any{"query": "foo"},
		}}}},
		{Message: model.Message{Role: "assistant", Content: "done again"}},
	}}
	rt2, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       mdl2,
		Tools:       []tool.Tool{&deferredFooTool{}},
		HistoryLoader: func(string) ([]message.Message, error) {
			return replayed, nil
		},
	})
	if err != nil {
		t.Fatalf("runtime2: %v", err)
	}
	t.Cleanup(func() { _ = rt2.Close() })
	if _, err := rt2.Run(context.Background(), Request{Prompt: "search again", SessionID: "persist-1"}); err != nil {
		t.Fatalf("run2: %v", err)
	}
	if len(mdl2.requests) < 2 {
		t.Fatalf("expected 2 requests after restart, got %d", len(mdl2.requests))
	}
	// 重放历史中的激活消息保留：续跑首个请求的消息流已含 foo 定义。
	if !historyContainsActivation(mdl2.requests[0].Messages, "foo") {
		t.Fatalf("activation message lost after restart")
	}
	// tools 数组与重启前字节一致（同注册表、恒不下发 deferred）。
	before, err := json.Marshal(mdl1.requests[1].Tools)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	after, err := json.Marshal(mdl2.requests[0].Tools)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(before) != string(after) {
		t.Fatalf("tools array changed across restart:\nbefore=%s\nafter=%s", before, after)
	}
	// 重放推导生效：重启后重复搜索同一工具不再追加激活消息（去重集合已重建）。
	count := 0
	for _, msg := range mdl2.requests[1].Messages {
		if contains(msg.Content, deferredActivationTag) {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected exactly 1 activation message after re-search post restart, got %d", count)
	}
}

// convertModelMessages 把 stubModel 记录的模型请求消息转回存储层消息形态
// （测试里模拟宿主持久化层重放，只需 Role/Content 语义字段）。
func convertModelMessages(msgs []model.Message) []message.Message {
	out := make([]message.Message, 0, len(msgs))
	for _, msg := range msgs {
		out = append(out, message.Message{Role: msg.Role, Content: msg.Content})
	}
	return out
}

// TestDeferredActivationReinjectedAfterHistoryRewrite 锁定：历史被改写移除
// 激活消息后（CancelSession 回滚 / compaction 裁剪共用 history.Replace），
// 同进程新一轮 Run 中重复 ToolSearch 必须重新注入激活消息——内存激活集合
// 每轮 Run 以权威历史投影重建，而非只增不减（否则定义在会话内不可再生，
// 只能靠重启自愈）。Replace 以本测试直接裁剪模拟，与两处生产路径语义一致。
func TestDeferredActivationReinjectedAfterHistoryRewrite(t *testing.T) {
	t.Parallel()

	root := newClaudeProject(t)
	foo := &deferredFooTool{}
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID:        "tool_1",
			Name:      toolbuiltin.ToolSearchName,
			Arguments: map[string]any{"query": "foo"},
		}}}},
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID:        "tool_1b",
			Name:      "foo",
			Arguments: map[string]any{},
		}}}},
		{Message: model.Message{Role: "assistant", Content: "done"}},
		// Run#2：重复搜索同一工具（验证重新注入）。
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID:        "tool_2",
			Name:      toolbuiltin.ToolSearchName,
			Arguments: map[string]any{"query": "foo"},
		}}}},
		{Message: model.Message{Role: "assistant", Content: "done again"}},
	}}

	rt, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       mdl,
		Tools:       []tool.Tool{foo},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	// Run#1：激活 foo，激活消息已注入历史。
	if _, err := rt.Run(context.Background(), Request{Prompt: "find foo", SessionID: "rewrite-1"}); err != nil {
		t.Fatalf("run1: %v", err)
	}
	if len(mdl.requests) == 0 {
		t.Fatal("run1: no model request recorded")
	}
	if foo.calls != 1 {
		t.Fatalf("expected one foo execution in run1, got %d", foo.calls)
	}

	// 模拟历史改写（compaction 裁剪 / 取消回滚）：Replace 为不含激活消息的
	// 快照——与 agent.go CancelSession、compact.go 的 hist.Replace 同语义。
	hist, err := rt.histories.Get("rewrite-1")
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	var trimmed []message.Message
	for _, msg := range hist.All() {
		if contains(msg.Content, deferredActivationTag) {
			continue
		}
		trimmed = append(trimmed, msg)
	}
	if len(trimmed) < 2 {
		t.Fatalf("unexpected trimmed history: %+v", trimmed)
	}
	hist.Replace(trimmed)

	// Run#2：重复搜索同名工具——投影重建后集合为空，必须重新注入。
	if _, err := rt.Run(context.Background(), Request{Prompt: "find foo again", SessionID: "rewrite-1"}); err != nil {
		t.Fatalf("run2: %v", err)
	}
	if len(mdl.requests) != 5 {
		t.Fatalf("expected 5 model requests, got %d", len(mdl.requests))
	}
	count := 0
	for _, msg := range mdl.requests[4].Messages {
		if contains(msg.Content, deferredActivationTag) {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected activation message to be reinjected after history rewrite, got %d", count)
	}
	if foo.calls != 1 {
		t.Fatalf("expected single foo execution across runs, got %d", foo.calls)
	}
}

func hasToolDef(req model.Request, name string) bool {
	for _, def := range req.Tools {
		if canonicalToolName(def.Name) == canonicalToolName(name) {
			return true
		}
	}
	return false
}

func contains(s, sub string) bool {
	return strings.Contains(s, sub)
}
