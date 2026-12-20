package api

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/model"
)

func TestParseMemorySelectorResponse(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []string
	}{
		{"plain json", `{"selected_memories": ["a.md", "b.md"]}`, []string{"a.md", "b.md"}},
		{"fenced json", "```json\n{\"selected_memories\": [\"a.md\"]}\n```", []string{"a.md"}},
		{"prose around json", "Sure! {\"selected_memories\":[\"x.md\"]} hope that helps", []string{"x.md"}},
		{"empty list", `{"selected_memories": []}`, nil},
		{"garbage", "I cannot help with that", nil},
		{"broken json", `{"selected_memories": ["a.md"`, nil},
		{"blank names dropped", `{"selected_memories": ["", "a.md", "  "]}`, []string{"a.md"}},
		{"capped at five", `{"selected_memories": ["1.md","2.md","3.md","4.md","5.md","6.md","7.md"]}`,
			[]string{"1.md", "2.md", "3.md", "4.md", "5.md"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseMemorySelectorResponse(tt.in)
			if strings.Join(got, ",") != strings.Join(tt.want, ",") {
				t.Fatalf("parse = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCollectRecentToolNames(t *testing.T) {
	msgs := []message.Message{
		{Role: "user", Content: "hi"},
		{Role: "assistant", ToolCalls: []message.ToolCall{{Name: "read"}, {Name: "grep"}}},
		{Role: "tool", ToolCalls: []message.ToolCall{{Name: "grep"}}},
		{Role: "assistant", ToolCalls: []message.ToolCall{{Name: "write"}}},
		{Role: "assistant", Content: "done"},
	}
	got := collectRecentToolNames(msgs, 8)
	want := []string{"write", "grep", "read"} // 倒序、去重（tool 消息的 grep 不重复计）
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("recent tools = %v, want %v", got, want)
	}

	limited := collectRecentToolNames(msgs, 1)
	if len(limited) != 1 || limited[0] != "write" {
		t.Fatalf("limit=1 should keep only newest, got %v", limited)
	}
	if got := collectRecentToolNames(nil, 8); got != nil {
		t.Fatalf("empty history should give nil, got %v", got)
	}
	if got := memoryRecentToolsSection(nil); got != "" {
		t.Fatalf("no tools must render empty section, got %q", got)
	}
	if got := memoryRecentToolsSection([]string{"read", "glob"}); got != "\n\nRecently used tools: read, glob" {
		t.Fatalf("tools section = %q", got)
	}
}

func TestLLMSelectorSelectsByFilename(t *testing.T) {
	candidates := []memoryHeader{
		{Filename: "a.md", Path: "/mem/a.md"},
		{Filename: "b.md", Path: "/mem/b.md"},
		{Filename: "c.md", Path: "/mem/c.md"},
	}
	stub := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", Content: `{"selected_memories": ["b.md", "missing.md", "b.md"]}`}},
	}}
	got := (&llmSelector{complete: stub.Complete}).SelectMemory(context.Background(), "q", candidates, "")
	if len(got) != 1 || got[0].Filename != "b.md" {
		t.Fatalf("selected = %v, want only b.md (miss ignored, dup dropped)", got)
	}
	if len(stub.requests) != 1 {
		t.Fatalf("selector must make exactly one Complete call, got %d", len(stub.requests))
	}
}

func TestLLMSelectorUserMessageFormat(t *testing.T) {
	candidates := []memoryHeader{
		{Filename: "a.md", Type: "user", Description: "用户角色", ModTime: time.Now(), Path: "/mem/a.md"},
	}
	stub := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", Content: `{"selected_memories": []}`}},
	}}
	(&llmSelector{complete: stub.Complete}).SelectMemory(context.Background(), "帮我改部署脚本", candidates, "\n\nRecently used tools: read")
	req := stub.requests[0]
	if req.System != memorySelectRelevantPrompt {
		t.Fatal("selector request must embed select_relevant prompt as system")
	}
	if len(req.Messages) != 1 || req.Messages[0].Role != "user" {
		t.Fatalf("selector must send single user message, got %+v", req.Messages)
	}
	content := req.Messages[0].Content
	for _, fragment := range []string{
		"Query:\n帮我改部署脚本\n",
		"Available memories:\n- [user] a.md (",
		"): 用户角色",
		"\n\nRecently used tools: read",
	} {
		if !strings.Contains(content, fragment) {
			t.Fatalf("selector user message missing %q:\n%s", fragment, content)
		}
	}
}

func TestLLMSelectorFailureSilent(t *testing.T) {
	candidates := []memoryHeader{{Filename: "a.md", Path: "/mem/a.md"}}
	t.Run("garbage response", func(t *testing.T) {
		stub := &stubModel{responses: []*model.Response{
			{Message: model.Message{Role: "assistant", Content: "no memory seems relevant"}},
		}}
		got := (&llmSelector{complete: stub.Complete}).SelectMemory(context.Background(), "q", candidates, "")
		if got != nil {
			t.Fatalf("garbage response must return nil, got %v", got)
		}
	})
	t.Run("complete error", func(t *testing.T) {
		stub := &stubModel{err: errors.New("model down")}
		got := (&llmSelector{complete: stub.Complete}).SelectMemory(context.Background(), "q", candidates, "")
		if got != nil {
			t.Fatalf("complete error must return nil, got %v", got)
		}
	})
}

func TestNewMemoryRuntimeSelectorWiring(t *testing.T) {
	dir := t.TempDir()
	t.Run("pool tier present uses llm selector", func(t *testing.T) {
		opts := Options{
			// 生产路径经 withDefaults 已填 SelectorTier=ModelTierLow；此处直调
			// newMemoryRuntime，需显式给定以对齐生产取值。
			Memory:    &MemoryOptions{Dir: dir, SelectorTier: ModelTierLow},
			ModelPool: map[ModelTier]model.Model{ModelTierLow: &stubModel{}},
		}
		rt := newMemoryRuntime(opts, dir)
		if rt == nil {
			t.Fatal("runtime must build")
		}
		if _, ok := rt.selector.(*llmSelector); !ok {
			t.Fatalf("pool tier must wire llmSelector, got %T", rt.selector)
		}
	})
	t.Run("no pool keeps keyword selector", func(t *testing.T) {
		opts := Options{Memory: &MemoryOptions{Dir: dir}}
		rt := newMemoryRuntime(opts, dir)
		if rt == nil {
			t.Fatal("runtime must build")
		}
		if _, ok := rt.selector.(keywordSelector); !ok {
			t.Fatalf("no pool must keep keywordSelector, got %T", rt.selector)
		}
	})
}

func TestLLMRecallAsyncReadyConsumed(t *testing.T) {
	memDir := memoryRecallFixture(t)
	rt := &Runtime{memory: newTestMemoryRuntime(memDir)}
	rt.memory.selector = &llmSelector{complete: (&stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", Content: `{"selected_memories": ["user_role.md"]}`}},
	}}).Complete}
	rt.memory.ctx, rt.memory.cancel = context.WithCancel(context.Background())
	t.Cleanup(rt.memory.cancel)

	prep := preparedRun{
		ctx:        context.Background(),
		prompt:     "请讲讲用户角色与协作偏好",
		history:    message.NewHistory(),
		normalized: Request{SessionID: "s", RequestID: "r1"},
	}
	rt.beginMemoryRecall(&prep)
	rt.memory.wg.Wait() // 预取 goroutine 完成（stub 即时返回）
	rt.consumeMemoryRecall(&prep)
	if prep.history.Len() != 1 {
		t.Fatalf("ready recall must inject, len=%d", prep.history.Len())
	}
	injected := prep.history.All()[0]
	if origin, ok := injected.Metadata[memoryMetadataOrigin].(string); !ok || origin != memoryOriginRelevantMemory {
		t.Fatalf("injected origin = %v", injected.Metadata[memoryMetadataOrigin])
	}
	// 消费后槽已清空：再消费是无操作。
	rt.consumeMemoryRecall(&prep)
	if prep.history.Len() != 1 {
		t.Fatal("consume must drain the job slot")
	}
}

func TestLLMRecallAsyncNotReadyRetainedInSlot(t *testing.T) {
	memDir := memoryRecallFixture(t)
	rt := &Runtime{memory: newTestMemoryRuntime(memDir)}
	release := make(chan struct{})
	rt.memory.selector = &llmSelector{complete: func(ctx context.Context, req model.Request) (*model.Response, error) {
		<-release
		return &model.Response{Message: model.Message{Role: "assistant", Content: `{"selected_memories": ["user_role.md"]}`}}, nil
	}}
	rt.memory.ctx, rt.memory.cancel = context.WithCancel(context.Background())
	t.Cleanup(rt.memory.cancel)

	prep := preparedRun{
		ctx:        context.Background(),
		prompt:     "请讲讲用户角色与协作偏好",
		history:    message.NewHistory(),
		normalized: Request{SessionID: "s", RequestID: "r1"},
	}
	rt.beginMemoryRecall(&prep)
	rt.consumeMemoryRecall(&prep) // 未就绪：绝不阻塞、本回合放弃
	if prep.history.Len() != 0 {
		t.Fatal("not-ready recall must not inject")
	}
	// 未就绪的结果保留在槽中（不再作废），等就绪后由同会话下一条消息续用。
	rt.memory.recallMu.Lock()
	retained := rt.memory.recallJob != nil
	rt.memory.recallMu.Unlock()
	if !retained {
		t.Fatal("not-ready job must be retained in the slot for next-turn reuse")
	}
	close(release)
	rt.memory.wg.Wait()
	rt.consumeMemoryRecall(&prep)
	if prep.history.Len() != 1 {
		t.Fatal("retained job must inject once ready")
	}
}

// TestLLMRecallJobSessionOwnership 守住召回槽的会话归属语义：同会话跨回合
// 迟到/未就绪结果续用（预取续用，已花的调用不白烧），跨会话绝不串扰消费。
func TestLLMRecallJobSessionOwnership(t *testing.T) {
	memDir := memoryRecallFixture(t)
	rt := &Runtime{memory: newTestMemoryRuntime(memDir)}
	rt.memory.selector = &llmSelector{complete: (&stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", Content: `{"selected_memories": ["user_role.md"]}`}},
	}}).Complete}
	rt.memory.ctx, rt.memory.cancel = context.WithCancel(context.Background())
	t.Cleanup(rt.memory.cancel)

	t.Run("same-session late result is reused by next turn", func(t *testing.T) {
		stale := preparedRun{
			ctx:        context.Background(),
			prompt:     "请讲讲用户角色与协作偏好",
			history:    message.NewHistory(),
			normalized: Request{SessionID: "s", RequestID: "old"},
		}
		rt.beginMemoryRecall(&stale)
		rt.memory.wg.Wait()

		fresh := preparedRun{
			ctx:        context.Background(),
			prompt:     "请讲讲部署流水线要点",
			history:    stale.history,
			normalized: Request{SessionID: "s", RequestID: "new"},
		}
		// 同会话下一回合续用上一回合已就绪的预取结果（不再作废）。
		rt.consumeMemoryRecall(&fresh)
		if fresh.history.Len() != 1 {
			t.Fatal("same-session late result must be reused by the next turn")
		}
	})

	t.Run("job of another session is not consumed", func(t *testing.T) {
		closed := make(chan struct{})
		close(closed)
		rt.memory.recallMu.Lock()
		rt.memory.recallJob = &memoryRecallJob{
			sessionID: "other-session",
			requestID: "r-other",
			selected:  []memoryHeader{{Filename: "user_role.md"}},
			done:      closed,
		}
		rt.memory.recallMu.Unlock()

		prep := preparedRun{
			ctx:        context.Background(),
			prompt:     "请讲讲用户角色与协作偏好",
			history:    message.NewHistory(),
			normalized: Request{SessionID: "s", RequestID: "r1"},
		}
		rt.consumeMemoryRecall(&prep)
		if prep.history.Len() != 0 {
			t.Fatal("another session's job must never inject here")
		}
		rt.memory.recallMu.Lock()
		left := rt.memory.recallJob
		rt.memory.recallMu.Unlock()
		if left == nil || left.sessionID != "other-session" {
			t.Fatal("another session's job must stay in the slot untouched")
		}
	})
}

// TestLLMRecallThrottledAcrossTurns 守住召回降频意图：LLM 选择结果在会话内
// 沿用 memoryRecallReuseTurns 条合格消息——连续对话不再每条消息打一次选择
// 小模型（原行为调用数=消息数，10 条消息烧 10 次调用；验收：≤3 次）。
func TestLLMRecallThrottledAcrossTurns(t *testing.T) {
	memDir := memoryRecallFixture(t)
	rt := &Runtime{memory: newTestMemoryRuntime(memDir)}
	stub := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", Content: `{"selected_memories": ["user_role.md"]}`}},
	}}
	rt.memory.selector = &llmSelector{complete: stub.Complete}
	rt.memory.ctx, rt.memory.cancel = context.WithCancel(context.Background())
	t.Cleanup(rt.memory.cancel)

	// 连续 10 条同会话消息，共享同一历史（模拟真实连续对话）。
	history := message.NewHistory()
	for turn := 0; turn < 10; turn++ {
		prep := preparedRun{
			ctx:        context.Background(),
			prompt:     "请讲讲用户角色与协作偏好",
			history:    history,
			normalized: Request{SessionID: "s", RequestID: fmt.Sprintf("r%d", turn)},
		}
		rt.beginMemoryRecall(&prep)
		rt.memory.wg.Wait()
		rt.consumeMemoryRecall(&prep)
	}
	if got := len(stub.requests); got == 0 {
		t.Fatal("first turn must issue a selector call")
	}
	if got := len(stub.requests); got > 3 {
		t.Fatalf("10 same-session turns must issue at most 3 selector calls, got %d", got)
	}
}

// TestLLMRecallNotReadyRetainedForNextTurn 守住预取续用意图：未就绪的预取
// 结果不作废——保留在槽中，就绪后由同会话下一条消息实际消费注入，已花的
// 选择调用不白烧（原行为：未就绪即作废，下条消息重新调用）。
func TestLLMRecallNotReadyRetainedForNextTurn(t *testing.T) {
	memDir := memoryRecallFixture(t)
	rt := &Runtime{memory: newTestMemoryRuntime(memDir)}
	release := make(chan struct{})
	stub := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", Content: `{"selected_memories": ["user_role.md"]}`}},
	}}
	rt.memory.selector = &llmSelector{complete: func(ctx context.Context, req model.Request) (*model.Response, error) {
		<-release
		return stub.Complete(ctx, req)
	}}
	rt.memory.ctx, rt.memory.cancel = context.WithCancel(context.Background())
	t.Cleanup(rt.memory.cancel)

	turn1 := preparedRun{
		ctx:        context.Background(),
		prompt:     "请讲讲用户角色与协作偏好",
		history:    message.NewHistory(),
		normalized: Request{SessionID: "s", RequestID: "r1"},
	}
	rt.beginMemoryRecall(&turn1)
	rt.consumeMemoryRecall(&turn1) // 未就绪：本回合不注入，但 job 保留续用
	if turn1.history.Len() != 0 {
		t.Fatal("not-ready turn must not inject")
	}
	close(release)
	rt.memory.wg.Wait()

	turn2 := preparedRun{
		ctx:        context.Background(),
		prompt:     "请讲讲部署流水线要点",
		history:    turn1.history,
		normalized: Request{SessionID: "s", RequestID: "r2"},
	}
	rt.beginMemoryRecall(&turn2) // 槽中已有本会话未消费预取：不得发起新调用
	rt.consumeMemoryRecall(&turn2)
	if turn2.history.Len() != 1 {
		t.Fatal("retained prefetch must be consumed by the next turn once ready")
	}
	if got := len(stub.requests); got != 1 {
		t.Fatalf("retained prefetch must be reused without a new selector call, got %d calls", got)
	}
	if origin, ok := turn2.history.All()[0].Metadata[memoryMetadataOrigin].(string); !ok || origin != memoryOriginRelevantMemory {
		t.Fatalf("injected origin = %v", turn2.history.All()[0].Metadata[memoryMetadataOrigin])
	}
}

// TestLLMRecallInjectionStaysAtHistoryTail 守住 KV cache 硬约束：召回注入是
// 追加到历史末尾的合成 user 消息（消息流尾部），绝不改写 system + tools 前缀
// 的组装字节——同会话连续回合前缀保持稳定，prompt cache 命中率不回退。
func TestLLMRecallInjectionStaysAtHistoryTail(t *testing.T) {
	memDir := memoryRecallFixture(t)
	rt := &Runtime{memory: newTestMemoryRuntime(memDir)}
	rt.memory.selector = &llmSelector{complete: (&stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", Content: `{"selected_memories": ["user_role.md"]}`}},
	}}).Complete}
	rt.memory.ctx, rt.memory.cancel = context.WithCancel(context.Background())
	t.Cleanup(rt.memory.cancel)

	history := message.NewHistory()
	history.Append(message.Message{Role: "user", Content: "开场"})
	history.Append(message.Message{Role: "assistant", Content: "好的"})
	prep := preparedRun{
		ctx:        context.Background(),
		prompt:     "请讲讲用户角色与协作偏好",
		history:    history,
		normalized: Request{SessionID: "s", RequestID: "r1"},
	}
	rt.beginMemoryRecall(&prep)
	rt.memory.wg.Wait()
	rt.consumeMemoryRecall(&prep)

	msgs := history.All()
	if len(msgs) != 3 {
		t.Fatalf("expected the recall injection appended once, len=%d", len(msgs))
	}
	tail := msgs[len(msgs)-1]
	if tail.Role != "user" {
		t.Fatalf("recall injection must stay at the tail of the message stream, tail role=%q", tail.Role)
	}
	if origin, ok := tail.Metadata[memoryMetadataOrigin].(string); !ok || origin != memoryOriginRelevantMemory {
		t.Fatalf("tail message must be the recall injection, metadata=%v", tail.Metadata)
	}
}
