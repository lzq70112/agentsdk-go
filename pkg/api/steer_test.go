package api

import (
	"context"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/middleware"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

func newSteerTestRuntime(t *testing.T, sessionID string) (*Runtime, *message.History) {
	t.Helper()
	rt := &Runtime{histories: newHistoryStore(4, nil)}
	history, err := rt.histories.Get(sessionID)
	if err != nil {
		t.Fatalf("load history: %v", err)
	}
	return rt, history
}

// TestSteerIdleSessionReturnsFalse 固化空闲语义：会话无在途回合时 Steer 不写
// history 并返回 false，调用方（宿主）据此改走正常回合入口发起新回合——否则
// 消息写入后没有任何回合消费它，模型要等到不知何时的下一次回合才可见。
func TestSteerIdleSessionReturnsFalse(t *testing.T) {
	t.Parallel()
	rt, history := newSteerTestRuntime(t, "sess")
	steered, err := rt.Steer("sess", message.Message{Role: "user", Content: "idle-steer"})
	if err != nil {
		t.Fatalf("Steer: %v", err)
	}
	if steered {
		t.Fatal("idle session must not accept steer")
	}
	if history.Len() != 0 {
		t.Fatal("idle steer must not write history")
	}
}

// TestSteerBusyQueuesUntilRoundFold 固化忙时语义：消息入轮间队列（不直接落
// history，防止插进 tool_calls 与 tool result 之间破坏协议序列），轮间 drain
// 后按序写入，且带时间戳、不带 synthetic 标记（真实用户输入）。
func TestSteerBusyQueuesUntilRoundFold(t *testing.T) {
	t.Parallel()
	rt, history := newSteerTestRuntime(t, "sess")
	run := rt.beginActiveRun("sess", func() {}, nil)

	steered, err := rt.Steer("sess", message.Message{Role: "user", Content: "mid-turn"})
	if err != nil {
		t.Fatalf("Steer: %v", err)
	}
	if !steered {
		t.Fatal("busy session must accept steer")
	}
	if got := history.Len(); got != 0 {
		t.Fatalf("steer must not land in history before round fold, len = %d", got)
	}

	rt.drainSteerQueue("sess")
	rt.endActiveRun(run)
	msgs := history.All()
	if len(msgs) != 1 || msgs[0].Content != "mid-turn" || msgs[0].Role != "user" {
		t.Fatalf("steer must fold into history on drain, msgs = %+v", msgs)
	}
	if msgs[0].Metadata[metadataTimestamp] == nil {
		t.Fatal("steer message must carry timestamp")
	}
	if isSyntheticMessage(msgs[0]) {
		t.Fatal("steer message is real user input, must not carry synthetic marker")
	}
}

// TestSteerEndActiveRunFlushesPending 固化兜底：运行期间入队但未及轮间 fold
// 的消息（如取消/出错路径），回合结束时必须落盘——用户插话不丢。
func TestSteerEndActiveRunFlushesPending(t *testing.T) {
	t.Parallel()
	rt, history := newSteerTestRuntime(t, "sess")
	run := rt.beginActiveRun("sess", func() {}, nil)

	if _, err := rt.Steer("sess", message.Message{Role: "user", Content: "flush-me"}); err != nil {
		t.Fatalf("Steer: %v", err)
	}
	rt.endActiveRun(run)

	msgs := history.All()
	if len(msgs) != 1 || msgs[0].Content != "flush-me" {
		t.Fatalf("pending steer must be flushed on round end, msgs = %+v", msgs)
	}
}

// TestSteerValidatesInput 固化入口校验：空会话与空消息拒绝，不能凭空制造
// 无人消费的空消息。
func TestSteerValidatesInput(t *testing.T) {
	t.Parallel()
	rt, _ := newSteerTestRuntime(t, "sess")
	if _, err := rt.Steer("  ", message.Message{Role: "user", Content: "x"}); err == nil {
		t.Fatal("empty session id must be rejected")
	}
	if _, err := rt.Steer("sess", message.Message{Role: "user", Content: "   "}); err == nil {
		t.Fatal("empty message must be rejected")
	}
}

// steerTool 在工具执行期间调用 Steer，模拟"回合运行中用户插话"。
type steerTool struct {
	rt        *Runtime
	sessionID string
	steered   bool
}

func (s *steerTool) Name() string        { return "steer_probe" }
func (s *steerTool) Description() string { return "steers the runtime mid-turn" }
func (s *steerTool) Schema() *tool.JSONSchema {
	return &tool.JSONSchema{Type: "object"}
}
func (s *steerTool) Execute(context.Context, map[string]interface{}) (*tool.ToolResult, error) {
	steered, err := s.rt.Steer(s.sessionID, message.Message{Role: "user", Content: "mid-turn-steer"})
	if err != nil {
		return nil, err
	}
	s.steered = steered
	return &tool.ToolResult{Success: true, Output: "steered"}, nil
}

// TestRunLoopFoldsSteerBetweenToolRounds 固化端到端时序：工具执行期间收到的
// steer 消息，必须在工具结果落盘之后、下一轮模型调用之前 fold 进请求——
// 第二次模型请求的最后一条消息就是 steer 消息，且位于 tool result 之后。
func TestRunLoopFoldsSteerBetweenToolRounds(t *testing.T) {
	reg := tool.NewRegistry()
	rt := &Runtime{registry: reg, histories: newHistoryStore(4, nil)}
	probe := &steerTool{rt: rt, sessionID: "s"}
	if err := reg.Register(probe); err != nil {
		t.Fatalf("register tool: %v", err)
	}
	exec := tool.NewExecutor(reg, nil)

	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{ID: "t1", Name: "steer_probe", Arguments: map[string]any{}}}}},
		{Message: model.Message{Role: "assistant", Content: "done"}},
	}}

	hist, err := rt.histories.Get("s")
	if err != nil {
		t.Fatalf("load history: %v", err)
	}

	rtExec := &runtimeToolExecutor{executor: exec, hooks: &runtimeHookAdapter{}, history: hist, host: "localhost"}

	var secondReq *model.Request
	round := 0
	chain := middleware.NewChain([]middleware.Middleware{middleware.Funcs{
		Identifier: "capture",
		OnBeforeAgent: func(_ context.Context, st *middleware.State) error {
			round++
			if round == 2 {
				if req, ok := st.ModelInput.(*model.Request); ok {
					c := *req
					secondReq = &c
				}
			}
			return nil
		},
	}})

	prep := preparedRun{
		ctx:        context.Background(),
		prompt:     "start",
		history:    hist,
		normalized: Request{SessionID: "s"},
	}
	// 生产中 Run/RunStream 登记在途回合后才进 runLoop；单测直接调 runLoop，
	// 手动登记以还原"会话忙"的真实前提，结束时注销触发兜底 drain。
	run := rt.beginActiveRun("s", func() {}, nil)
	_, err = rt.runLoop(prep, mdl, &runtimeHookAdapter{}, rtExec, chain, false)
	rt.endActiveRun(run)
	if err != nil {
		t.Fatalf("runLoop: %v", err)
	}
	if !probe.steered {
		t.Fatal("steer during tool execution must be accepted (session busy)")
	}
	if secondReq == nil {
		t.Fatal("second model request not captured")
	}
	msgs := secondReq.Messages
	if len(msgs) < 3 {
		t.Fatalf("unexpected request messages: %+v", msgs)
	}
	last := msgs[len(msgs)-1]
	if last.Role != "user" || last.Content != "mid-turn-steer" {
		t.Fatalf("steer message must be last in next round input, got %+v", last)
	}
	if msgs[len(msgs)-2].Role != "tool" {
		t.Fatalf("steer message must come after tool result, got %+v", msgs[len(msgs)-2])
	}
	// steer 消息不丢也不重复：回合结束后 history 里恰好一条 steer 消息
	//（轮间 fold 一次，endActiveRun 兜底 drain 时队列已空）。
	steerCount := 0
	for _, m := range hist.All() {
		if m.Content == "mid-turn-steer" {
			steerCount++
		}
	}
	if steerCount != 1 {
		t.Fatalf("steer message count in history = %d, want 1", steerCount)
	}
}
