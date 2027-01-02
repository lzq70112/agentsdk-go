package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	anthropicsdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/openai/openai-go"
)

// ── #27：token 计数单源 ──────────────────────────────────────────────

// TestCompactTokenEstimateAlignedWithTrimmer 固化 #27：pkg/api 的字符串
// 估算必须与 pkg/message NaiveCounter 同源（len/4），消除 len/3 双源偏移。
func TestCompactTokenEstimateAlignedWithTrimmer(t *testing.T) {
	t.Parallel()
	text := strings.Repeat(" Compact token estimate alignment. ", 10)
	if got, want := estimateStringTokens(text), message.EstimateStringTokens(text); got != want {
		t.Fatalf("estimateStringTokens = %d, message.EstimateStringTokens = %d", got, want)
	}
	if got, want := estimateStringTokens(text), len(text)/4; got != want {
		t.Fatalf("estimateStringTokens = %d, want len/4 = %d", got, want)
	}
	// 与 NaiveCounter 对同一纯文本消息口径一致（len/4 主导）。
	msg := message.Message{Role: "user", Content: text}
	counter := message.NaiveCounter{}
	if got, want := estimateStringTokens(text), counter.Count(msg)-len(msg.Role)/10; got != want {
		t.Fatalf("string estimate %d diverges from NaiveCounter body %d", got, want)
	}
}

// ── #28：结构化判定 + 空摘要降级 ─────────────────────────────────────

func TestIsPromptTooLongErrorStructuredStatus(t *testing.T) {
	t.Parallel()
	if !isPromptTooLongError(&anthropicsdk.Error{StatusCode: http.StatusRequestEntityTooLarge}) {
		t.Fatal("anthropic 413 structured error must be detected")
	}
	if !isPromptTooLongError(&openai.Error{StatusCode: http.StatusRequestEntityTooLarge}) {
		t.Fatal("openai 413 structured error must be detected")
	}
	if isPromptTooLongError(&anthropicsdk.Error{StatusCode: http.StatusInternalServerError}) {
		t.Fatal("non-413 structured error must not be detected")
	}
}

func TestIsPromptTooLongErrorVendorWording(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"openai context_length_exceeded", errors.New("400 - This model's maximum context length is 8192 tokens, context_length_exceeded"), true},
		{"gemini input token limit", errors.New("input token limit exceeded: 200000"), true},
		{"anthropic original", errors.New("prompt_too_long: 250000 tokens > 200000 maximum"), true},
		{"unrelated error", errors.New("connection refused"), false},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		if got := isPromptTooLongError(tc.err); got != tc.want {
			t.Fatalf("%s: isPromptTooLongError(%v) = %v, want %v", tc.name, tc.err, got, tc.want)
		}
	}
}

type emptySummaryModel struct{}

func (emptySummaryModel) Complete(context.Context, model.Request) (*model.Response, error) {
	return &model.Response{Message: model.Message{Role: "assistant", Content: ""}}, nil
}
func (emptySummaryModel) CompleteStream(context.Context, model.Request, model.StreamHandler) error {
	return errors.New("not implemented")
}

// TestReactiveCompactEmptySummaryDegrades 固化 #28：摘要为空时必须降级裁头
// 并返回可诊断错误，不得原样放行爆窗请求（旧版 return false,nil）。
func TestReactiveCompactEmptySummaryDegrades(t *testing.T) {
	t.Parallel()
	hist := message.NewHistory()
	for i := 0; i < 6; i++ {
		hist.Append(message.Message{Role: "user", Content: strings.Repeat("u", 500)})
	}
	hist.Append(message.Message{Role: "assistant", Content: "analysis"})
	comp := newCompactor(CompactConfig{Enabled: true, PreserveCount: 2}, defaultClaudeContextLimit)
	ok, err := comp.reactiveCompact(context.Background(), hist, emptySummaryModel{}, "sess-empty")
	if !ok {
		t.Fatalf("degraded path must report compacted=true, ok=%v err=%v", ok, err)
	}
	if !errors.Is(err, errPromptTooLongDegraded) {
		t.Fatalf("expected errPromptTooLongDegraded, got %v", err)
	}
	msgs := hist.All()
	if len(msgs) == 0 || !strings.Contains(msgs[0].Content, "placeholder") {
		t.Fatalf("history must start with degraded placeholder summary, msgs = %+v", msgs)
	}
	// 裁头保留条数随工具事务 span 收敛为 preserve 条（无工具消息时 cut 取
	// len-preserve），此处 7 条原文裁到 placeholder + preserve(2) 仍可能因
	// turn 边界少一条，只断言裁头确实发生（< 原始条数）且首条为占位摘要。
	if len(msgs) >= 7 {
		t.Fatalf("head-trim must shrink history, got %d msgs", len(msgs))
	}
}

// ── #52：busy+DEFER 不立即 confirmFired ─────────────────────────────

// TestReminderDeferredDroppedRuleStillRetryable 固化 #52 的核心场景：
// busy+DEFER 入队 → 队列被 Drop 裁决 → 规则未标 fired → 下个周期点重试成功。
func TestReminderDeferredDroppedRuleStillRetryable(t *testing.T) {
	t.Parallel()
	rt, history := newReminderTestRuntime(t, "sess")
	rt.injectCond = sync.NewCond(&rt.injectMu)
	if err := rt.RegisterReminder("sess", ReminderRule{ID: "deferred", Clock: ClockUserTurns, Every: 1, Text: "deferred-remind", Policy: BarrierDefer}); err != nil {
		t.Fatalf("register: %v", err)
	}

	// 无在途回合、但模拟"队列裁决=丢弃"：先把规则喂到期，让 Inject 排队，
	// 然后直接丢弃队列（模拟裁剪），等待方收到裁决后才能 confirm。
	run := rt.beginActiveRun("sess", func() {}, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		rt.observeReminderTick("sess", ClockUserTurns) // busy+DEFER → 入队等待裁决
	}()
	// 入队需要一点时间；轮询等队列出现（读队列须持 injectMu——主 goroutine
	// 无锁读会与 tick goroutine 在 Inject 内的 map 写构成 data race）。
	queuedLen := func() int {
		rt.injectMu.Lock()
		defer rt.injectMu.Unlock()
		return len(rt.injectQueues["sess"])
	}
	deadline := 100
	for queuedLen() == 0 && deadline > 0 {
		deadline--
		time.Sleep(2 * time.Millisecond)
	}
	if queuedLen() == 0 {
		t.Fatal("reminder must be queued while busy")
	}
	// 裁决：队列被裁剪（丢弃，不入 history）。
	rt.injectMu.Lock()
	delete(rt.injectQueues, "sess")
	rt.injectDelivery++
	rt.injectCond.Broadcast()
	rt.injectMu.Unlock()
	<-done

	if history.Len() != 0 {
		t.Fatalf("dropped queue must not land in history, len = %d", history.Len())
	}
	// 关键断言：裁决后规则未被标 fired——下次到期可重试。
	rt.endActiveRun(run)
	rt.observeReminderTick("sess", ClockUserTurns) // 空闲 → 重试成功
	if history.Len() != 1 || !strings.Contains(history.All()[0].Content, "deferred-remind") {
		t.Fatalf("rule must remain retryable after dropped queue, history = %+v", history.All())
	}
}
