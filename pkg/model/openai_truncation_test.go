package model

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/openai/openai-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sseData 输出一条 SSE data 行并 flush。
func sseData(t *testing.T, w http.ResponseWriter, payload string) {
	t.Helper()
	_, err := fmt.Fprintf(w, "data: %s\n\n", payload)
	require.NoError(t, err)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// chunkJSON 构造一条 chat.completion.chunk；finish 为空串表示本 chunk 未结束。
func chunkJSON(content, finish string) string {
	chunk := map[string]any{
		"id": "c1", "object": "chat.completion.chunk", "created": 1, "model": "m",
		"choices": []any{map[string]any{
			"index":         0,
			"delta":         map[string]any{"role": "assistant", "content": content},
			"finish_reason": finish,
		}},
	}
	b, _ := json.Marshal(chunk)
	return string(b)
}

// TestOpenAICompleteStream_RetriesTruncatedStream：SSE 数据中间的连接断开在
// openai-go 侧表现为正常结束（[DONE] 标记不导出、Err 为 nil），旧行为是拿到
// 静默截断的响应且不重试。防护后以 finish_reason 缺失判异常触发重试，链路
// 恢复则整个回合自愈（对应 2026-12-19 charger 链路抖动实测的截断形态）。
func TestOpenAICompleteStream_RetriesTruncatedStream(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if calls.Add(1) == 1 {
			// 断流形态：有内容增量，但无 finish_reason、无 usage、无 [DONE]。
			sseData(t, w, chunkJSON("partial ", ""))
			return
		}
		sseData(t, w, chunkJSON("recovered ", ""))
		sseData(t, w, chunkJSON("", "stop"))
		sseData(t, w, "[DONE]")
	}))
	defer srv.Close()

	mdl, err := NewOpenAI(OpenAIConfig{APIKey: "k", BaseURL: srv.URL, Model: "m", HTTPClient: srv.Client(), MaxRetries: 3})
	require.NoError(t, err)

	var got strings.Builder
	err = mdl.CompleteStream(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}}, func(sr StreamResult) error {
		got.WriteString(sr.Delta)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, int32(2), calls.Load(), "首次截断应恰好触发一次重试")
	assert.Equal(t, "partial recovered ", got.String(), "截断尝试的增量已转发给 cb，重试后内容完整")
}

// TestOpenAICompleteStream_FailOpenOnGatewayWithoutFinishReason：从不回
// finish_reason 的兼容网关不应被反复误杀——首判异常重试一次，仍缺失则放行，
// 保证每轮最多多一次请求而非重试打满后回合失败。
func TestOpenAICompleteStream_FailOpenOnGatewayWithoutFinishReason(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		sseData(t, w, chunkJSON("no finish ", ""))
		sseData(t, w, "[DONE]")
	}))
	defer srv.Close()

	mdl, err := NewOpenAI(OpenAIConfig{APIKey: "k", BaseURL: srv.URL, Model: "m", HTTPClient: srv.Client(), MaxRetries: 3})
	require.NoError(t, err)

	var got strings.Builder
	err = mdl.CompleteStream(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}}, func(sr StreamResult) error {
		got.WriteString(sr.Delta)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, int32(2), calls.Load(), "规范缺失网关只应多试一次后放行")
	assert.Equal(t, "no finish no finish ", got.String())
}

// TestOpenAICompleteStream_RetryExhaustionWrapsAttempts：可重试错误打满预算后
// 错误文本带实际尝试次数，且底层 *openai.Error 仍可 errors.As 取回——宿主
// 的链路错误分类与上层判定依赖错误链不被 wrap 破坏。
func TestOpenAICompleteStream_RetryExhaustionWrapsAttempts(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = fmt.Fprint(w, `{"error":{"message":"upstream down","type":"server_error","code":"503"}}`)
	}))
	defer srv.Close()

	mdl, err := NewOpenAI(OpenAIConfig{APIKey: "k", BaseURL: srv.URL, Model: "m", HTTPClient: srv.Client(), MaxRetries: 2})
	require.NoError(t, err)

	err = mdl.CompleteStream(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}}, func(StreamResult) error {
		return nil
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "model request failed after 3 attempts", "首次+2 次重试共 3 次")
	var apiErr *openai.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusServiceUnavailable, apiErr.StatusCode)
}
