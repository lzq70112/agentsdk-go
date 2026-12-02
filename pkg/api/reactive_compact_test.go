package api

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/middleware"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

type reactiveCompactModel struct {
	streamCalls int
	requests    []model.Request
}

func (m *reactiveCompactModel) Complete(_ context.Context, req model.Request) (*model.Response, error) {
	return &model.Response{Message: model.Message{Role: "assistant", Content: "summary"}}, nil
}

func (m *reactiveCompactModel) CompleteStream(_ context.Context, req model.Request, cb model.StreamHandler) error {
	m.streamCalls++
	m.requests = append(m.requests, req)
	if m.streamCalls == 1 {
		return errors.New("prompt_too_long: HTTP 413")
	}
	return cb(model.StreamResult{Final: true, Response: &model.Response{
		Message:    model.Message{Role: "assistant", Content: "done"},
		StopReason: "done",
	}})
}

func TestRunLoopReactiveCompactsAndRetriesOnPromptTooLong(t *testing.T) {
	t.Parallel()

	hist := message.NewHistory()
	for i := 0; i < 8; i++ {
		hist.Append(message.Message{Role: "user", Content: strings.Repeat("u", 400)})
	}
	hist.Append(message.Message{
		Role:             "assistant",
		Content:          "analysis",
		ReasoningContent: "private reasoning",
	})
	hist.Append(message.Message{
		Role: "tool",
		ToolCalls: []message.ToolCall{{
			ID:     "t1",
			Name:   "read",
			Result: strings.Repeat("x", 400),
		}},
	})
	// 压缩区间 [0, cut) 须含可摘要内容（user-only 区间会被判空拒绝压缩）：
	// 尾部追加一对 asst/tool，让 analysis/t1 随摘要消失、t2 span 完整保留。
	hist.Append(message.Message{
		Role:      "assistant",
		Content:   "follow-up",
		ToolCalls: []message.ToolCall{{ID: "t2", Name: "read"}},
	})
	hist.Append(message.Message{
		Role: "tool",
		ToolCalls: []message.ToolCall{{
			ID:     "t2",
			Name:   "read",
			Result: strings.Repeat("x", 400),
		}},
	})

	rt := &Runtime{
		opts: Options{},
		compactor: newCompactor(CompactConfig{
			Enabled:            true,
			PreserveCount:      4,
			MicroPreserveCount: 2,
			Threshold:          0.95,
		}, defaultClaudeContextLimit),
	}
	prep := preparedRun{
		ctx:        context.Background(),
		prompt:     "hi",
		history:    hist,
		normalized: Request{SessionID: "s"},
	}
	mdl := &reactiveCompactModel{}

	resp, err := rt.runLoop(prep, mdl, &runtimeHookAdapter{}, &runtimeToolExecutor{executor: tool.NewExecutor(nil, nil), hooks: &runtimeHookAdapter{}, history: hist, host: "localhost"}, middleware.NewChain(nil), false)
	if err != nil {
		t.Fatalf("runLoop: %v", err)
	}
	if resp == nil || resp.Message.Content != "done" {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if mdl.streamCalls != 2 {
		t.Fatalf("expected retry after compaction, got %d stream calls", mdl.streamCalls)
	}
	msgs := hist.All()
	if len(msgs) == 0 || msgs[0].Role != "assistant" || !strings.Contains(msgs[0].Content, "## Summary") {
		t.Fatalf("expected assistant summary message after reactive compaction, got %+v", msgs)
	}
	if !strings.Contains(msgs[0].Content, "CONTEXT FACTS") {
		t.Fatalf("expected summary wrapper preamble, got %q", msgs[0].Content)
	}
}
