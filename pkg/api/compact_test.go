package api

import (
	"context"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/model"
)

type compactStubModel struct {
	resp string
	err  error
	last model.Request
}

func (s *compactStubModel) Complete(ctx context.Context, req model.Request) (*model.Response, error) {
	s.last = req
	if s.err != nil {
		return nil, s.err
	}
	return &model.Response{Message: model.Message{Content: s.resp}}, nil
}

func (s *compactStubModel) CompleteStream(ctx context.Context, req model.Request, cb model.StreamHandler) error {
	resp, err := s.Complete(ctx, req)
	if err != nil {
		return err
	}
	return cb(model.StreamResult{Final: true, Response: resp})
}

func TestCompactConfigDefaults(t *testing.T) {
	t.Parallel()

	cfg := CompactConfig{Enabled: true, PreserveCount: 0, Threshold: 2}
	got := cfg.withDefaults()
	if got.PreserveCount < 1 {
		t.Fatalf("expected preserve count default")
	}
	if got.Threshold != defaultCompactThreshold {
		t.Fatalf("expected default threshold")
	}
}

func TestCompactorMaybeCompact(t *testing.T) {
	t.Parallel()

	hist := message.NewHistory()
	hist.Append(message.Message{Role: "user", Content: "one"})
	hist.Append(message.Message{Role: "assistant", ToolCalls: []message.ToolCall{{ID: "t1", Name: "bash", Arguments: map[string]any{"cmd": "echo TOP_SECRET"}}}})
	hist.Append(message.Message{Role: "tool", ToolCalls: []message.ToolCall{{ID: "t1", Name: "bash", Result: "TOP_SECRET_OUTPUT"}}})
	hist.Append(message.Message{Role: "user", Content: "three"})

	comp := newCompactor(CompactConfig{Enabled: true, PreserveCount: 1, Threshold: 0.1}, 1)
	if comp == nil {
		t.Fatalf("expected compactor")
	}
	stub := &compactStubModel{resp: "summary"}
	ok, err := comp.maybeCompact(context.Background(), hist, stub, "", nil)
	if err != nil || !ok {
		t.Fatalf("unexpected compact result ok=%v err=%v", ok, err)
	}
	msgs := hist.All()
	if len(msgs) != 3 {
		t.Fatalf("expected compacted history len=3, got %d", len(msgs))
	}
	if msgs[0].Role != "assistant" || !strings.Contains(msgs[0].Content, "summary") {
		t.Fatalf("expected summary assistant message, got %+v", msgs[0])
	}
	// 真实 user 消息原文保留（回合锚点），不再被折进摘要。
	if msgs[1].Role != "user" || msgs[1].Content != "one" {
		t.Fatalf("expected preserved real user message, got %+v", msgs[1])
	}
	if msgs[2].Role != "user" || msgs[2].Content != "three" {
		t.Fatalf("expected preserved tail, got %+v", msgs[2])
	}

	combined := ""
	for _, m := range stub.last.Messages {
		combined += m.Role + ":" + m.Content + "\n"
	}
	if strings.Contains(combined, "TOP_SECRET") || strings.Contains(combined, "TOP_SECRET_OUTPUT") {
		t.Fatalf("expected tool I/O stripped from compression input, got %q", combined)
	}
}

func TestCompactorPreservesToolTransactionSpans(t *testing.T) {
	t.Parallel()

	hist := message.NewHistory()
	hist.Append(message.Message{Role: "user", Content: "u0"})
	hist.Append(message.Message{Role: "assistant", ToolCalls: []message.ToolCall{{ID: "t1", Name: "echo", Arguments: map[string]any{"x": 1}}}})
	hist.Append(message.Message{Role: "tool", ToolCalls: []message.ToolCall{{ID: "t1", Name: "echo", Result: "ok"}}})
	hist.Append(message.Message{Role: "user", Content: "u1"})
	hist.Append(message.Message{Role: "assistant", ToolCalls: []message.ToolCall{{ID: "t2", Name: "echo", Arguments: map[string]any{"x": 2}}}})
	hist.Append(message.Message{Role: "tool", ToolCalls: []message.ToolCall{{ID: "t2", Name: "echo", Result: "ok2"}}})
	hist.Append(message.Message{Role: "user", Content: "u2"})

	comp := newCompactor(CompactConfig{Enabled: true, PreserveCount: 2, Threshold: 0.1}, 1)
	ok, err := comp.maybeCompact(context.Background(), hist, &compactStubModel{resp: "summary"}, "", nil)
	if err != nil || !ok {
		t.Fatalf("maybeCompact ok=%v err=%v", ok, err)
	}
	msgs := hist.All()
	// PreserveCount=2 → cut=5 落在 t2 span [4,6) 内，回退到 span 起点 4：压缩
	// 区间 [u0,asst,tool,u1]，t2 span 原样留在尾部，不得切出孤儿 tool。
	if len(msgs) != 6 {
		t.Fatalf("expected len=6, got %d: %+v", len(msgs), msgs)
	}
	if msgs[0].Role != "assistant" || !strings.Contains(msgs[0].Content, "summary") {
		t.Fatalf("expected summary head, got %+v", msgs[0])
	}
	if msgs[1].Role != "user" || msgs[1].Content != "u0" {
		t.Fatalf("expected preserved user u0, got %+v", msgs[1])
	}
	if msgs[2].Role != "user" || msgs[2].Content != "u1" {
		t.Fatalf("expected preserved user u1, got %+v", msgs[2])
	}
	if msgs[3].Role != "assistant" || len(msgs[3].ToolCalls) == 0 {
		t.Fatalf("expected tool transaction preserved at boundary, got %+v", msgs[3])
	}
	if msgs[4].Role != "tool" {
		t.Fatalf("expected tool result to follow its assistant call, got %+v", msgs[4])
	}
	if msgs[5].Role != "user" || msgs[5].Content != "u2" {
		t.Fatalf("expected preserved tail u2, got %+v", msgs[5])
	}
}

type compactSeqModel struct {
	resps []*model.Response
	calls int
	last  model.Request
}

func (s *compactSeqModel) Complete(_ context.Context, req model.Request) (*model.Response, error) {
	s.last = req
	idx := s.calls
	if idx >= len(s.resps) {
		idx = len(s.resps) - 1
	}
	s.calls++
	return s.resps[idx], nil
}

func (s *compactSeqModel) CompleteStream(ctx context.Context, req model.Request, cb model.StreamHandler) error {
	resp, err := s.Complete(ctx, req)
	if err != nil {
		return err
	}
	return cb(model.StreamResult{Final: true, Response: resp})
}

func TestCompactorSummaryCarriesWrapper(t *testing.T) {
	t.Parallel()

	hist := message.NewHistory()
	// 区间须含可摘要内容：user-only 区间在新语义下会被判空拒绝压缩。
	hist.Append(message.Message{Role: "assistant", Content: "earlier work"})
	hist.Append(message.Message{Role: "user", Content: "one"})
	hist.Append(message.Message{Role: "user", Content: "two"})

	comp := newCompactor(CompactConfig{Enabled: true, PreserveCount: 1, Threshold: 0.1}, 1)
	if ok, err := comp.maybeCompact(context.Background(), hist, &compactStubModel{resp: "<summary>keep this</summary>"}, "", nil); err != nil || !ok {
		t.Fatalf("maybeCompact ok=%v err=%v", ok, err)
	}
	msgs := hist.All()
	if msgs[0].Role != "assistant" {
		t.Fatalf("expected assistant summary message, got %+v", msgs[0])
	}
	// wrapper 是压缩后防"把摘要当新指令"的关键：必须在摘要正文之前原样携带。
	if !strings.Contains(msgs[0].Content, "CONTEXT FACTS") || !strings.Contains(msgs[0].Content, "## Summary\n\nkeep this") {
		t.Fatalf("expected wrapper preamble followed by summary, got %q", msgs[0].Content)
	}
}

func TestCompressMessagesRetriesOnToolCall(t *testing.T) {
	t.Parallel()

	mdl := &compactSeqModel{resps: []*model.Response{
		{Message: model.Message{ToolCalls: []model.ToolCall{{ID: "t1", Name: "bash"}}}},
		{Message: model.Message{Content: "<summary>fine</summary>"}},
	}}
	got, err := compressMessages(context.Background(), mdl, []message.Message{{Role: "user", Content: "u"}})
	if err != nil {
		t.Fatalf("compressMessages: %v", err)
	}
	if got != "fine" {
		t.Fatalf("expected extracted summary, got %q", got)
	}
	if mdl.calls != 2 {
		t.Fatalf("expected 2 attempts, got %d", mdl.calls)
	}
	if !strings.Contains(mdl.last.System, "Do not call tools under any circumstance") {
		t.Fatalf("expected strict no-tools retry trailer, got %q", mdl.last.System)
	}
}

func TestCompressMessagesRetriesOnMissingTag(t *testing.T) {
	t.Parallel()

	mdl := &compactSeqModel{resps: []*model.Response{
		{Message: model.Message{Content: "plain text without tags"}},
		{Message: model.Message{Content: "<summary>tagged</summary>"}},
	}}
	got, err := compressMessages(context.Background(), mdl, []message.Message{{Role: "user", Content: "u"}})
	if err != nil {
		t.Fatalf("compressMessages: %v", err)
	}
	if got != "tagged" {
		t.Fatalf("expected tagged summary, got %q", got)
	}
	if mdl.calls != 2 {
		t.Fatalf("expected 2 attempts, got %d", mdl.calls)
	}
	if !strings.Contains(mdl.last.System, "did not include a <summary>...</summary> block") {
		t.Fatalf("expected summary-only retry trailer, got %q", mdl.last.System)
	}
}

func TestCompressMessagesFallsBackAfterRetriesExhausted(t *testing.T) {
	t.Parallel()

	mdl := &compactSeqModel{resps: []*model.Response{
		{Message: model.Message{Content: "first attempt"}},
		{Message: model.Message{Content: "second attempt"}},
		{Message: model.Message{Content: "final fallback text"}},
	}}
	got, err := compressMessages(context.Background(), mdl, []message.Message{{Role: "user", Content: "u"}})
	if err != nil {
		t.Fatalf("compressMessages: %v", err)
	}
	if got != "final fallback text" {
		t.Fatalf("expected last attempt text as fallback, got %q", got)
	}
	if mdl.calls != 3 {
		t.Fatalf("expected 3 attempts, got %d", mdl.calls)
	}
}

func TestCompactorSafeWindowThreshold(t *testing.T) {
	t.Parallel()

	// 默认预留+缓冲：200k 扣 33k → 安全窗口 167k，×0.8 = 133.6k 触发线。
	comp := newCompactor(CompactConfig{Enabled: true}, defaultClaudeContextLimit)
	if got := comp.effectiveLimit(); got != defaultClaudeContextLimit-20000-13000 {
		t.Fatalf("expected safe window 167000, got %d", got)
	}
	if comp.shouldCompact(10, 130000, 0) {
		t.Fatalf("expected no compaction below safe window threshold")
	}
	if !comp.shouldCompact(10, 134000, 0) {
		t.Fatalf("expected compaction at safe window threshold")
	}

	// 显式配置覆盖默认值。
	comp = newCompactor(CompactConfig{Enabled: true, OutputReservationTokens: 40000, SafetyBufferTokens: 10000}, defaultClaudeContextLimit)
	if got := comp.effectiveLimit(); got != 150000 {
		t.Fatalf("expected safe window 150000, got %d", got)
	}

	// 小窗口宿主：扣减封顶为 limit 一半，压缩能力保留而不是被禁掉。
	comp = newCompactor(CompactConfig{Enabled: true}, 8000)
	if got := comp.effectiveLimit(); got != 4000 {
		t.Fatalf("expected half-window floor 4000, got %d", got)
	}
}
