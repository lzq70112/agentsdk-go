package api

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/message"
)

func syntheticTyped(typ, content string) message.Message {
	return message.Message{
		Role:     "user",
		Content:  content,
		Metadata: map[string]any{metadataSynthetic: true, metadataSyntheticKey: typ},
	}
}

// TestPruneSyntheticInjectionsCapsPerType 意图：每类合成注入独立计数、只留
// 最近 N 条——relevant_memory 每回合重新召回、子 agent 完成通知是历史汇报，
// 旧注入只进不出的堆积是 charger 2026-12-07 事故的体积主因。user/assistant
// 与无类型键的合成消息（如压缩摘要）不受影响，顺序保持。
func TestPruneSyntheticInjectionsCapsPerType(t *testing.T) {
	t.Parallel()

	hist := message.NewHistory()
	hist.Append(message.Message{Role: "user", Content: "u0"})
	for i := 0; i < 8; i++ {
		hist.Append(syntheticTyped("subagent_result", fmt.Sprintf("result-%d", i)))
	}
	for i := 0; i < 3; i++ {
		hist.Append(syntheticTyped("memory.origin.relevant_memory", fmt.Sprintf("memory-%d", i)))
	}
	hist.Append(compactSummaryMessage("earlier summary"))
	hist.Append(message.Message{Role: "assistant", Content: "a0"})

	pruneSyntheticInjections(hist)

	msgs := hist.All()
	// 8 条 result 裁到 6 条（保留 result-2..7），3 条 memory 全保留（≤上限）。
	if len(msgs) != 1+6+3+1+1 {
		t.Fatalf("expected 12 messages after prune, got %d: %+v", len(msgs), msgs)
	}
	if msgs[0].Content != "u0" || msgs[1].Content != "result-2" || msgs[6].Content != "result-7" {
		t.Fatalf("prune must keep newest per type in order: %+v %+v %+v", msgs[0], msgs[1], msgs[6])
	}
	if msgs[7].Content != "memory-0" || msgs[9].Content != "memory-2" {
		t.Fatalf("other types must be untouched: %+v %+v", msgs[7], msgs[9])
	}
	if !strings.Contains(msgs[10].Content, "earlier summary") {
		t.Fatalf("summary (synthetic without type key) must be untouched: %+v", msgs[10])
	}
	for i := 1; i <= 6; i++ {
		if !isSyntheticMessage(msgs[i]) {
			t.Fatalf("kept injections must retain the synthetic marker: %+v", msgs[i])
		}
	}
}

// TestInjectCapsSyntheticPerType 固化注入路由的裁剪挂载：subagent_result 经
// Inject 入史时自动裁旧，宿主无需感知。
func TestInjectCapsSyntheticPerType(t *testing.T) {
	t.Parallel()

	rt := newTestRuntime(t, staticModel{content: "ok"}, CompactConfig{})
	hist, err := rt.histories.Get("sess")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	for i := 0; i < 8; i++ {
		if err := rt.Inject("sess", Injection{
			Kind:    InjectionKindSubagentResult,
			Message: message.Message{Role: "user", Content: fmt.Sprintf("result-%d", i)},
		}); err != nil {
			t.Fatalf("Inject %d: %v", i, err)
		}
	}

	msgs := hist.All()
	if len(msgs) != maxSyntheticPerType {
		t.Fatalf("expected %d messages after cap, got %d", maxSyntheticPerType, len(msgs))
	}
	if msgs[0].Content != fmt.Sprintf("result-%d", 8-maxSyntheticPerType) {
		t.Fatalf("oldest kept injection wrong: %+v", msgs[0])
	}
	if msgs[len(msgs)-1].Content != "result-7" {
		t.Fatalf("newest injection missing: %+v", msgs[len(msgs)-1])
	}
}

// TestInjectDoesNotCapUserInjections 意图：user kind 是真实用户语义（steer
// 插话、宿主代发），永不裁剪。
func TestInjectDoesNotCapUserInjections(t *testing.T) {
	t.Parallel()

	rt := newTestRuntime(t, staticModel{content: "ok"}, CompactConfig{})
	hist, err := rt.histories.Get("sess")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	for i := 0; i < 10; i++ {
		if err := rt.Inject("sess", Injection{
			Kind:    InjectionKindUser,
			Message: message.Message{Role: "user", Content: fmt.Sprintf("user-%d", i)},
		}); err != nil {
			t.Fatalf("Inject %d: %v", i, err)
		}
	}

	if hist.Len() != 10 {
		t.Fatalf("user injections must not be pruned, got %d", hist.Len())
	}
}
