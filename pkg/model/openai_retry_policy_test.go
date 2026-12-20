package model

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openai/openai-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 本文件锁定 OpenAI provider 的重试策略矩阵（对应票
// 2026-12-20-runtime-efficiency-02：重试与超时收敛）：
//   - 默认重试 3 次（Options 可覆写）；
//   - 429/503 读 Retry-After（秒数或 HTTP 日期）并封顶，优先于退避公式；
//   - 退避公式 attempts²×100ms 封顶；
//   - 400 类永久错误绝不重试；未知错误默认不重试（保守化）；
//   - 重试只发生在 doWithRetry 一层（禁用 openai-go 内部重试，避免叠加放大）；
//   - HTTP 默认 client 无整体 Deadline（长 SSE 不被误杀），响应头/读空闲超时收敛。

// TestOpenAIRetryPolicy_DefaultMaxRetriesIsThree：默认重试预算从 10 收敛为 3。
// 最坏阻塞 = 4×网关超时 + 退避，而非 11×网关超时 + 38.5s 纯睡眠。
func TestOpenAIRetryPolicy_DefaultMaxRetriesIsThree(t *testing.T) {
	mdl, err := NewOpenAI(OpenAIConfig{APIKey: "k"})
	require.NoError(t, err)
	assert.Equal(t, 3, mdl.(*openaiModel).maxRetries, "默认重试次数应为 3")
}

// TestOpenAIRetryPolicy_UnknownErrorNotRetried：未知错误（非 API 状态码、非
// 网络错误）默认不重试——宁可快速失败暴露问题，不静默打满重试预算。
func TestOpenAIRetryPolicy_UnknownErrorNotRetried(t *testing.T) {
	m := &openaiModel{maxRetries: 3}
	var calls atomic.Int32
	err := m.doWithRetry(context.Background(), func(context.Context) error {
		calls.Add(1)
		return errors.New("mystery failure")
	})
	require.Error(t, err)
	assert.Equal(t, int32(1), calls.Add(0), "未知错误应立即失败，不重试")
}

// TestOpenAIRetryPolicy_LocalHTTP_Complete400NeverRetried：400 参数类错误重试也必然
// 失败（请求本身不变），必须首次即返回，不做无谓重试。
func TestOpenAIRetryPolicy_LocalHTTP_Complete400NeverRetried(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprint(w, `{"error":{"message":"invalid request","type":"invalid_request_error","code":"400"}}`)
	}))
	defer srv.Close()

	mdl, err := NewOpenAI(OpenAIConfig{APIKey: "k", BaseURL: srv.URL, Model: "m", HTTPClient: srv.Client(), MaxRetries: 3})
	require.NoError(t, err)

	_, err = mdl.Complete(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}})
	require.Error(t, err)
	assert.Equal(t, int32(1), calls.Load(), "400 永久错误应恰好请求一次，不重试")
	var apiErr *openai.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
}

// TestOpenAIRetryPolicy_LocalHTTP_Stream429SingleRetryLayer：429 永远拒绝 + Retry-After: 0
// 时，MaxRetries=2 应恰好 3 次 HTTP 请求（1 首次 + 2 重试）。该计数同时锁定
// 「重试只发生在 doWithRetry 一层」——若 openai-go 内部重试未禁用，同样的配置
// 会打出 9 次请求。
func TestOpenAIRetryPolicy_LocalHTTP_Stream429SingleRetryLayer(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = fmt.Fprint(w, `{"error":{"message":"rate limited","type":"rate_limit_error","code":"429"}}`)
	}))
	defer srv.Close()

	mdl, err := NewOpenAI(OpenAIConfig{APIKey: "k", BaseURL: srv.URL, Model: "m", HTTPClient: srv.Client(), MaxRetries: 2})
	require.NoError(t, err)

	err = mdl.CompleteStream(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}}, func(StreamResult) error {
		return nil
	})
	require.Error(t, err)
	assert.Equal(t, int32(3), calls.Load(), "429 应恰好 3 次请求（单层重试），而非内外两层叠加")
	assert.Contains(t, err.Error(), "model request failed after 3 attempts", "打满预算的错误文本带尝试次数")
}

// TestOpenAIRetryPolicy_LocalHTTP_Stream5xxRecovers：首个外层 attempt 整体 503、
// 第二个 attempt 成功，流式回合应自愈，且恰好 2 次请求（单层重试语义）。
// handler 以 X-Stainless-Retry-Count==0 识别每次外层 attempt 的首个请求，
// 避免误把 openai-go 内部重试的后续请求当成新 attempt。
func TestOpenAIRetryPolicy_LocalHTTP_Stream5xxRecovers(t *testing.T) {
	var (
		attempts   atomic.Int32
		totalCalls atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if r.Header.Get("X-Stainless-Retry-Count") != "0" {
			// 内部重试的后续请求一律 503：确保失败的是整个 attempt。
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprint(w, `{"error":{"message":"upstream down","type":"server_error","code":"503"}}`)
			return
		}
		if attempts.Add(1) == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprint(w, `{"error":{"message":"upstream down","type":"server_error","code":"503"}}`)
			return
		}
		sseData(t, w, chunkJSON("recovered ", ""))
		sseData(t, w, chunkJSON("", "stop"))
		sseData(t, w, "[DONE]")
	}))
	defer srv.Close()

	mdl, err := NewOpenAI(OpenAIConfig{APIKey: "k", BaseURL: srv.URL, Model: "m", HTTPClient: srv.Client(), MaxRetries: 3})
	require.NoError(t, err)

	var got string
	err = mdl.CompleteStream(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}}, func(sr StreamResult) error {
		got += sr.Delta
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, int32(2), attempts.Load(), "503 一次 + 重试成功 = 恰好 2 个外层 attempt")
	// 单层重试语义：若 openai-go 内部重试未禁用，503 attempt 会被内部打满
	// 3 次请求，总请求数为 4 而非 2。
	assert.Equal(t, int32(2), totalCalls.Load(), "应恰好 2 次 HTTP 请求（单层重试）")
	assert.Equal(t, "recovered ", got)
}

// TestOpenAIRetryPolicy_LocalHTTP_MaxRetriesOverride：OpenAIConfig.MaxRetries 覆写默认值，
// MaxRetries=1 时 503×∞ 应恰好 2 次请求（1 首次 + 1 重试）。
func TestOpenAIRetryPolicy_LocalHTTP_MaxRetriesOverride(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = fmt.Fprint(w, `{"error":{"message":"upstream down","type":"server_error","code":"503"}}`)
	}))
	defer srv.Close()

	mdl, err := NewOpenAI(OpenAIConfig{APIKey: "k", BaseURL: srv.URL, Model: "m", HTTPClient: srv.Client(), MaxRetries: 1})
	require.NoError(t, err)

	_, err = mdl.Complete(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}})
	require.Error(t, err)
	assert.Equal(t, int32(2), calls.Load(), "MaxRetries=1 应恰好 2 次请求")
	assert.Contains(t, err.Error(), "model request failed after 2 attempts")
}

// TestIsOpenAIStatusRetryable：状态码 × 可重试性矩阵。4xx 仅 408/429 瞬时
// 错误可重试；400 参数错误、401 认证错误、403/404/422 语义错误重试也必然
// 失败，绝不重试；5xx 服务端瞬时故障可重试。
func TestIsOpenAIStatusRetryable(t *testing.T) {
	tests := []struct {
		name string
		code int
		want bool
	}{
		{"400 bad request permanent", http.StatusBadRequest, false},
		{"401 unauthorized permanent", http.StatusUnauthorized, false},
		{"403 forbidden permanent", http.StatusForbidden, false},
		{"404 not found permanent", http.StatusNotFound, false},
		{"408 request timeout transient", http.StatusRequestTimeout, true},
		{"409 conflict transient", http.StatusConflict, false},
		{"422 unprocessable permanent", http.StatusUnprocessableEntity, false},
		{"429 rate limited transient", http.StatusTooManyRequests, true},
		{"500 internal transient", http.StatusInternalServerError, true},
		{"502 bad gateway transient", http.StatusBadGateway, true},
		{"503 unavailable transient", http.StatusServiceUnavailable, true},
		{"504 gateway timeout transient", http.StatusGatewayTimeout, true},
		{"302 redirect not retryable", http.StatusFound, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isOpenAIStatusRetryable(tt.code))
		})
	}
}

// TestOpenAIRetryAfterParsing：Retry-After 头解析（delta-seconds 或 HTTP 日期），
// 非法值/过去时刻/缺失一律回退退避公式。
func TestOpenAIRetryAfterParsing(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	apiErr := func(v string) *openai.Error {
		e := &openai.Error{StatusCode: http.StatusTooManyRequests}
		if v != "" {
			e.Response = &http.Response{Header: http.Header{"Retry-After": []string{v}}}
		}
		return e
	}
	tests := []struct {
		name   string
		err    error
		want   time.Duration
		wantOK bool
	}{
		{"delta seconds", apiErr("7"), 7 * time.Second, true},
		{"zero means immediate", apiErr("0"), 0, true},
		{"negative invalid", apiErr("-3"), 0, false},
		{"http date in future", apiErr(now.Add(15 * time.Second).UTC().Format(http.TimeFormat)), 15 * time.Second, true},
		{"http date in past falls back", apiErr(now.Add(-15 * time.Second).UTC().Format(http.TimeFormat)), 0, false},
		{"garbage falls back", apiErr("soon"), 0, false},
		{"missing header", apiErr(""), 0, false},
		{"non api error", errors.New("boom"), 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := openAIRetryAfter(tt.err, now)
			assert.Equal(t, tt.wantOK, ok)
			if ok {
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

// TestOpenAIBackoff：Retry-After 优先于退避公式；两者都以 maxOpenAIRetryWait
// 封顶；公式为 attempts²×100ms。
func TestOpenAIBackoff(t *testing.T) {
	rateLimited := func(v string) error {
		return &openai.Error{
			StatusCode: http.StatusTooManyRequests,
			Response:   &http.Response{Header: http.Header{"Retry-After": []string{v}}},
		}
	}
	serverError := &openai.Error{StatusCode: http.StatusInternalServerError}
	tests := []struct {
		name     string
		attempts int
		err      error
		want     time.Duration
	}{
		{"retry-after preferred over formula", 1, rateLimited("7"), 7 * time.Second},
		{"retry-after zero honored", 1, rateLimited("0"), 0},
		{"retry-after capped", 1, rateLimited("3600"), maxOpenAIRetryWait},
		{"formula attempt 1", 1, serverError, 100 * time.Millisecond},
		{"formula attempt 3", 3, serverError, 900 * time.Millisecond},
		{"formula capped", 11, serverError, maxOpenAIRetryWait},
		{"invalid retry-after falls back to formula", 2, rateLimited("soon"), 400 * time.Millisecond},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, openAIBackoff(tt.attempts, tt.err))
		})
	}
}

// TestOpenAIHTTPClient_NoOverallDeadline：默认 client 不得设整体 Timeout（长
// SSE 回合会被误杀），超时收敛点为响应头 120s 与读空闲 120s。
func TestOpenAIHTTPClient_NoOverallDeadline(t *testing.T) {
	client := newOpenAIHTTPClient()
	assert.Zero(t, client.Timeout, "禁止整体 Deadline，长 SSE 流式连接不能被误杀")
	tr, ok := client.Transport.(*openAIIdleTimeoutTransport)
	require.True(t, ok)
	base, ok := tr.base.(*http.Transport)
	require.True(t, ok)
	assert.Equal(t, openAIResponseHeaderTimeout, base.ResponseHeaderTimeout)
	assert.Equal(t, openAIIdleReadTimeout, tr.idleTimeout)
}

// TestOpenAIHTTPClient_ActiveStreamSurvivesBeyondIdleTimeout：持续有字节的
// SSE 流总时长超过 idleTimeout 仍完整读完——读空闲超时不是整体 Deadline。
func TestOpenAIHTTPClient_ActiveStreamSurvivesBeyondIdleTimeout(t *testing.T) {
	const (
		chunkCount  = 12
		chunkEvery  = 50 * time.Millisecond
		idleTimeout = 100 * time.Millisecond // 总时长 600ms 远超 idleTimeout
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		for i := 0; i < chunkCount; i++ {
			_, _ = fmt.Fprintf(w, "chunk %d\n", i)
			flusher.Flush()
			time.Sleep(chunkEvery)
		}
	}))
	defer srv.Close()

	client := &http.Client{Transport: &openAIIdleTimeoutTransport{base: http.DefaultTransport, idleTimeout: idleTimeout}}
	resp, err := client.Get(srv.URL)
	require.NoError(t, err)
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err, "活跃流不应被空闲超时掐断")
	assert.Contains(t, string(body), fmt.Sprintf("chunk %d", chunkCount-1), "所有 chunk 都应送达")
}

// TestOpenAIHTTPClient_SilentStreamAbortsAtIdleTimeout：字节流静默超过
// idleTimeout 即被掐断，Read 返回空闲超时错误（网关断连的收敛出口）。
func TestOpenAIHTTPClient_SilentStreamAbortsAtIdleTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "first chunk\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		// 随后静默：客户端断开（空闲超时关连接）时 r.Context() 取消，立即返回。
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	}))
	defer srv.Close()

	client := &http.Client{Transport: &openAIIdleTimeoutTransport{base: http.DefaultTransport, idleTimeout: 200 * time.Millisecond}}
	resp, err := client.Get(srv.URL)
	require.NoError(t, err)
	defer resp.Body.Close()

	start := time.Now()
	_, err = io.ReadAll(resp.Body)
	require.Error(t, err, "静默流应在空闲超时后被掐断")
	assert.ErrorIs(t, err, errOpenAIIdleTimeout)
	assert.Less(t, time.Since(start), 5*time.Second, "断连应在 idleTimeout 量级收敛，而非挂到服务端超时")
}

// TestOpenAIRetryPolicy_IdleTimeoutErrorIsRetryable：读空闲超时属网络级断连，
// 触发重试（链路恢复即自愈）。
func TestOpenAIRetryPolicy_IdleTimeoutErrorIsRetryable(t *testing.T) {
	assert.True(t, isOpenAIRetryable(fmt.Errorf("wrapped: %w", errOpenAIIdleTimeout)))
}
