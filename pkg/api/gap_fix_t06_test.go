package api

// 票 06（gap-fix）：并发/状态族单测。覆盖 #6 setupEmitted 竞态、#20
// MaxIterations 半回合回滚、#21 subagent_output partial 标注、#22 plan
// 退出回落现解析档位。

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/middleware"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// #6：多 goroutine 并发触发 Setup 发布路径，-race 下不得报 data race
//（修复前 map 并发写会 fatal）。
func TestSetupEmittedConcurrentRunRace(t *testing.T) {
	rt := &Runtime{}
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := &hookRecorder{}
			prep := preparedRun{
				ctx:        context.Background(),
				prompt:     "turn",
				history:    message.NewHistory(),
				normalized: Request{SessionID: "s-race"},
				recorder:   rec,
			}
			adapter := &runtimeHookAdapter{recorder: rec}
			toolExec := &runtimeToolExecutor{hooks: adapter, history: prep.history, host: "localhost", sessionID: "s-race"}
			mdl := &stubModel{responses: []*model.Response{{Message: model.Message{Role: "assistant", Content: "ok"}}}}
			if _, err := rt.runLoop(prep, mdl, adapter, toolExec, middleware.NewChain(nil), false); err != nil {
				t.Errorf("runLoop: %v", err)
			}
		}()
	}
	wg.Wait()
}

// #20：MaxIterations 触发后历史不留无 final assistant 的半回合
//（user + tool 结果应被回滚）。
func TestMaxIterationsRollsBackHalfTurn(t *testing.T) {
	reg, exec := newEchoRegistryExec(t)

	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{ID: "t1", Name: "echo", Arguments: map[string]any{"text": "hi"}}}}},
	}}

	hist := message.NewHistory()
	hist.Append(message.Message{Role: "system", Content: "intro"})

	rt := &Runtime{registry: reg, executor: exec, opts: Options{MaxIterations: 1}}
	rtExec := &runtimeToolExecutor{executor: exec, hooks: &runtimeHookAdapter{}, history: hist, host: "localhost"}

	prep := preparedRun{
		ctx:        context.Background(),
		prompt:     "user turn",
		history:    hist,
		normalized: Request{SessionID: "s-max"},
	}
	_, err := rt.runLoop(prep, mdl, &runtimeHookAdapter{}, rtExec, middleware.NewChain(nil), false)
	if err == nil {
		t.Fatal("expected ErrMaxIterations")
	}

	msgs := hist.All()
	// 半回合污染指 user 之后的 assistant tool_use 与 tool 结果链；本轮 user
	// 消息保留（子会话 delegation 凭它续跑），末条应恰为本轮 user 消息。
	if len(msgs) != 2 || msgs[0].Role != "system" || msgs[1].Role != "user" {
		t.Fatalf("expected system + kept user message only, got %d: %+v", len(msgs), msgs)
	}
}

// #21：completed 子会话原样返回；半成品（末条非 assistant）带 partial 标注。
func TestSubagentOutputMarksPartial(t *testing.T) {
	owner := &subagentTool{subSessions: map[string]*subSessionEntry{}}
	outTool := &subagentOutputTool{owner: owner}
	ctx := WithToolSessionID(context.Background(), "main")

	// completed：assistant 为末条。
	owner.subSessions["main-sub-done"] = &subSessionEntry{History: []message.Message{
		{Role: "assistant", Content: "final answer"},
	}}
	// 半成品：assistant 之后还有 tool 结果未获回复。
	owner.subSessions["main-sub-partial"] = &subSessionEntry{History: []message.Message{
		{Role: "assistant", Content: "thinking out loud"},
		{Role: "tool", ToolCalls: []message.ToolCall{{ID: "c1", Name: "x", Result: "partial result"}}},
	}}

	res, err := outTool.Execute(ctx, map[string]any{"sub_session_id": "main-sub-done"})
	if err != nil || !res.Success {
		t.Fatalf("completed session should succeed: %v %+v", err, res)
	}
	if !strings.Contains(res.Output, "final answer") || strings.Contains(res.Output, "partial") {
		t.Fatalf("completed session should return content verbatim without partial tag, got %q", res.Output)
	}

	res, err = outTool.Execute(ctx, map[string]any{"sub_session_id": "main-sub-partial"})
	if err != nil || !res.Success {
		t.Fatalf("partial session should still return content: %v %+v", err, res)
	}
	if !strings.Contains(res.Output, "partial") || !strings.Contains(res.Output, "thinking out loud") {
		t.Fatalf("unfinished session should be marked partial, got %q", res.Output)
	}
}

// #22：plan 退出后生效档位回落 SessionPermMode 现解析值，而非进入时快照。
func TestPlanExitUsesCurrentPermMode(t *testing.T) {
	modes := map[string]string{"s-plan": "default"}
	resolver := SessionPermModeResolver(func(sessionID string) string { return modes[sessionID] })
	states := newPlanModeStates()

	tExec := &runtimeToolExecutor{
		sessionPermMode: resolver,
		planModes:       states,
		sessionID:       "s-plan",
		permMode:        "acceptEdits",
	}

	// 进入 plan 时宿主档位为 default（快照记录，但退出后不回放）。
	states.enter("s-plan", "default")
	if got := tExec.effectivePermMode(); got != "plan" {
		t.Fatalf("in plan: expected plan, got %q", got)
	}
	// plan 期间宿主改档收权。
	modes["s-plan"] = "bypassPermissions"
	// 退出后生效档位应为新档（bypassPermissions），而非进入时快照 default。
	states.exit("s-plan")
	if got := tExec.effectivePermMode(); got != "bypassPermissions" {
		t.Fatalf("after exit: expected current mode bypassPermissions, got stale snapshot %q", got)
	}
}

func newEchoRegistryExec(t *testing.T) (*tool.Registry, *tool.Executor) {
	t.Helper()
	reg := tool.NewRegistry()
	if err := reg.Register(&echoTool{}); err != nil {
		t.Fatalf("register tool: %v", err)
	}
	return reg, tool.NewExecutor(reg, nil)
}
