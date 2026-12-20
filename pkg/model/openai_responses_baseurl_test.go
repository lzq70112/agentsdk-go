package model

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openai/openai-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 本文件锁定 completions 与 responses 两条路径的 BaseURL 归一化一致性
// （对应票 2026-12-20-runtime-efficiency-16）：responses 构造器必须复用
// completions 构造器的 normalizeOpenAIBaseURL——三类 BaseURL 形态
// （无版本段 / 无版本段带尾斜杠 / 带 /v1）下，两条路径实际命中的请求
// 路径前缀必须一致。无版本段形态是历史分歧：responses 原样透传会把请求
// 打到 /responses，而 completions 补成 /v1/chat/completions；带 /v1 形态
// 因 openai-go WithBaseURL 对无尾斜杠 path 自动补 /，本就正确，测试一并
// 锁定防回归。

// responsesE2ESuccessJSON：Responses API 的最小成功响应体（completed 状态，
// 与 openai_responses_e2e_test.go 的成功用例同源）。
const responsesE2ESuccessJSON = `{"id":"resp_test","object":"response","created_at":0,"error":{"code":"server_error","message":""},"incomplete_details":{},"instructions":"","metadata":{},"model":"gpt-4o","output":[{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"parallel_tool_calls":false,"temperature":0,"tool_choice":"auto","tools":[],"top_p":1,"status":"completed","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`

// TestOpenAIBaseURLNormalization_PathsAligned：同一 BaseURL 形态下，
// completions 与 responses 两条路径经各自构造器装配后必须解析到相同的
// /v1/ 前缀（responses 命中 /v1/responses，completions 命中
// /v1/chat/completions）——归一化实现单一化（共享 normalizeOpenAIBaseURL）
// 后不允许任何形态出现口径漂移。
func TestOpenAIBaseURLNormalization_PathsAligned(t *testing.T) {
	shapes := []struct {
		name            string
		baseURL         func(srvURL string) string
		wantCompletions string
		wantResponses   string
	}{
		{
			name:            "no version segment",
			baseURL:         func(srvURL string) string { return srvURL },
			wantCompletions: "/v1/chat/completions",
			wantResponses:   "/v1/responses",
		},
		{
			name:            "no version segment with trailing slash",
			baseURL:         func(srvURL string) string { return srvURL + "/" },
			wantCompletions: "/v1/chat/completions",
			wantResponses:   "/v1/responses",
		},
		{
			name:            "v1 without trailing slash",
			baseURL:         func(srvURL string) string { return srvURL + "/v1" },
			wantCompletions: "/v1/chat/completions",
			wantResponses:   "/v1/responses",
		},
	}

	for _, shape := range shapes {
		t.Run(shape.name, func(t *testing.T) {
			var completionsPath, responsesPath string

			// 同一台服务器同时服务两类路径：按命中后缀返回对应成功体，
			// 并记录实际命中路径（分歧形态下 responses 记录到的是
			// /responses 而非期望的 /v1/responses，断言即红）。
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/chat/completions") {
					completionsPath = r.URL.Path
					w.WriteHeader(http.StatusOK)
					require.NoError(t, json.NewEncoder(w).Encode(openai.ChatCompletion{
						ID:    "chatcmpl-test",
						Model: "m",
						Choices: []openai.ChatCompletionChoice{{
							Index:        0,
							FinishReason: "stop",
							Message:      openai.ChatCompletionMessage{Role: "assistant", Content: "ok"},
						}},
					}))
					return
				}
				responsesPath = r.URL.Path
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, responsesE2ESuccessJSON)
			}))
			defer srv.Close()

			base := shape.baseURL(srv.URL)

			completionsModel, err := NewOpenAI(OpenAIConfig{
				APIKey:     "k",
				BaseURL:    base,
				Model:      "m",
				HTTPClient: srv.Client(),
			})
			require.NoError(t, err)
			_, err = completionsModel.Complete(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}})
			require.NoError(t, err)

			responsesModel, err := NewOpenAIResponses(OpenAIConfig{
				APIKey:     "k",
				BaseURL:    base,
				Model:      "m",
				HTTPClient: srv.Client(),
			})
			require.NoError(t, err)
			_, err = responsesModel.Complete(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}})
			require.NoError(t, err)

			assert.Equal(t, shape.wantCompletions, completionsPath, "completions 命中路径")
			assert.Equal(t, shape.wantResponses, responsesPath,
				"responses 与 completions 的 BaseURL 归一化结果必须一致")
		})
	}
}
