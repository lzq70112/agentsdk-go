package api

import (
	"context"
	"testing"
)

func TestRuntimePrepare_PrecheckCompactsHistory(t *testing.T) {
	auto := CompactConfig{Enabled: true, Threshold: 0.8, PreserveCount: 1}
	rt := newTestRuntime(t, staticModel{content: "ok"}, auto)

	sessionID := "sess"
	hist, err := rt.histories.Get(sessionID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	// user/assistant 交错的真实对话形态：压缩区间须含可摘要内容（user-only
	// 区间会被判空拒绝压缩），旧 user 原文保留回填到摘要之后。
	for i := 0; i < 5; i++ {
		hist.Append(msgWithTokens("user", 20))
		hist.Append(msgWithTokens("assistant", 20))
	}

	_, err = rt.Run(context.Background(), Request{Prompt: "hello", SessionID: sessionID})
	if err != nil {
		t.Fatalf("run: %v", err)
	}

	got := hist.All()
	// [summary, 旧 user ×5 原文保留, "hello", "ok"]
	if len(got) != 8 {
		t.Fatalf("expected compacted history len=8, got len=%d msgs=%+v", len(got), got)
	}
	if got[0].Role != "assistant" {
		t.Fatalf("expected summary message first, got %+v", got[0])
	}
	if got[1].Role != "user" {
		t.Fatalf("expected preserved old user messages, got %+v", got[1])
	}
	if got[6].Role != "user" || got[6].Content != "hello" {
		t.Fatalf("expected preserved prompt, got %+v", got[6])
	}
	if got[7].Role != "assistant" || got[7].Content != "ok" {
		t.Fatalf("expected model response appended after compaction, got %+v", got[7])
	}
}
