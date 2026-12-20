package model

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openai/openai-go/option"
	"github.com/openai/openai-go/packages/ssestream"
	"github.com/openai/openai-go/responses"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 本文件锁定 Responses API 路径的重试/超时语义（对应票
// 2026-12-20-runtime-efficiency-13：对齐票 02 的 completions 路径口径）：
//   - 默认重试 3 次，重试只发生在 doWithRetry 一层（openai_responses.go 与
//     openai.go 共享 doOpenAIRetry；禁用 openai-go 库内默认 2 次重试）；
//   - Retry-After（秒数/HTTP 日期）优先于退避公式，两者均封顶 10s；
//   - 400 类永久错误绝不重试；未知错误默认不重试；
//   - 流式截断（流正常结束但无 response.completed）首判重试一次，
//     重试仍截断则 fail-open 放行；
//   - HTTP 默认 client 与 completions 路径共享 newOpenAIHTTPClient
//     （响应头 120s + 读空闲 120s，无整体 Deadline；client 工厂本身由
//     openai_retry_policy_test.go 的 TestOpenAIHTTPClient_* 系列锁定）。

// responsesResponseJSON：Responses API 的最小成功响应体（completed 状态）。
const responsesResponseJSON = `{"id":"resp_test","object":"response","created_at":0,"model":"gpt-4o","output":[{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"status":"completed","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`

// responses429JSON：429 限流错误体。
const responses429JSON = `{"error":{"message":"rate limited","type":"rate_limit_error","code":"429"}}`

// TestOpenAIResponsesRetryPolicy_DefaultMaxRetriesIsThree：responses 路径默认
// 重试预算与 completions 路径共享同一常量（3）——两路径语义一致的第一块拼图。
func TestOpenAIResponsesRetryPolicy_DefaultMaxRetriesIsThree(t *testing.T) {
	mdl, err := NewOpenAIResponses(OpenAIConfig{APIKey: "k"})
	require.NoError(t, err)
	assert.Equal(t, 3, mdl.(*openaiResponsesModel).maxRetries, "responses 默认重试次数应与 completions 一致为 3")
}

// TestOpenAIResponsesRetryPolicy_UnknownErrorNotRetried：未知错误（非 API
// 状态码、非网络错误）默认不重试——共享 isOpenAIRetryable 的保守化口径。
func TestOpenAIResponsesRetryPolicy_UnknownErrorNotRetried(t *testing.T) {
	var calls atomic.Int32
	mock := &mockOpenAIResponses{
		newFunc: func(context.Context, responses.ResponseNewParams, ...option.RequestOption) (*responses.Response, error) {
			calls.Add(1)
			return nil, errors.New("mystery failure")
		},
	}
	m := &openaiResponsesModel{responses: mock, model: "gpt-4o", maxTokens: 16, maxRetries: 3}

	_, err := m.Complete(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}})
	require.Error(t, err)
	assert.Equal(t, int32(1), calls.Add(0), "未知错误应立即失败，不重试")
}

// TestOpenAIResponsesRetryPolicy_E2E_429SingleRetryLayer：429 永远拒绝 +
// Retry-After: 0 时，MaxRetries=2 应恰好 3 次 HTTP 请求。该计数同时锁定
// 「重试只发生在 doWithRetry 一层」——responses 构造器未禁用 openai-go
// 库内重试（默认 2 次）时，同样的配置会打出 9 次请求。
func TestOpenAIResponsesRetryPolicy_E2E_429SingleRetryLayer(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = fmt.Fprint(w, responses429JSON)
	}))
	defer srv.Close()

	mdl, err := NewOpenAIResponses(OpenAIConfig{APIKey: "k", BaseURL: srv.URL + "/v1", Model: "m", HTTPClient: srv.Client(), MaxRetries: 2})
	require.NoError(t, err)

	err = mdl.CompleteStream(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}}, func(StreamResult) error {
		return nil
	})
	require.Error(t, err)
	assert.Equal(t, int32(3), calls.Load(), "429 应恰好 3 次请求（单层重试），而非内外两层叠加")
	assert.Contains(t, err.Error(), "model request failed after 3 attempts", "打满预算的错误文本带尝试次数")
}

// TestOpenAIResponsesRetryPolicy_E2E_400NeverRetried：400 参数类错误重试也
// 必然失败（请求本身不变），必须首次即返回，不做无谓重试。
func TestOpenAIResponsesRetryPolicy_E2E_400NeverRetried(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprint(w, `{"error":{"message":"invalid request","type":"invalid_request_error","code":"400"}}`)
	}))
	defer srv.Close()

	mdl, err := NewOpenAIResponses(OpenAIConfig{APIKey: "k", BaseURL: srv.URL + "/v1", Model: "m", HTTPClient: srv.Client(), MaxRetries: 3})
	require.NoError(t, err)

	_, err = mdl.Complete(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}})
	require.Error(t, err)
	assert.Equal(t, int32(1), calls.Load(), "400 永久错误应恰好请求一次，不重试")
}

// TestOpenAIResponsesRetryPolicy_E2E_RetryAfterBackoffHonored：429 下发
// Retry-After: 1 时，重试等待应遵守该头（≥1s），而非退避公式的裸 100ms——
// responses 路径必须走共享 openAIBackoff（Retry-After 优先）。
func TestOpenAIResponsesRetryPolicy_E2E_RetryAfterBackoffHonored(t *testing.T) {
	var calls atomic.Int32
	var firstRequestNs atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		firstRequestNs.CompareAndSwap(0, time.Now().UnixNano())
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = fmt.Fprint(w, responses429JSON)
	}))
	defer srv.Close()

	mdl, err := NewOpenAIResponses(OpenAIConfig{APIKey: "k", BaseURL: srv.URL + "/v1", Model: "m", HTTPClient: srv.Client(), MaxRetries: 1})
	require.NoError(t, err)

	_, err = mdl.Complete(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}})
	require.Error(t, err)
	assert.Equal(t, int32(2), calls.Load())
	elapsed := time.Since(time.Unix(0, firstRequestNs.Load()))
	assert.GreaterOrEqual(t, elapsed, 900*time.Millisecond, "重试应遵守 Retry-After: 1s，而非退避公式裸 100ms")
	assert.Less(t, elapsed, 5*time.Second, "Retry-After 封顶后不应过度等待")
}

// newTruncatedResponsesStream：构造「有内容增量但从不发 response.completed
// 终止事件」的截断流——在 openai-go 侧表现为正常结束（Err 为 nil），与 SSE
// 链路中断的观测形态一致。
func newTruncatedResponsesStream() *ssestream.Stream[responses.ResponseStreamEventUnion] {
	decoder := &fakeSSEDecoder{
		events: []ssestream.Event{
			{Data: []byte(`{"type":"response.output_text.delta","delta":"partial"}`)},
		},
	}
	return ssestream.NewStream[responses.ResponseStreamEventUnion](decoder, nil)
}

// TestOpenAIResponsesModel_CompleteStream_TruncatedRetriesThenFailOpen：流
// 正常结束但缺 response.completed 视为截断——首判返回哨兵触发一次重试
// （链路恢复即自愈），重试仍截断则 fail-open 放行，保证每轮最多多一次请求
// 而非重试打满后回合失败（语义对齐 openai.go 的 finish_reason 缺失防护）。
func TestOpenAIResponsesModel_CompleteStream_TruncatedRetriesThenFailOpen(t *testing.T) {
	var attempts atomic.Int32
	mock := &mockOpenAIResponses{
		streamFunc: func(context.Context, responses.ResponseNewParams, ...option.RequestOption) *ssestream.Stream[responses.ResponseStreamEventUnion] {
			attempts.Add(1)
			return newTruncatedResponsesStream()
		},
	}
	mdl := &openaiResponsesModel{responses: mock, model: "gpt-4o", maxTokens: 16, maxRetries: 1}

	var finals int
	err := mdl.CompleteStream(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}}, func(sr StreamResult) error {
		if sr.Final {
			finals++
		}
		return nil
	})
	require.NoError(t, err, "重试仍截断后应 fail-open 放行，而非回合失败")
	assert.Equal(t, int32(2), attempts.Add(0), "首次截断应恰好触发一次重试")
	assert.Equal(t, 1, finals, "放行后仍应正常发出 final 回调")
}

// TestOpenAIResponsesModel_CompleteStream_TruncatedNoBudgetReturnsSentinel：
// 零重试预算下截断应返回哨兵错误（errors.Is 可穿透打满包装），上层据此
// 识别为可重试类网络故障而非未知错误。
func TestOpenAIResponsesModel_CompleteStream_TruncatedNoBudgetReturnsSentinel(t *testing.T) {
	var attempts atomic.Int32
	mock := &mockOpenAIResponses{
		streamFunc: func(context.Context, responses.ResponseNewParams, ...option.RequestOption) *ssestream.Stream[responses.ResponseStreamEventUnion] {
			attempts.Add(1)
			return newTruncatedResponsesStream()
		},
	}
	mdl := &openaiResponsesModel{responses: mock, model: "gpt-4o", maxTokens: 16, maxRetries: 0}

	err := mdl.CompleteStream(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}}, func(StreamResult) error {
		return nil
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, errOpenAIStreamTruncated, "截断应返回哨兵错误而非未知错误")
	assert.Contains(t, err.Error(), "model request failed after 1 attempts", "零预算打满的错误文本带尝试次数")
	assert.Equal(t, int32(1), attempts.Add(0), "零预算不应重试")
}

// TestOpenAIRetryPolicy_PathsAligned：同一 429×∞ 场景下，completions 与
// responses 两条路径的最坏请求次数必须一致（单层重试 + 同一预算语义）——
// 两路径共享 doOpenAIRetry 后不应出现口径漂移。
func TestOpenAIRetryPolicy_PathsAligned(t *testing.T) {
	run := func(t *testing.T, newMdl func(OpenAIConfig) (Model, error)) int32 {
		t.Helper()
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = fmt.Fprint(w, responses429JSON)
		}))
		defer srv.Close()

		mdl, err := newMdl(OpenAIConfig{APIKey: "k", BaseURL: srv.URL + "/v1", Model: "m", HTTPClient: srv.Client(), MaxRetries: 2})
		require.NoError(t, err)
		_ = mdl.CompleteStream(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}}, func(StreamResult) error {
			return nil
		})
		return calls.Load()
	}

	completionsCalls := run(t, NewOpenAI)
	responsesCalls := run(t, NewOpenAIResponses)
	assert.Equal(t, int32(3), completionsCalls, "completions 基准：MaxRetries=2 应恰 3 次请求（票02 语义）")
	assert.Equal(t, completionsCalls, responsesCalls, "responses 与 completions 的最坏请求次数必须一致")
}
