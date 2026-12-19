package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/openai/openai-go"
	"github.com/openai/openai-go/option"
	"github.com/openai/openai-go/packages/ssestream"
	"github.com/openai/openai-go/shared"
)

// OpenAIConfig configures the OpenAI-backed Model.
type OpenAIConfig struct {
	APIKey          string
	BaseURL         string // Optional: for Azure or proxies
	Model           string // e.g., "gpt-4o", "gpt-4-turbo"
	MaxTokens       int
	MaxRetries      int
	System          string
	Temperature     *float64
	ReasoningEffort string // low, medium, high; empty = leave to model default
	HTTPClient      *http.Client
	UseResponses    bool // true = /responses API, false = /chat/completions
}

type openaiChatCompletions interface {
	New(ctx context.Context, params openai.ChatCompletionNewParams, opts ...option.RequestOption) (*openai.ChatCompletion, error)
	NewStreaming(ctx context.Context, params openai.ChatCompletionNewParams, opts ...option.RequestOption) *ssestream.Stream[openai.ChatCompletionChunk]
}

type openaiModel struct {
	completions     openaiChatCompletions
	model           string
	maxTokens       int
	maxRetries      int
	system          string
	temperature     *float64
	reasoningEffort string
}

const (
	defaultOpenAIModel      = "gpt-4o"
	defaultOpenAIMaxTokens  = 4096
	defaultOpenAIMaxRetries = 10
)

// normalizeOpenAIBaseURL ensures OpenAI-compatible endpoints receive a BaseURL
// ending with a version segment and a trailing slash. Without the trailing
// slash, openai-go resolves relative paths like "chat/completions" against the
// final path segment, producing "/chat/completions" instead of the required
// "/v1/chat/completions". When the base already carries its own version segment
// (e.g. Zhipu's "/api/coding/paas/v4"), that segment is kept as-is instead of
// appending another "/v1", which would yield a bogus double version like
// "/v4/v1/chat/completions" and a 404.
func normalizeOpenAIBaseURL(baseURL string) string {
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		return ""
	}
	baseURL = strings.TrimRight(baseURL, "/")
	if hasVersionSegment(baseURL) {
		return baseURL + "/"
	}
	return baseURL + "/v1/"
}

// hasVersionSegment reports whether the final path segment of baseURL is a
// version marker such as "v1" or "v4".
func hasVersionSegment(baseURL string) bool {
	segment := baseURL[strings.LastIndex(baseURL, "/")+1:]
	if len(segment) < 2 || segment[0] != 'v' {
		return false
	}
	for _, r := range segment[1:] {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// NewOpenAI constructs a production-ready OpenAI-backed Model.
func NewOpenAI(cfg OpenAIConfig) (Model, error) {
	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" {
		return nil, errors.New("openai: api key required")
	}

	opts := []option.RequestOption{
		option.WithAPIKey(apiKey),
	}
	if baseURL := normalizeOpenAIBaseURL(cfg.BaseURL); baseURL != "" {
		opts = append(opts, option.WithBaseURL(baseURL))
	}
	if cfg.HTTPClient != nil {
		opts = append(opts, option.WithHTTPClient(cfg.HTTPClient))
	}

	client := openai.NewClient(opts...)
	maxTokens := cfg.MaxTokens
	if maxTokens <= 0 {
		maxTokens = defaultOpenAIMaxTokens
	}
	retries := cfg.MaxRetries
	if retries <= 0 {
		retries = defaultOpenAIMaxRetries
	}

	modelName := strings.TrimSpace(cfg.Model)
	if modelName == "" {
		modelName = defaultOpenAIModel
	}

	return &openaiModel{
		completions:     &client.Chat.Completions,
		model:           modelName,
		maxTokens:       maxTokens,
		maxRetries:      retries,
		system:          strings.TrimSpace(cfg.System),
		temperature:     cfg.Temperature,
		reasoningEffort: strings.TrimSpace(cfg.ReasoningEffort),
	}, nil
}

// Complete issues a non-streaming completion.
func (m *openaiModel) Complete(ctx context.Context, req Request) (*Response, error) {
	recordModelRequest(ctx, req)
	var resp *Response
	err := m.doWithRetry(ctx, func(ctx context.Context) error {
		params := m.buildParams(req)

		completion, err := m.completions.New(ctx, params)
		if err != nil {
			return err
		}

		resp = convertOpenAIResponse(completion)
		recordModelResponse(ctx, resp)
		return nil
	})
	return resp, err
}

// CompleteStream issues a streaming completion, forwarding deltas to cb.
func (m *openaiModel) CompleteStream(ctx context.Context, req Request, cb StreamHandler) error {
	if cb == nil {
		return errors.New("stream callback required")
	}

	recordModelRequest(ctx, req)

	// 流截断防护：SSE 数据中间的连接断开在 openai-go 侧表现为正常结束
	// （[DONE] 标记不导出，Err 为 nil），只能以 finish_reason 缺失判异常。
	// 首次判异常触发重试（链路恢复即自愈）；若重试仍无 finish_reason，则
	// 视为该网关的规范缺失而放行——避免从不回 finish_reason 的兼容网关
	// 被重试打满误杀。截断重试期间 cb 会重复收到上一尝试的 delta 增量。
	truncationSeen := false
	return m.doWithRetry(ctx, func(ctx context.Context) error {
		params := m.buildParams(req)

		// Enable usage reporting in stream
		params.StreamOptions = openai.ChatCompletionStreamOptionsParam{
			IncludeUsage: openai.Bool(true),
		}

		stream := m.completions.NewStreaming(ctx, params)
		if stream == nil {
			return errors.New("openai stream not available")
		}
		defer stream.Close()

		var (
			accumulatedContent   strings.Builder
			accumulatedReasoning strings.Builder
			accumulatedCalls     = make(map[int]*toolCallAccumulator)
			finalUsage           Usage
			finishReason         string
		)

		for stream.Next() {
			chunk := stream.Current()

			// Capture usage from final chunk
			if chunk.Usage.TotalTokens > 0 {
				finalUsage = convertOpenAIUsage(chunk.Usage)
			}

			for _, choice := range chunk.Choices {
				if choice.FinishReason != "" {
					finishReason = string(choice.FinishReason)
				}

				delta := choice.Delta

				// Handle reasoning_content from thinking models
				if raw := delta.RawJSON(); raw != "" {
					var dp map[string]json.RawMessage
					if err := json.Unmarshal([]byte(raw), &dp); err == nil {
						if rc, ok := dp["reasoning_content"]; ok {
							var s string
							if json.Unmarshal(rc, &s) == nil {
								accumulatedReasoning.WriteString(s)
								// 思考增量也要调一次 cb：stall 计时器只由回调驱动
								// （pkg/api/model_recovery.go 的 runStreamCollection
								// 收到任意回调即重置计时），思考型模型深度思考期间
								// 没有可见 content，不喂信号会被误判停滞 cancel——
								// 实测 2026-12-14 hico-max 深度思考 300s 零可见事件
								// 被 stall 收掉，网关侧已生成 27478 tokens 照常计费。
								// Delta 置空：上游不透传 text_delta，仅重置计时器。
								if s != "" {
									if err := cb(StreamResult{}); err != nil {
										return err
									}
								}
							}
						}
					}
				}

				// Handle text content
				if delta.Content != "" {
					accumulatedContent.WriteString(delta.Content)
					if err := cb(StreamResult{Delta: delta.Content}); err != nil {
						return err
					}
				}

				// Handle tool calls
				for _, tc := range delta.ToolCalls {
					idx := int(tc.Index)
					acc, ok := accumulatedCalls[idx]
					if !ok {
						acc = &toolCallAccumulator{}
						accumulatedCalls[idx] = acc
					}

					if tc.ID != "" {
						acc.id = tc.ID
					}
					if tc.Function.Name != "" {
						acc.name = tc.Function.Name
					}
					acc.arguments.WriteString(tc.Function.Arguments)
				}
			}
		}

		if err := stream.Err(); err != nil {
			return err
		}

		if finishReason == "" {
			if !truncationSeen {
				truncationSeen = true
				return errors.New("openai: stream ended without finish_reason (likely dropped mid-stream)")
			}
			// 第二次仍无 finish_reason：放行（fail-open），不再重试。
		}

		// Emit completed tool calls in order (sort by index to preserve order)
		var indices []int
		for idx := range accumulatedCalls {
			indices = append(indices, idx)
		}
		sort.Ints(indices)

		var toolCalls []ToolCall
		for _, idx := range indices {
			acc := accumulatedCalls[idx]
			tc := acc.toToolCall()
			if tc != nil {
				toolCalls = append(toolCalls, *tc)
				if err := cb(StreamResult{ToolCall: tc}); err != nil {
					return err
				}
			}
		}

		resp := &Response{
			Message: Message{
				Role:             "assistant",
				Content:          accumulatedContent.String(),
				ToolCalls:        toolCalls,
				ReasoningContent: accumulatedReasoning.String(),
			},
			Usage:      finalUsage,
			StopReason: finishReason,
		}
		recordModelResponse(ctx, resp)
		return cb(StreamResult{Final: true, Response: resp})
	})
}

type toolCallAccumulator struct {
	id        string
	name      string
	arguments strings.Builder
}

func (a *toolCallAccumulator) toToolCall() *ToolCall {
	if a.id == "" || a.name == "" {
		return nil
	}
	return &ToolCall{
		ID:        a.id,
		Name:      a.name,
		Arguments: parseJSONArgs(a.arguments.String()),
	}
}

func parseJSONArgs(raw string) map[string]any {
	if raw == "" {
		return nil
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		return map[string]any{"raw": raw}
	}
	return args
}

func (m *openaiModel) buildParams(req Request) openai.ChatCompletionNewParams {
	messages := convertMessagesToOpenAI(req.Messages, m.system, req.System)

	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = m.maxTokens
	}

	modelName := m.selectModel(req.Model)

	params := openai.ChatCompletionNewParams{
		Model:               shared.ChatModel(modelName),
		MaxCompletionTokens: openai.Int(int64(maxTokens)),
		Messages:            messages,
	}

	if len(req.Tools) > 0 {
		tools := convertToolsToOpenAI(req.Tools)
		params.Tools = tools
	}

	if m.temperature != nil {
		params.Temperature = openai.Float(*m.temperature)
	}
	if req.Temperature != nil {
		params.Temperature = openai.Float(*req.Temperature)
	}

	effort := req.ReasoningEffort
	if effort == "" {
		effort = m.reasoningEffort
	}
	if effort != "" {
		params.ReasoningEffort = shared.ReasoningEffort(effort)
	}

	if sessionID := strings.TrimSpace(req.SessionID); sessionID != "" {
		params.User = openai.String(sessionID)
	}

	return params
}

func (m *openaiModel) doWithRetry(ctx context.Context, fn func(context.Context) error) error {
	attempts := 0
	for {
		err := fn(ctx)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !isOpenAIRetryable(err) {
			return err
		}
		if attempts >= m.maxRetries {
			// 可重试错误打满预算：错误文本带上实际尝试次数（宿主/前端据此
			// 提示「已自动重试仍未恢复」）；%w 保持错误链，上层 errors.As
			// 对 *openai.Error 的判定不受影响。
			return fmt.Errorf("model request failed after %d attempts: %w", attempts+1, err)
		}
		attempts++
		backoff := time.Duration(attempts*attempts) * 100 * time.Millisecond
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
	}
}

func isOpenAIRetryable(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var apiErr *openai.Error
	if errors.As(err, &apiErr) {
		// Don't retry authentication errors
		return apiErr.StatusCode != http.StatusUnauthorized
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		if netErr.Timeout() {
			return true
		}
		//nolint:staticcheck // Temporary is deprecated but retained for transient errors
		return netErr.Temporary()
	}
	return true
}

func (m *openaiModel) selectModel(override string) string {
	if trimmed := strings.TrimSpace(override); trimmed != "" {
		return trimmed
	}
	return m.model
}

func convertMessagesToOpenAI(msgs []Message, defaults ...string) []openai.ChatCompletionMessageParamUnion {
	var systemContents []string
	var otherMessages []openai.ChatCompletionMessageParamUnion

	// Collect system messages from defaults first.
	for _, sys := range defaults {
		if trimmed := strings.TrimSpace(sys); trimmed != "" {
			systemContents = append(systemContents, trimmed)
		}
	}

	for _, msg := range msgs {
		role := strings.ToLower(strings.TrimSpace(msg.Role))
		switch role {
		case "system":
			if trimmed := strings.TrimSpace(msg.Content); trimmed != "" {
				systemContents = append(systemContents, trimmed)
			}
		case "assistant":
			otherMessages = append(otherMessages, buildOpenAIAssistantMessage(msg))
		case "tool":
			otherMessages = append(otherMessages, buildOpenAIToolResults(msg)...)
		default: // user
			if len(msg.ContentBlocks) > 0 {
				userParam := openai.ChatCompletionUserMessageParam{
					Content: openai.ChatCompletionUserMessageParamContentUnion{
						OfArrayOfContentParts: buildOpenAIUserContentParts(msg),
					},
				}
				otherMessages = append(otherMessages, openai.ChatCompletionMessageParamUnion{
					OfUser: &userParam,
				})
				continue
			}
			content := msg.Content
			if strings.TrimSpace(content) == "" {
				content = "\u200b"
			}
			otherMessages = append(otherMessages, openai.UserMessage(content))
		}
	}

	var systemMessages []openai.ChatCompletionMessageParamUnion
	if len(systemContents) > 0 {
		systemMessages = append(systemMessages, openai.SystemMessage(strings.Join(systemContents, "\n\n")))
	}

	result := append(systemMessages, otherMessages...)
	if len(result) == 0 {
		result = append(result, openai.UserMessage("\u200b"))
		return result
	}

	// Defense-in-depth: some OpenAI-compatible endpoints reject requests that
	// contain only system/assistant/tool messages. Ensure at least one user
	// message is present.
	if !hasUserMessage(result) {
		result = append(result, openai.UserMessage("\u200b"))
	}

	return result
}

func hasUserMessage(msgs []openai.ChatCompletionMessageParamUnion) bool {
	for _, msg := range msgs {
		if msg.OfUser != nil {
			return true
		}
	}
	return false
}

func buildOpenAIUserContentParts(msg Message) []openai.ChatCompletionContentPartUnionParam {
	parts := make([]openai.ChatCompletionContentPartUnionParam, 0, len(msg.ContentBlocks)+1)
	if text := strings.TrimSpace(msg.Content); text != "" {
		parts = append(parts, openai.TextContentPart(text))
	}
	for _, block := range msg.ContentBlocks {
		switch block.Type {
		case ContentBlockText:
			if text := strings.TrimSpace(block.Text); text != "" {
				parts = append(parts, openai.TextContentPart(text))
			}
		case ContentBlockImage:
			if imageURL := openAIImageURL(block); imageURL != "" {
				parts = append(parts, openai.ImageContentPart(openai.ChatCompletionContentPartImageImageURLParam{
					URL: imageURL,
				}))
			}
		}
	}
	if len(parts) == 0 {
		parts = append(parts, openai.TextContentPart("\u200b"))
	}
	return parts
}

// openAIImageURL returns a URL or data-URI for the image content block.
// When MediaType is empty, it defaults to "image/jpeg".
func openAIImageURL(block ContentBlock) string {
	if url := strings.TrimSpace(block.URL); url != "" {
		return url
	}
	data := strings.TrimSpace(block.Data)
	if data == "" {
		return ""
	}
	mediaType := strings.TrimSpace(block.MediaType)
	if mediaType == "" {
		mediaType = "image/jpeg" // default when MediaType is unspecified
	}
	return "data:" + mediaType + ";base64," + data
}

func buildOpenAIAssistantMessage(msg Message) openai.ChatCompletionMessageParamUnion {
	assistantParam := openai.ChatCompletionAssistantMessageParam{}

	// Set content. When the assistant has tool calls and no explicit content,
	// leave content empty; some OpenAI-compatible models (GLM/Qwen/Kimi) reject
	// assistant messages that carry both content and tool_calls. Otherwise pad
	// empty content with a zero-width space so models do not reject a message
	// with no content at all.
	content := msg.Content
	if strings.TrimSpace(content) == "" {
		if len(msg.ToolCalls) > 0 {
			content = ""
		} else {
			content = "\u200b"
		}
	}
	assistantParam.Content = openai.ChatCompletionAssistantMessageParamContentUnion{
		OfString: openai.String(content),
	}

	// Add tool calls if present
	if len(msg.ToolCalls) > 0 {
		var toolCalls []openai.ChatCompletionMessageToolCallParam
		for _, call := range msg.ToolCalls {
			id := strings.TrimSpace(call.ID)
			name := strings.TrimSpace(call.Name)
			if id == "" || name == "" {
				continue
			}

			args := "{}"
			if call.Arguments != nil {
				if argsJSON, err := json.Marshal(call.Arguments); err == nil {
					args = string(argsJSON)
				}
			}
			toolCalls = append(toolCalls, openai.ChatCompletionMessageToolCallParam{
				ID: id,
				Function: openai.ChatCompletionMessageToolCallFunctionParam{
					Name:      name,
					Arguments: args,
				},
			})
		}
		assistantParam.ToolCalls = toolCalls
	}

	// Pass through reasoning_content for thinking models
	if msg.ReasoningContent != "" {
		assistantParam.SetExtraFields(map[string]any{
			"reasoning_content": msg.ReasoningContent,
		})
	}

	return openai.ChatCompletionMessageParamUnion{
		OfAssistant: &assistantParam,
	}
}

func buildOpenAIToolResults(msg Message) []openai.ChatCompletionMessageParamUnion {
	if len(msg.ToolCalls) == 0 {
		return []openai.ChatCompletionMessageParamUnion{
			openai.ToolMessage(msg.Content, ""),
		}
	}

	var results []openai.ChatCompletionMessageParamUnion
	for _, call := range msg.ToolCalls {
		id := strings.TrimSpace(call.ID)
		if id == "" {
			continue
		}
		content := call.Result
		if strings.TrimSpace(content) == "" {
			content = msg.Content
		}
		results = append(results, openai.ToolMessage(content, id))
	}

	if len(results) == 0 {
		results = append(results, openai.ToolMessage(msg.Content, ""))
	}

	return results
}

func convertToolsToOpenAI(tools []ToolDefinition) []openai.ChatCompletionToolParam {
	var result []openai.ChatCompletionToolParam
	for _, def := range tools {
		name := strings.TrimSpace(def.Name)
		if name == "" {
			continue
		}

		tool := openai.ChatCompletionToolParam{
			Function: shared.FunctionDefinitionParam{
				Name:       name,
				Parameters: convertToFunctionParameters(def.Parameters),
			},
		}
		if desc := strings.TrimSpace(def.Description); desc != "" {
			tool.Function.Description = openai.Opt(desc)
		}

		result = append(result, tool)
	}
	return result
}

func convertToFunctionParameters(params map[string]any) shared.FunctionParameters {
	if len(params) == 0 {
		return shared.FunctionParameters{
			"type": "object",
		}
	}

	// Ensure type is set. Drop fields that many OpenAI-compatible endpoints
	// (GLM/Qwen/Kimi) do not support and that cause request-level errors:
	// strict mode and explicit additionalProperties: false.
	result := make(shared.FunctionParameters, len(params)+1)
	for k, v := range params {
		if k == "strict" || k == "additionalProperties" {
			continue
		}
		result[k] = v
	}
	if _, ok := result["type"]; !ok {
		result["type"] = "object"
	}
	return result
}

func convertOpenAIResponse(completion *openai.ChatCompletion) *Response {
	if completion == nil || len(completion.Choices) == 0 {
		return &Response{
			Message: Message{Role: "assistant"},
		}
	}

	choice := completion.Choices[0]
	msg := choice.Message

	var toolCalls []ToolCall
	for _, tc := range msg.ToolCalls {
		toolCalls = append(toolCalls, ToolCall{
			ID:        tc.ID,
			Name:      tc.Function.Name,
			Arguments: parseJSONArgs(tc.Function.Arguments),
		})
	}

	var reasoningContent string
	if raw := msg.RawJSON(); raw != "" {
		var parsed map[string]json.RawMessage
		if err := json.Unmarshal([]byte(raw), &parsed); err == nil {
			if rc, ok := parsed["reasoning_content"]; ok {
				json.Unmarshal(rc, &reasoningContent) //nolint:errcheck // best-effort extraction
			}
		}
	}

	return &Response{
		Message: Message{
			Role:             "assistant",
			Content:          msg.Content,
			ToolCalls:        toolCalls,
			ReasoningContent: reasoningContent,
		},
		Usage:      convertOpenAIUsage(completion.Usage),
		StopReason: choice.FinishReason,
	}
}

func convertOpenAIUsage(usage openai.CompletionUsage) Usage {
	return Usage{
		InputTokens:     int(usage.PromptTokens),
		OutputTokens:    int(usage.CompletionTokens),
		TotalTokens:     int(usage.TotalTokens),
		CacheReadTokens: int(usage.PromptTokensDetails.CachedTokens),
	}
}
