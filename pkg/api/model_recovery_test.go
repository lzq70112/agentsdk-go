package api

import (
	"context"
	"testing"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/model"
)

type stalledStreamModel struct {
	streamCalls   int
	completeCalls int
}

func (m *stalledStreamModel) Complete(context.Context, model.Request) (*model.Response, error) {
	m.completeCalls++
	return &model.Response{
		Message:    model.Message{Role: "assistant", Content: "fallback"},
		StopReason: "done",
	}, nil
}

func (m *stalledStreamModel) CompleteStream(ctx context.Context, _ model.Request, cb model.StreamHandler) error {
	m.streamCalls++
	if err := cb(model.StreamResult{Delta: "a"}); err != nil {
		return err
	}
	if err := cb(model.StreamResult{Delta: "b"}); err != nil {
		return err
	}
	<-ctx.Done()
	return ctx.Err()
}

func TestCompleteWithRecoveryFallsBackToCompleteOnStreamStall(t *testing.T) {
	t.Parallel()

	rt := &Runtime{opts: Options{
		StreamStall: StreamStallConfig{
			Timeout:         20 * time.Millisecond,
			FallbackEnabled: true,
		},
	}}
	mdl := &stalledStreamModel{}
	ctx := withStreamEmit(context.Background(), func(context.Context, StreamEvent) {})

	resp, err := rt.completeWithRecovery(ctx, mdl, model.Request{}, nil, nil, nil, Request{})
	if err != nil {
		t.Fatalf("completeWithRecovery: %v", err)
	}
	if resp == nil || resp.Message.Content != "fallback" {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if mdl.streamCalls != 1 {
		t.Fatalf("expected 1 streaming attempt, got %d", mdl.streamCalls)
	}
	if mdl.completeCalls != 1 {
		t.Fatalf("expected 1 fallback complete call, got %d", mdl.completeCalls)
	}
}
