package api

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/model"
)

// 票 19 ⑤（B-DEF-21）：LLM 召回沿用额度只服务「选择结果实际可用（去重后
// 非空）」的回合——filterSurfacedMemories 全滤空（本回合无可注入记忆）时
// 不得消耗一条沿用额度；否则每次全滤空回合都在烧沿用期，5 回合额度被无声
// 浪费，降频语义（一次选择服务 N 条**合格**消息）名存实亡。
func TestLLMRecallReuseNotConsumedWhenAllFilteredOut(t *testing.T) {
	memDir := memoryRecallFixture(t)
	rt := &Runtime{memory: newTestMemoryRuntime(memDir)}
	stub := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", Content: `{"selected_memories": ["user_role.md"]}`}},
	}}
	rt.memory.selector = &llmSelector{complete: stub.Complete}
	rt.memory.ctx, rt.memory.cancel = context.WithCancel(context.Background())
	t.Cleanup(rt.memory.cancel)

	// 预置历史：唯一候选 user_role.md 已 surface，本回合必然全滤空。
	hist := message.NewHistory()
	hist.Append(message.Message{Role: "user", Content: "早前注入", Metadata: map[string]any{
		memoryMetadataOrigin:     string(memoryOriginRelevantMemory),
		memoryMetadataPaths:      filepath.ToSlash(filepath.Join(memDir, "user_role.md")),
		memoryMetadataTotalBytes: 10,
	}})
	prep := preparedRun{
		ctx:        context.Background(),
		prompt:     "请讲讲用户角色与协作偏好",
		history:    hist,
		normalized: Request{SessionID: "s", RequestID: "r1"},
	}
	rt.beginMemoryRecall(&prep)
	rt.memory.wg.Wait()
	rt.consumeMemoryRecall(&prep)
	if hist.Len() != 1 {
		t.Fatal("fully filtered-out turn must not inject")
	}

	// 紧接一条不再全滤空的消息：沿用缓存若被上一回合错误消耗过，这里会
	// 发起新的选择调用（stub 只有一次响应，选择结果为空也不注入，转而下
	// 回合重选——总之调用数会 >1）。
	next := preparedRun{
		ctx:        context.Background(),
		prompt:     "请讲讲部署流水线要点",
		history:    hist,
		normalized: Request{SessionID: "s", RequestID: "r2"},
	}
	rt.beginMemoryRecall(&next)
	rt.memory.wg.Wait()
	rt.consumeMemoryRecall(&next)
	if got := len(stub.requests); got != 1 {
		t.Fatalf("filtered-out turn must not consume a reuse credit: selector calls = %d, want 1", got)
	}
}

// captureRuntimeLogger 临时接管进程级 runtimeLogger 的文件 sink 到内存切片
// （测试结束恢复）。printf 在无 verbose 且无文件路径时静默，直接替换实例
// 才能在测试里稳定断言 printf 级日志。进程级单例非并发安全重配，测试串行
// 使用（不得 t.Parallel）。
func captureRuntimeLogger(t *testing.T, out *[]string) func() {
	t.Helper()
	orig := runtimeLogger
	runtimeLogger = &apiLogger{capture: out}
	return func() { runtimeLogger = orig }
}

// 票 19 ④（GB-401）：reactive 压缩必须落与 manual 路径同构的 before/after
// 观测日志——prompt too long 兜底压缩是爆窗自愈行为，无日志时宿主无法事后
// 定位上下文断崖回收（manual 路径有 `[compact] manual: before=… after=…`）。
// 用 runtimeLogger sink 断言日志真实产出且字段同构。
func TestReactiveCompactLogsBeforeAfterLikeManual(t *testing.T) {
	var lines []string
	restore := captureRuntimeLogger(t, &lines)
	defer restore()

	mdl := &compactStubModel{resp: "<summary>ok</summary>"}
	comp := newCompactor(CompactConfig{Enabled: true, PreserveCount: 2, Threshold: 0.1}, 1)
	hist := message.NewHistory()
	for i := 0; i < 6; i++ {
		hist.Append(msgWithTokens("user", 300))
	}
	ok, err := comp.reactiveCompact(context.Background(), hist, mdl, "s-reactive-log")
	if err != nil || !ok {
		t.Fatalf("reactiveCompact ok=%v err=%v", ok, err)
	}
	found := false
	for _, l := range lines {
		if strings.Contains(l, "[compact] reactive:") &&
			strings.Contains(l, "before=") && strings.Contains(l, "after=") && strings.Contains(l, "summaryChars=") {
			found = true
		}
	}
	if !found {
		t.Fatalf("reactive compact before/after log missing, lines=%v", lines)
	}
}
