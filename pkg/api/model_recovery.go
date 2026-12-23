package api

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/model"
)

var ErrStreamStall = errors.New("api: streaming stall detected")

const defaultMaxTokensEscalationBase = 8192

type streamOutcome struct {
	resp *model.Response
	err  error
}

func (rt *Runtime) completeWithRecovery(ctx context.Context, mdl model.Model, req model.Request, hist *message.History, tracer Tracer, agentSpan SpanContext, normalized Request) (*model.Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if mdl == nil {
		return nil, errors.New("api: model is nil")
	}

	escalation := rt.opts.MaxTokensEscalation.withDefaults()
	reactiveRetried := false
	escalationAttempts := 0

	for {
		resp, err := rt.completeOnce(ctx, mdl, req, tracer, agentSpan, normalized)
		if err != nil {
			if !reactiveRetried && isPromptTooLongError(err) {
				reactiveRetried = true
				if comp := rt.reactiveCompactor(); comp != nil && hist != nil {
					if _, compactErr := comp.reactiveCompact(ctx, hist, mdl, strings.TrimSpace(normalized.SessionID)); compactErr != nil {
						return nil, compactErr
					}
					// 重试请求与 runLoop 同源：经请求组装层产出（摘要段 + 水位线
					// 后按修剪状态过滤），三条压缩路径共用同一组装点。
					req.Messages = convertMessages(rt.assembler.assemble(strings.TrimSpace(normalized.SessionID), hist))
				}
				continue
			}
			return nil, err
		}
		if !shouldEscalateMaxTokens(resp, escalation, escalationAttempts) {
			return resp, nil
		}

		nextMaxTokens := nextEscalatedMaxTokens(req.MaxTokens, escalation.Ceiling)
		if nextMaxTokens <= 0 || nextMaxTokens == req.MaxTokens {
			return resp, nil
		}
		req.MaxTokens = nextMaxTokens
		escalationAttempts++
	}
}

func (rt *Runtime) completeOnce(ctx context.Context, mdl model.Model, req model.Request, tracer Tracer, agentSpan SpanContext, normalized Request) (*model.Response, error) {
	modelSpan := SpanContext(nil)
	if tracer != nil {
		modelSpan = tracer.StartModelSpan(agentSpan, strings.TrimSpace(req.Model))
	}
	resp, err := completeViaStream(ctx, mdl, req, rt.opts.StreamStall.withDefaults(), streamEmitFromContext(ctx) != nil,
		strings.TrimSpace(normalized.SessionID), strings.TrimSpace(normalized.RequestID))
	if tracer != nil {
		attrs := map[string]any{
			"session_id": strings.TrimSpace(normalized.SessionID),
			"request_id": strings.TrimSpace(normalized.RequestID),
		}
		if resp != nil {
			attrs["stop_reason"] = strings.TrimSpace(resp.StopReason)
			attrs["input_tokens"] = resp.Usage.InputTokens
			attrs["output_tokens"] = resp.Usage.OutputTokens
			attrs["total_tokens"] = resp.Usage.TotalTokens
		}
		tracer.EndSpan(modelSpan, attrs, err)
	}
	return resp, err
}

func completeViaStream(ctx context.Context, mdl model.Model, req model.Request, cfg StreamStallConfig, detectStall bool, sessionID, requestID string) (*model.Response, error) {
	if !detectStall {
		return collectStreamResponse(ctx, mdl, req, sessionID, requestID)
	}
	cfg = cfg.withDefaults()
	if !cfg.FallbackEnabled {
		return collectStreamWithTimeout(ctx, mdl, req, cfg.Timeout, sessionID, requestID)
	}

	resp, err := collectStreamWithTimeout(ctx, mdl, req, cfg.Timeout, sessionID, requestID)
	if err != nil {
		if errors.Is(err, ErrStreamStall) {
			runtimeLogger.printf("[model] session=%s request=%s stream stall detected, fallback to non-streaming", sessionID, requestID)
			resp, err = mdl.Complete(ctx, req)
		}
		if err != nil {
			runtimeLogger.warnf("[model] session=%s request=%s request failed: %v", sessionID, requestID, err)
		}
		return resp, err
	}
	return resp, nil
}

func collectStreamResponse(ctx context.Context, mdl model.Model, req model.Request, sessionID, requestID string) (*model.Response, error) {
	outcome := runStreamCollection(ctx, mdl, req, nil, sessionID, requestID)
	if outcome.err != nil {
		return nil, outcome.err
	}
	return outcome.resp, nil
}

func collectStreamWithTimeout(ctx context.Context, mdl model.Model, req model.Request, timeout time.Duration, sessionID, requestID string) (*model.Response, error) {
	if timeout <= 0 {
		timeout = defaultStreamStallTimeout
	}

	progress := make(chan struct{}, 1)
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	done := make(chan streamOutcome, 1)
	go func() {
		done <- runStreamCollection(streamCtx, mdl, req, progress, sessionID, requestID)
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			cancel()
			outcome := <-done
			if outcome.err != nil && !errors.Is(outcome.err, context.Canceled) {
				return nil, outcome.err
			}
			return nil, ctx.Err()
		case outcome := <-done:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return outcome.resp, outcome.err
		case <-progress:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(timeout)
		case <-timer.C:
			cancel()
			<-done
			return nil, ErrStreamStall
		}
	}
}

func runStreamCollection(ctx context.Context, mdl model.Model, req model.Request, progress chan<- struct{}, sessionID, requestID string) streamOutcome {
	var final *model.Response
	err := mdl.CompleteStream(ctx, req, func(sr model.StreamResult) error {
		if progress != nil {
			select {
			case progress <- struct{}{}:
			default:
			}
		}
		// 思考增量透传：思考型模型的 reasoning 以独立 thinking_delta 事件推送，
		// 不占 content block 索引、不影响 text 块的 forwarded 生命周期；宿主
		// 据此展示思考进度（原文或计数由宿主决定）。无 emit 通道时静默跳过，
		// stall 计时器重置已在函数头的 progress 通知处完成。
		if sr.Reasoning != "" {
			if emit := streamEmitFromContext(ctx); emit != nil {
				emit(ctx, StreamEvent{
					Type:  EventThinkingDelta,
					Delta: &Delta{Type: "thinking_delta", Thinking: sr.Reasoning},
				})
			}
		}
		// 透传底层真 SSE delta：有 streamEmit 通道时，把 delta 作为 text_delta 事件直推，
		// 并置位 forwarded 标记，供 AfterAgent 跳过假重放。
		if sr.Delta != "" {
			emit := streamEmitFromContext(ctx)
			state, _ := ctx.Value(streamForwardStateCtxKey).(*streamForwardState)
			if emit != nil && state != nil {
				// 首个 delta 时发出 content_block_start（idx=0）。CAS 保证升级循环下
				// 多次 CompleteStream 只 start 一次。
				idx := 0
				if state.started.CompareAndSwap(false, true) {
					emit(ctx, StreamEvent{
						Type:         EventContentBlockStart,
						Index:        &idx,
						ContentBlock: &ContentBlock{Type: "text"},
					})
				}
				emit(ctx, StreamEvent{
					Type:  EventContentBlockDelta,
					Index: &idx,
					Delta: &Delta{Type: "text_delta", Text: sr.Delta},
				})
				state.forwarded.Store(true)
			}
		}
		if sr.Final && sr.Response != nil {
			final = sr.Response
		}
		return nil
	})
	if err != nil {
		return streamOutcome{err: err}
	}
	if final == nil {
		return streamOutcome{err: errors.New("api: model returned no final response")}
	}
	return streamOutcome{resp: final}
}

func (rt *Runtime) reactiveCompactor() *compactor {
	if rt != nil && rt.compactor != nil {
		return rt.compactor
	}
	cfg := CompactConfig{Enabled: true}
	if rt != nil {
		cfg = rt.opts.AutoCompact
	}
	cfg.Enabled = true
	// 兜底构造的 compactor 同样要携带归档回调：prompt-too-long 兜底压缩
	// （AutoCompact 未配置时）与阈值压缩走同一条归档通道。
	return newCompactor(cfg, defaultTokenLimit(rt)).withArchiver(rt.opts.CompactArchiver)
}

func defaultTokenLimit(rt *Runtime) int {
	if rt == nil || rt.opts.TokenLimit <= 0 {
		return defaultClaudeContextLimit
	}
	return rt.opts.TokenLimit
}

// isOutputLimitStopReason 判定 stop_reason 是否表示单次输出预算耗尽。
// "max_tokens" 是 Anthropic 措辞，"length" 是 OpenAI 系 finish_reason 对同一
// 语义的措辞（pkg/model/openai.go 原样透传），两者同义。
func isOutputLimitStopReason(reason string) bool {
	switch strings.TrimSpace(reason) {
	case "max_tokens", "length":
		return true
	}
	return false
}

func shouldEscalateMaxTokens(resp *model.Response, cfg MaxTokensEscalationConfig, attempts int) bool {
	if resp == nil || !cfg.Enabled || attempts >= cfg.MaxAttempts {
		return false
	}
	return isOutputLimitStopReason(resp.StopReason)
}

func nextEscalatedMaxTokens(current, ceiling int) int {
	if ceiling <= 0 {
		ceiling = defaultEscalationCeiling
	}
	if current <= 0 {
		if defaultMaxTokensEscalationBase > ceiling {
			return ceiling
		}
		return defaultMaxTokensEscalationBase
	}
	next := current * 2
	if next < defaultMaxTokensEscalationBase {
		next = defaultMaxTokensEscalationBase
	}
	if next > ceiling {
		next = ceiling
	}
	if next <= current {
		return current
	}
	return next
}

func (s streamOutcome) String() string {
	if s.err != nil {
		return s.err.Error()
	}
	if s.resp == nil {
		return "nil"
	}
	return fmt.Sprintf("stop=%s", s.resp.StopReason)
}
