package api

import (
	"context"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

type fileStateSpyTool struct {
	observed *tool.FileState
}

func (s *fileStateSpyTool) Name() string             { return "file_state_spy" }
func (s *fileStateSpyTool) Description() string      { return "records injected file state" }
func (s *fileStateSpyTool) Schema() *tool.JSONSchema { return &tool.JSONSchema{Type: "object"} }
func (s *fileStateSpyTool) Execute(ctx context.Context, params map[string]interface{}) (*tool.ToolResult, error) {
	s.observed = tool.FileStateFromContext(ctx)
	return &tool.ToolResult{Success: true, Output: "ok"}, nil
}

func TestSessionFileStates(t *testing.T) {
	states := newSessionFileStates()

	first := states.forSession("sess-1")
	if first == nil {
		t.Fatal("expected state for session")
	}
	// 同会话重复取表：同一实例（跨回合共享是正确性的前提）。
	if again := states.forSession("sess-1"); again != first {
		t.Fatal("expected same state instance across calls")
	}
	if other := states.forSession("sess-2"); other == first || other == nil {
		t.Fatal("expected distinct state per session")
	}
	// 空会话标识：返回 nil（跳过守卫，向后兼容）。
	if states.forSession("") != nil || states.forSession("  ") != nil {
		t.Fatal("expected nil state for empty session id")
	}

	states.release("sess-1")
	if rebuilt := states.forSession("sess-1"); rebuilt == first || rebuilt == nil {
		t.Fatal("expected fresh state after release")
	}
}

func TestRuntimeToolExecutorInjectsFileState(t *testing.T) {
	reg := tool.NewRegistry()
	spy := &fileStateSpyTool{}
	if err := reg.Register(spy); err != nil {
		t.Fatalf("register tool: %v", err)
	}
	exec := tool.NewExecutor(reg, nil)
	state := tool.NewFileState()
	rtExec := &runtimeToolExecutor{
		executor:  exec,
		hooks:     &runtimeHookAdapter{},
		history:   message.NewHistory(),
		host:      "localhost",
		sessionID: "sess-1",
		fileState: state,
	}

	call := model.ToolCall{ID: "c1", Name: spy.Name(), Arguments: map[string]any{}}
	if _, err := rtExec.Execute(context.Background(), call); err != nil {
		t.Fatalf("execute spy: %v", err)
	}
	// 工具在 ctx 里拿到的必须是 toolExecutor 挂的那张会话表（同一实例）。
	if spy.observed != state {
		t.Fatal("expected session file state injected into tool context")
	}

	// 未挂表（nil）：工具侧拿到 nil，跳过守卫——向后兼容。
	spyNil := &fileStateSpyTool{}
	reg2 := tool.NewRegistry()
	if err := reg2.Register(spyNil); err != nil {
		t.Fatalf("register tool: %v", err)
	}
	rtExec2 := &runtimeToolExecutor{
		executor: tool.NewExecutor(reg2, nil),
		hooks:    &runtimeHookAdapter{},
		history:  message.NewHistory(),
		host:     "localhost",
	}
	if _, err := rtExec2.Execute(context.Background(), model.ToolCall{ID: "c2", Name: spyNil.Name()}); err != nil {
		t.Fatalf("execute spy without state: %v", err)
	}
	if spyNil.observed != nil {
		t.Fatal("expected nil file state when not configured")
	}
}

func TestClearSessionReleasesFileState(t *testing.T) {
	rt := &Runtime{
		histories:  newHistoryStore(4, nil),
		fileStates: newSessionFileStates(),
	}
	if _, err := rt.histories.Get("sess-1"); err != nil {
		t.Fatalf("seed history: %v", err)
	}
	state := rt.fileStates.forSession("sess-1")
	if state == nil {
		t.Fatal("expected state for session")
	}

	if !rt.ClearSession("sess-1") {
		t.Fatal("expected ClearSession to clear existing session")
	}
	// 会话清空即终止：状态表必须释放，重建的是新表（防旧读记录泄漏到新会话）。
	if rebuilt := rt.fileStates.forSession("sess-1"); rebuilt == state {
		t.Fatal("expected file state to be released on ClearSession")
	}
}
