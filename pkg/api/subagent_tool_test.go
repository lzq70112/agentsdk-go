package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	_ "unsafe"

	hooks "github.com/lzq70112/agentsdk-go/pkg/hooks"
	"github.com/lzq70112/agentsdk-go/pkg/mcp"
	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/runtime/skills"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// recordingMockModel 是一个可复用的 model.Model 实现，用于测试。
type recordingMockModel struct {
	responses []model.Response
	calls     []model.Request
	mu        sync.Mutex
	// delay>0 时每次调用前睡眠该时长。用于耗时断言：部分平台（如 Windows）
	// 单调时钟粒度约 0.5ms，瞬时完成的子任务测得 0 时长，注入睡眠可让
	// "耗时被真实测量"这一断言确定成立。
	delay time.Duration
}

func (m *recordingMockModel) Complete(ctx context.Context, req model.Request) (*model.Response, error) {
	if m.delay > 0 {
		time.Sleep(m.delay)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, req)
	idx := len(m.calls) - 1
	if idx < len(m.responses) {
		resp := m.responses[idx]
		return &resp, nil
	}
	return &model.Response{
		Message:    model.Message{Role: "assistant", Content: "mock response"},
		StopReason: "end_turn",
	}, nil
}

func (m *recordingMockModel) CompleteStream(ctx context.Context, req model.Request, cb model.StreamHandler) error {
	resp, err := m.Complete(ctx, req)
	if err != nil {
		return err
	}
	if cb != nil {
		if err := cb(model.StreamResult{Final: true, Response: resp}); err != nil {
			return err
		}
	}
	return nil
}

type recordingMockModelFactory struct {
	model model.Model
}

func (f recordingMockModelFactory) Model(ctx context.Context) (model.Model, error) {
	return f.model, nil
}

func TestSubagentTool_NameAndSchema(t *testing.T) {
	st := newSubagentTool(Options{})
	if st.Name() != subagentToolName {
		t.Errorf("Name() = %q, want %q", st.Name(), subagentToolName)
	}
	if st.Description() == "" {
		t.Error("Description() should not be empty")
	}
	if st.Schema() == nil {
		t.Error("Schema() should not be nil")
	}
}

// TestSubagentTool_SyncDispatchSurfacesSubSessionID 验证同步派发也把 sub_session_id
// 回显进 Output（不只是 Data）。模型只能看到 Output，id 必须出现在这里才能被用于后续
// 追问/续跑；否则同步派发的子会话对模型不可达、无法复用。这条测试守住"同步派发同样
// 可复用"这一意图：若有人把 id 挪回 Data、或删掉回显，同步复用即失效。
func TestSubagentTool_SyncDispatchSurfacesSubSessionID(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{}
	opts := Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "main",
		EnabledBuiltinTools: []string{"read"},
		AutoCompact:         CompactConfig{Enabled: false},
	}
	rt, err := New(ctx, opts)
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	defer rt.Close()

	st := newSubagentTool(opts)
	st.bindRuntime(rt)
	res, err := st.Execute(WithToolSessionID(ctx, "s"), map[string]any{
		"name":        "child",
		"instruction": "干活",
	})
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if !res.Success {
		t.Fatalf("expected success, got: %s", res.Output)
	}
	data, _ := res.Data.(map[string]any)
	id, _ := data["sub_session_id"].(string)
	if id == "" {
		t.Fatal("sync dispatch did not return sub_session_id in Data")
	}
	if !strings.Contains(res.Output, id) {
		t.Fatalf("sync dispatch Output must surface sub_session_id for reuse; output=%q id=%q", res.Output, id)
	}
}

func TestSubagentTool_Execute_RequiresSessionID(t *testing.T) {
	st := newSubagentTool(Options{})
	res, err := st.Execute(context.Background(), map[string]any{
		"name":        "analyzer",
		"instruction": "analyze",
	})
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if res.Success {
		t.Errorf("expected failure without session id, got success")
	}
}

func TestSubagentTool_Execute_RequiresArguments(t *testing.T) {
	mm := &recordingMockModel{}
	rt, err := New(context.Background(), Options{
		ModelFactory: recordingMockModelFactory{model: mm},
		ProjectRoot:  t.TempDir(),
	})
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer rt.Close()

	st := newSubagentTool(rt.opts)
	st.bindRuntime(rt)
	ctx := WithToolSessionID(context.Background(), "test-session")

	res, err := st.Execute(ctx, map[string]any{
		"name":        "",
		"instruction": "",
	})
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if res.Success {
		t.Errorf("expected failure with empty arguments, got success")
	}
}

func TestSubagentTool_RunsChildInIsolatedContext(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	mm := &recordingMockModel{}

	sessionID := "test-session"
	mainHistory := []message.Message{
		{Role: "user", Content: "hello"},
		{Role: "assistant", Content: "hi"},
	}

	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         root,
		SystemPrompt:        "you are a helpful assistant",
		EnabledBuiltinTools: []string{"read"},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return mainHistory, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()

	// 让主 session 先运行一次，确保 history 被加载到内存。
	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "ping"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	mainBefore, _ := mainRT.SessionHistory(sessionID)
	if len(mainBefore) <= len(mainHistory) {
		t.Fatalf("main history too short: %d", len(mainBefore))
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)
	ctxWithSession := WithToolSessionID(ctx, sessionID)
	res, err := st.Execute(ctxWithSession, map[string]any{
		"name":        "analyzer",
		"instruction": "summarize the conversation",
	})
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if !res.Success {
		t.Fatalf("expected subagent success, got: %s", res.Output)
	}

	// 主 agent history 不应被子 agent 污染。
	mainAfter, _ := mainRT.SessionHistory(sessionID)
	if len(mainAfter) != len(mainBefore) {
		t.Fatalf("main history mutated: before=%d after=%d", len(mainBefore), len(mainAfter))
	}

	// 验证子 agent 使用了独立的 session id。
	dataMap, ok := res.Data.(map[string]any)
	if !ok {
		t.Fatalf("subagent result data is not map[string]any: %T", res.Data)
	}
	subSessionID, ok := dataMap["sub_session_id"].(string)
	if !ok || subSessionID == "" {
		t.Fatalf("subagent did not return sub_session_id in result data")
	}
	if subSessionID == sessionID {
		t.Fatalf("subagent reused main session id: %s", subSessionID)
	}
	if !strings.Contains(subSessionID, "-sub-") {
		t.Fatalf("subagent session id missing -sub- suffix: %s", subSessionID)
	}

	// 找到子 agent 的 model 调用（含 [Subtask] 消息的请求）。
	var subReq *model.Request
	for i := range mm.calls {
		if subtaskMessage(&mm.calls[i], "analyzer") != "" {
			subReq = &mm.calls[i]
			break
		}
	}
	if subReq == nil {
		t.Fatal("subagent runtime was not invoked")
	}
	// 隔离上下文：子 agent 不带主会话历史，消息数远少于主 history，仅含 delegation 消息。
	if len(subReq.Messages) >= len(mainBefore) {
		t.Fatalf("subagent messages should be shorter than main history (isolated context): sub=%d main=%d", len(subReq.Messages), len(mainBefore))
	}
	last := subReq.Messages[len(subReq.Messages)-1]
	if last.Role != "user" {
		t.Fatalf("expected last subagent message role=user, got %s", last.Role)
	}
}

// TestSubagentTool_ChildRuntimeSubagentHiddenButRefused 验证子 runtime 不再下发
// subagent 系工具（递归派发被硬阻断，下发只会误导调用方高估自身能力，
// agent-tool-issues P5），但注册保留：万一被误调用仍得到明确拒绝文案、
// 不派生出孙 agent。这条测试守住递归硬约束：若有人重新把 subagent 系下发
// 给子请求，"不下发"断言先挂；若注册兜底退化消失，拒绝文案缺失与孙 runtime
// 计数断言挂。mock 脚本：主→派发子，子→试图派发孙（应被拒），子→被拒后自行收尾。
func TestSubagentTool_ChildRuntimeSubagentHiddenButRefused(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	mm := &recordingMockModel{responses: []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "call-main", Name: subagentToolName,
			Arguments: map[string]any{"name": "child", "instruction": "干点活"},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "call-child", Name: subagentToolName,
			Arguments: map[string]any{"name": "grandchild", "instruction": "再派生一层"},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: "child done"}, StopReason: "end_turn"},
	}}

	sessionID := "test-session"
	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         root,
		SystemPrompt:        "you are a helpful assistant",
		EnabledBuiltinTools: []string{"read", "subagent"},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()

	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "ping"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)
	res, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
		"name":        "child",
		"instruction": "干点活",
	})
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if !res.Success {
		t.Fatalf("expected subagent success, got: %s", res.Output)
	}

	// 子 runtime 的第一轮请求不得下发 subagent 系工具：递归派发已被 Execute
	// 硬阻断，下发只会误导调用方高估自身能力（agent-tool-issues P5）。
	var childReq *model.Request
	for i := range mm.calls {
		if subtaskMessage(&mm.calls[i], "child") != "" {
			childReq = &mm.calls[i]
			break
		}
	}
	if childReq == nil {
		t.Fatal("subagent runtime was not invoked")
	}
	childNames := toolNames(childReq.Tools)
	for _, banned := range []string{subagentToolName, subagentStatusToolName, subagentStopToolName, subagentOutputToolName} {
		if hasTool(childNames, banned) {
			t.Fatalf("child runtime should not expose %s to dispatch, got %v", banned, childNames)
		}
	}

	// 子 agent 试图派生孙 agent 被拒，且拒绝结果回传给了模型。
	fedBack := false
	for i := range mm.calls {
		if strings.Contains(requestContent(&mm.calls[i]), subagentDisabledRefusal) {
			fedBack = true
			break
		}
	}
	if !fedBack {
		t.Fatal("subagent refusal was not fed back to the child model")
	}

	// 没有孙 runtime：任何请求的历史里都不应出现两个不同的 [Subtask] 指令
	// （孙请求 = fork 子历史 + 自己的指令，必然包含两层）。
	for i := range mm.calls {
		joined := requestContent(&mm.calls[i])
		if strings.Count(joined, "[Subtask] ") > 1 {
			t.Fatalf("grandchild runtime was dispatched:\n%s", joined)
		}
	}
}

func TestSubagentTool_Execute_ReturnsErrorOnChildFailure(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	mm := &recordingMockModel{}
	// 让 mockModel 第二次调用（子 agent）返回错误。
	failingModel := &failingMockModel{recordingMockModel: mm, failAfter: 1}

	sessionID := "test-session"
	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: failingModel},
		ProjectRoot:         root,
		SystemPrompt:        "you are a helpful assistant",
		EnabledBuiltinTools: []string{"read"},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()

	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "ping"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)
	ctxWithSession := WithToolSessionID(ctx, sessionID)
	res, err := st.Execute(ctxWithSession, map[string]any{
		"name":        "analyzer",
		"instruction": "this will fail",
	})
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if res.Success {
		t.Fatalf("expected failure when child runtime fails, got success: %s", res.Output)
	}
}

// failingMockModel 包装 mockModel，在第 N 次调用后返回错误。
type failingMockModel struct {
	*recordingMockModel
	failAfter int
	count     int
	mu        sync.Mutex
}

func (m *failingMockModel) Complete(ctx context.Context, req model.Request) (*model.Response, error) {
	m.mu.Lock()
	m.count++
	count := m.count
	m.mu.Unlock()
	if count > m.failAfter {
		return nil, errors.New("model unavailable")
	}
	return m.recordingMockModel.Complete(ctx, req)
}

func (m *failingMockModel) CompleteStream(ctx context.Context, req model.Request, cb model.StreamHandler) error {
	resp, err := m.Complete(ctx, req)
	if err != nil {
		return err
	}
	if cb != nil {
		if err := cb(model.StreamResult{Final: true, Response: resp}); err != nil {
			return err
		}
	}
	return nil
}

// dummyCustomTool 是一个非内置的自定义 tool，用于验证子 Runtime 继承 CustomTools。
type dummyCustomTool struct{}

func (dummyCustomTool) Name() string        { return "customEcho" }
func (dummyCustomTool) Description() string { return "custom echo tool" }
func (dummyCustomTool) Schema() *tool.JSONSchema {
	return &tool.JSONSchema{Type: "object"}
}
func (dummyCustomTool) Execute(context.Context, map[string]any) (*tool.ToolResult, error) {
	return &tool.ToolResult{Success: true, Output: "echo"}, nil
}

func toolNames(defs []model.ToolDefinition) []string {
	out := make([]string, 0, len(defs))
	for _, d := range defs {
		out = append(out, d.Name)
	}
	return out
}

func hasTool(names []string, name string) bool {
	for _, n := range names {
		if n == name {
			return true
		}
	}
	return false
}

func TestSubagentTool_ChildRuntimeUsesIsolatedIdentityPrompt(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	mm := &recordingMockModel{}

	sessionID := "test-session"
	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         root,
		SystemPrompt:        "you are the main assistant",
		EnabledBuiltinTools: []string{"read"},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()

	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "ping"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)
	ctxWithSession := WithToolSessionID(ctx, sessionID)
	res, err := st.Execute(ctxWithSession, map[string]any{
		"name":        "analyzer",
		"instruction": "summarize",
	})
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if !res.Success {
		t.Fatalf("expected subagent success, got: %s", res.Output)
	}

	if len(mm.calls) < 2 {
		t.Fatalf("expected at least 2 model calls, got %d", len(mm.calls))
	}
	mainSystem := mm.calls[0].System
	childSystem := mm.calls[len(mm.calls)-1].System
	if mainSystem == "" {
		t.Fatal("main system prompt empty")
	}
	// 隔离上下文：子 agent 不继承主 agent 的身份 system prompt，改用子 agent 身份声明。
	if childSystem == mainSystem {
		t.Fatalf("child system prompt should not equal main identity:\nmain=%q\nchild=%q", mainSystem, childSystem)
	}
	if strings.Contains(childSystem, "you are the main assistant") {
		t.Fatalf("child system prompt leaked main identity:\n%q", childSystem)
	}
	if !strings.Contains(childSystem, defaultSubagentIdentityPrompt) {
		t.Fatalf("child system prompt missing default subagent identity:\n%q", childSystem)
	}
}

// TestSubagentTool_ChildRequestUsesIsolatedContext 验证子请求的工具面与主请求一致，
// 但上下文隔离：system prompt 是子 agent 身份（不等于主身份），messages 从一条
// [Subtask] 消息起步、不包含主会话历史。这条测试守住"子 agent 不被主会话带偏"
// 这一设计意图——若有人把主历史重新接回子请求，这里会先挂。
func TestSubagentTool_ChildRequestUsesIsolatedContext(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{}

	sessionID := "test-session"
	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "you are the main assistant",
		EnabledBuiltinTools: []string{"read", "write", "subagent"},
		CustomTools:         []tool.Tool{dummyCustomTool{}},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()

	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "ping"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)
	res, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
		"name":        "analyzer",
		"instruction": "summarize",
	})
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if !res.Success {
		t.Fatalf("expected subagent success, got: %s", res.Output)
	}

	if len(mm.calls) < 2 {
		t.Fatalf("expected at least 2 model calls, got %d", len(mm.calls))
	}
	var childReq *model.Request
	for i := range mm.calls {
		if subtaskMessage(&mm.calls[i], "analyzer") != "" {
			childReq = &mm.calls[i]
			break
		}
	}
	if childReq == nil {
		t.Fatal("subagent runtime was not invoked")
	}

	// 工具面：子 agent 沿用主 runtime 的常规工具集，但 subagent 系不下发
	// （递归由 Execute 兜底阻断，agent-tool-issues P5）——子面 = 主面 - subagent 系。
	childTools, err := json.Marshal(childReq.Tools)
	if err != nil {
		t.Fatalf("marshal child tools: %v", err)
	}
	var mainWithoutSubagent []model.ToolDefinition
	for _, def := range mm.calls[0].Tools {
		if strings.EqualFold(def.Name, subagentToolName) ||
			strings.EqualFold(def.Name, subagentStatusToolName) ||
			strings.EqualFold(def.Name, subagentStopToolName) ||
			strings.EqualFold(def.Name, subagentOutputToolName) {
			continue
		}
		mainWithoutSubagent = append(mainWithoutSubagent, def)
	}
	wantChild, err := json.Marshal(mainWithoutSubagent)
	if err != nil {
		t.Fatalf("marshal expected child tools: %v", err)
	}
	if !bytes.Equal(wantChild, childTools) {
		t.Fatalf("child request tools should equal main tools minus subagent set:\nwant=%s\ngot=%s", wantChild, childTools)
	}

	// 上下文隔离：system 为子 agent 身份，messages 不含主会话历史。
	if childReq.System == mm.calls[0].System {
		t.Fatalf("child request system should differ from main identity:\nmain=%q\nchild=%q", mm.calls[0].System, childReq.System)
	}
	if !strings.Contains(childReq.System, defaultSubagentIdentityPrompt) {
		t.Fatalf("child request system missing subagent identity:\n%q", childReq.System)
	}
	mainAtFork, _ := mainRT.SessionHistory(sessionID)
	mainAsModel := convertMessages(mainAtFork)
	if len(mainAsModel) > 0 {
		for i := range mainAsModel {
			if i >= len(childReq.Messages) {
				break
			}
			if reflect.DeepEqual(childReq.Messages[i], mainAsModel[i]) {
				t.Fatalf("child request message %d matches main history, context not isolated:\nmain=%+v\nchild=%+v", i, mainAsModel[i], childReq.Messages[i])
			}
		}
	}
	hasSubtask := false
	for _, m := range childReq.Messages {
		if strings.Contains(m.Content, "[Subtask] ") {
			hasSubtask = true
			break
		}
	}
	if !hasSubtask {
		t.Fatalf("child request should carry the [Subtask] message, got: %+v", childReq.Messages)
	}
}

// TestSubagentTool_DisabledInstanceRefusesAndSpawnsNothing 直接对子 runtime 中
// 注册的 subagent tool 实例调用：返回拒绝结果（Success=false、nil error，属正常
// 工具结果而非执行错误），且不创建任何孙 runtime（model 零新增调用）。拒绝发生在
// Execute 最早期，不触达派发逻辑，也无 goroutine 与会话泄漏。
func TestSubagentTool_DisabledInstanceRefusesAndSpawnsNothing(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{}

	st := newSubagentTool(Options{
		ModelFactory: recordingMockModelFactory{model: mm},
		ProjectRoot:  t.TempDir(),
	})
	subOpts := st.buildSubOptions(AgentType{}, []message.Message{{Role: "user", Content: "x"}})

	childRT, err := New(ctx, subOpts)
	if err != nil {
		t.Fatalf("create child runtime: %v", err)
	}
	defer childRT.Close()

	disabledTool := childRT.subagent
	if disabledTool == nil {
		t.Fatal("child runtime did not register a subagent tool")
	}
	if !disabledTool.disabled {
		t.Fatal("child runtime's subagent tool should be disabled")
	}

	callsBefore := len(mm.calls)
	res, err := disabledTool.Execute(WithToolSessionID(ctx, "child-session"), map[string]any{
		"name":        "grandchild",
		"instruction": "再派生一层",
	})
	if err != nil {
		t.Fatalf("disabled subagent tool should return a normal result, got error: %v", err)
	}
	if res == nil || res.Success {
		t.Fatalf("disabled subagent tool should refuse, got: %+v", res)
	}
	if !strings.Contains(res.Output, subagentDisabledRefusal) {
		t.Fatalf("refusal message unclear: %q", res.Output)
	}
	if len(mm.calls) != callsBefore {
		t.Fatalf("disabled subagent tool spawned a grandchild runtime: calls before=%d after=%d", callsBefore, len(mm.calls))
	}
}

func TestSubagentTool_ChildRuntimeInheritsCustomTools(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	mm := &recordingMockModel{}

	sessionID := "test-session"
	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         root,
		SystemPrompt:        "you are helpful",
		EnabledBuiltinTools: []string{"read", "subagent"},
		CustomTools:         []tool.Tool{dummyCustomTool{}},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()

	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "ping"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)
	ctxWithSession := WithToolSessionID(ctx, sessionID)
	if _, err := st.Execute(ctxWithSession, map[string]any{
		"name":        "analyzer",
		"instruction": "check available tools",
	}); err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}

	if len(mm.calls) < 2 {
		t.Fatalf("expected at least 2 model calls, got %d", len(mm.calls))
	}
	mainTools := toolNames(mm.calls[0].Tools)
	childTools := toolNames(mm.calls[len(mm.calls)-1].Tools)

	if !hasTool(mainTools, "customEcho") {
		t.Fatalf("main runtime missing custom tool, got %v", mainTools)
	}
	if !hasTool(mainTools, "read") {
		t.Fatalf("main runtime missing read tool, got %v", mainTools)
	}
	if !hasTool(mainTools, "subagent") {
		t.Fatalf("main runtime missing subagent tool, got %v", mainTools)
	}

	if !hasTool(childTools, "customEcho") {
		t.Fatalf("child runtime missing custom tool, got %v", childTools)
	}
	if !hasTool(childTools, "read") {
		t.Fatalf("child runtime missing read tool, got %v", childTools)
	}
	// 新契约：子 runtime 不下发 subagent 系工具（递归由注册兜底的 Execute
	// 阻断，agent-tool-issues P5），常规工具与自定义工具照常继承。
	if hasTool(childTools, "subagent") {
		t.Fatalf("child runtime should not expose subagent tool, got %v", childTools)
	}
}

func TestSubagentTool_ChildRuntimeInheritsSkills(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	mm := &recordingMockModel{}

	sessionID := "test-session"
	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         root,
		SystemPrompt:        "you are helpful",
		EnabledBuiltinTools: []string{"read"},
		Skills: []SkillRegistration{{
			Definition: skills.Definition{
				Name: "skill-trigger",
				Matchers: []skills.Matcher{
					skills.KeywordMatcher{All: []string{"skill-trigger"}},
				},
			},
			Handler: skills.HandlerFunc(func(context.Context, skills.ActivationContext) (skills.Result, error) {
				return skills.Result{Output: "[SKILL-PREFIX]"}, nil
			}),
		}},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()

	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "skill-trigger main"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)
	ctxWithSession := WithToolSessionID(ctx, sessionID)
	if _, err := st.Execute(ctxWithSession, map[string]any{
		"name":        "analyzer",
		"instruction": "skill-trigger subtask",
	}); err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}

	if len(mm.calls) < 2 {
		t.Fatalf("expected at least 2 model calls, got %d", len(mm.calls))
	}
	mainReq := mm.calls[0]
	childReq := mm.calls[len(mm.calls)-1]

	mainLast := mainReq.Messages[len(mainReq.Messages)-1].Content
	childLast := childReq.Messages[len(childReq.Messages)-1].Content
	if !strings.Contains(mainLast, "[SKILL-PREFIX]") {
		t.Fatalf("main request did not apply skill prefix, last message: %q", mainLast)
	}
	if !strings.Contains(childLast, "[SKILL-PREFIX]") {
		t.Fatalf("child request did not apply skill prefix, last message: %q", childLast)
	}
}

// TestSubagentTool_SubtaskMessageCarriesOutputContract 验证派发给子 agent 的 [Subtask] 消息
// 带有输出契约。这条测试的存在意义：子 agent 若不被告知"返回完整结果而非一句话摘要"，
// 主 agent 拿到过精的输出后只能返工甚至亲自重做，subagent tool 就形同虚设。
func TestSubagentTool_SubtaskMessageCarriesOutputContract(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{}

	sessionID := "test-session"
	instruction := "分析日志格式问题并给出结论"
	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "you are helpful",
		EnabledBuiltinTools: []string{"read"},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()

	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "ping"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)
	res, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
		"name":        "analyzer",
		"instruction": instruction,
	})
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if !res.Success {
		t.Fatalf("expected subagent success, got: %s", res.Output)
	}

	// 收集所有 model 调用中的 [Subtask] 消息（取最后一次出现的子 agent 请求）。
	subtask := ""
	for _, call := range mm.calls {
		for _, msg := range call.Messages {
			if strings.Contains(msg.Content, "[Subtask]") {
				subtask = msg.Content
			}
		}
	}
	if subtask == "" {
		t.Fatal("subagent request does not contain [Subtask] message")
	}
	if !strings.Contains(subtask, instruction) {
		t.Fatalf("[Subtask] message lost instruction: %q", subtask)
	}
	for _, want := range []string{"结论先行", "关键证据", "不要只给一句话摘要"} {
		if !strings.Contains(subtask, want) {
			t.Fatalf("[Subtask] message missing output contract %q, got: %q", want, subtask)
		}
	}
}

// TestBuildDelegationMessage_CarriesNameInstructionAndContract 验证派发消息由 name、
// instruction 与输出契约拼成。子 agent 看不到主会话历史，这条消息就是它的全部任务
// 背景，因此必须自包含——契约缺失会让子 agent 只回一句话摘要，主 agent 只能返工。
func TestBuildDelegationMessage_CarriesNameInstructionAndContract(t *testing.T) {
	msg := buildDelegationMessage("analyzer", "分析日志")

	for _, want := range []string{"[Subtask] analyzer", "分析日志", "结论先行", "不要只给一句话摘要"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("delegation message missing %q, got: %q", want, msg)
		}
	}
}

// fakeSubagentTool 冒充工具列表中一个名为 subagent 的自定义实现，用于验证构造子
// Options 时它被原样保留（新的契约不再有任何排除/收窄逻辑）。
type fakeSubagentTool struct{ dummyCustomTool }

func (fakeSubagentTool) Name() string { return subagentToolName }

// TestSubagentTool_BuildSubOptions_KeepsFullToolSetAndInjectsLoader 验证子 Options
// 的构造规则：工具面全量保留（不排除 subagent、不按类型白名单收窄），身份
// system prompt 被替换为子 agent 身份，loader 返回子会话自身历史（子 agent 不读
// 文件存储），且子 Options 把 subagentDisabled 置位，使子 runtime 内的 subagent
// tool 成为拒绝执行的 no-op。
func TestSubagentTool_BuildSubOptions_KeepsFullToolSetAndInjectsLoader(t *testing.T) {
	childHistory := []message.Message{{Role: "user", Content: "x"}}
	st := newSubagentTool(Options{
		EnabledBuiltinTools: []string{"read", "subagent"},
		CustomTools:         []tool.Tool{dummyCustomTool{}, fakeSubagentTool{}},
		// 宿主的会话环境附加段按主会话 ID 生成，不得泄漏进子 runtime。
		SessionSystemPromptExtra: func(string) string { return "env-extra" },
		// 压缩归档回调按主会话落盘，同样不得泄漏进子 runtime。
		CompactArchiver: func(CompactArchive) error { return nil },
	})

	subOpts := st.buildSubOptions(AgentType{}, childHistory)

	if subOpts.SessionSystemPromptExtra != nil {
		t.Fatal("sub options must not inherit the session system prompt extra hook")
	}
	if subOpts.CompactArchiver != nil {
		t.Fatal("sub options must not inherit the compact archiver callback")
	}
	if len(subOpts.EnabledBuiltinTools) != 2 ||
		!hasTool(subOpts.EnabledBuiltinTools, "read") ||
		!hasTool(subOpts.EnabledBuiltinTools, subagentToolName) {
		t.Fatalf("sub options should keep the full builtin set, got %v", subOpts.EnabledBuiltinTools)
	}
	if len(subOpts.CustomTools) != 2 {
		t.Fatalf("sub options should keep all custom tools, got %d", len(subOpts.CustomTools))
	}
	if !subOpts.subagentDisabled {
		t.Fatal("sub options should mark the child subagent tool disabled")
	}
	if subOpts.SystemPrompt != defaultSubagentIdentityPrompt {
		t.Fatalf("sub options should set the default subagent identity, got: %q", subOpts.SystemPrompt)
	}
	if subOpts.HistoryLoader == nil {
		t.Fatal("sub options missing history loader")
	}
	loaded, err := subOpts.HistoryLoader("any-session-id")
	if err != nil {
		t.Fatalf("history loader error: %v", err)
	}
	if len(loaded) != len(childHistory) {
		t.Fatalf("history loader returned %d messages, want %d", len(loaded), len(childHistory))
	}
}

// TestSubagentTool_Description_ListsRegisteredTypes 验证主 agent 能从 tool 描述看到
// 可用类型清单——否则类型系统对 LLM 不可见，派发时无法按任务性质选择。
func TestSubagentTool_Description_ListsRegisteredTypes(t *testing.T) {
	st := newSubagentTool(Options{AgentTypes: []AgentType{
		{Name: "explorer", Description: "只读搜索型，适合定位代码"},
		{Name: "reviewer", Description: "代码审查型，适合变更审查"},
	}})
	desc := st.Description()
	for _, want := range []string{"explorer", "只读搜索型", "reviewer", "代码审查型", "type"} {
		if !strings.Contains(desc, want) {
			t.Fatalf("Description missing %q, got: %s", want, desc)
		}
	}
	// 未注册类型时文案不出现类型清单，主 agent 已习惯的输入不漂移。
	plain := newSubagentTool(Options{}).Description()
	if strings.Contains(plain, "可用类型") {
		t.Fatalf("description without registered types should not list types, got: %s", plain)
	}
}

// TestSubagentTool_TypeAllowedToolsNoLongerNarrowsTools 验证类型的 AllowedTools
// 白名单不再收窄子 agent 工具面：子请求的工具集与主请求一致（read/write/grep/
// customEcho 全在；subagent 系按下发隐藏契约剔除）。这条测试守住逐字节 cache 契约
// ——白名单收窄曾经把 write 等工具从子请求删掉，工具块从第一个 token 起就与主请求
// 分叉，KV 缓存全部落空；AllowedTools 字段保留但不再影响子请求工具集。
func TestSubagentTool_TypeAllowedToolsNoLongerNarrowsTools(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{}

	sessionID := "test-session"
	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "you are helpful",
		EnabledBuiltinTools: []string{"read", "write", "grep", "subagent"},
		CustomTools:         []tool.Tool{dummyCustomTool{}},
		AgentTypes: []AgentType{{
			Name:         "explorer",
			Description:  "只读搜索",
			AllowedTools: []string{"read", "grep"},
		}},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()
	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "ping"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)
	res, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
		"name":        "explorer",
		"instruction": "定位登录逻辑",
		"type":        "explorer",
	})
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if !res.Success {
		t.Fatalf("expected subagent success, got: %s", res.Output)
	}

	childReq := childRequest(mm.calls, "explorer")
	if childReq == nil {
		t.Fatal("subagent runtime was not invoked")
	}
	childTools := toolNames(childReq.Tools)
	for _, want := range []string{"read", "write", "grep", "customEcho"} {
		if !hasTool(childTools, want) {
			t.Fatalf("类型白名单不应收窄工具面：child runtime missing %q, got %v", want, childTools)
		}
	}
	// 逐字节锁定子面 = 主面 - subagent 系（下发隐藏，递归由 Execute 兜底阻断）。
	gotTools, err := json.Marshal(childReq.Tools)
	if err != nil {
		t.Fatalf("marshal child tools: %v", err)
	}
	wantTools := wantChildToolsJSON(t, &mm.calls[0])
	if !bytes.Equal(wantTools, gotTools) {
		t.Fatalf("child tool set drifted from main-minus-subagent:\nwant=%s\ngot=%s", wantTools, gotTools)
	}
}

// TestSubagentTool_TypeSystemPromptOverridesChildIdentity 验证类型自定义的
// SystemPrompt 成为子 agent 的身份 system prompt（替换子 runtime 的 identity 段），
// 而不是主 agent 的身份。这条测试守住"按类型定制子 agent 身份"的设计意图。
func TestSubagentTool_TypeSystemPromptOverridesChildIdentity(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{}

	sessionID := "test-session"
	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "you are the main assistant",
		EnabledBuiltinTools: []string{"read"},
		AgentTypes: []AgentType{{
			Name:         "reviewer",
			Description:  "代码审查",
			SystemPrompt: "先列出风险点，再给出结论",
		}},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()
	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "ping"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)
	res, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
		"name":        "reviewer",
		"instruction": "审查本次变更",
		"type":        "reviewer",
	})
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if !res.Success {
		t.Fatalf("expected subagent success, got: %s", res.Output)
	}

	if len(mm.calls) < 2 {
		t.Fatalf("expected at least 2 model calls, got %d", len(mm.calls))
	}
	childReq := mm.calls[len(mm.calls)-1]
	if childReq.System == mm.calls[0].System {
		t.Fatalf("child system prompt should not equal main identity:\nmain=%q\nchild=%q", mm.calls[0].System, childReq.System)
	}
	if !strings.Contains(childReq.System, "先列出风险点，再给出结论") {
		t.Fatalf("child system prompt missing type identity, got: %q", childReq.System)
	}
}

// TestSubagentTool_UnknownTypeFallsBackToDefault 验证类型名不存在时回退默认通用型
// （全量继承主工具集，subagent 系按下发隐藏契约剔除），派发不因选错类型而失败。
func TestSubagentTool_UnknownTypeFallsBackToDefault(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{}

	sessionID := "test-session"
	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "you are helpful",
		EnabledBuiltinTools: []string{"read", "write", "subagent"},
		CustomTools:         []tool.Tool{dummyCustomTool{}},
		AgentTypes: []AgentType{{
			Name:         "explorer",
			Description:  "只读搜索",
			AllowedTools: []string{"read"},
			SystemPrompt: "只读",
		}},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()
	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "ping"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)
	res, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
		"name":        "worker",
		"instruction": "干点活",
		"type":        "nonexistent-type",
	})
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if !res.Success {
		t.Fatalf("expected subagent success, got: %s", res.Output)
	}

	childReq := childRequest(mm.calls, "worker")
	if childReq == nil {
		t.Fatal("subagent runtime was not invoked")
	}
	childTools := toolNames(childReq.Tools)
	for _, want := range []string{"read", "write", "customEcho"} {
		if !hasTool(childTools, want) {
			t.Fatalf("default fallback should keep %q, got %v", want, childTools)
		}
	}
	if hasTool(childTools, subagentToolName) {
		t.Fatalf("child runtime should not expose subagent（下发隐藏）, got %v", childTools)
	}
	subtask := subtaskMessage(childReq, "worker")
	if strings.Contains(subtask, "只读") {
		t.Fatalf("unknown type should not inject explorer append prompt, got: %q", subtask)
	}
}

// TestSubagentTool_ChildKeepsMCPAndFullBuiltinTools 验证带 AllowedTools 的类型
// 派发时，MCP 工具与全部 builtin 工具都进入子请求：类型白名单已不再收窄任何工具面
// （MCP 工具过去就不被收窄，现在 builtin 同样不被收窄），子请求工具集与主请求
// （剔除 subagent 系下发隐藏工具）完全一致——任何收窄都会让 tools 前缀与主请求
// 分叉、KV 缓存落空。
func TestSubagentTool_ChildKeepsMCPAndFullBuiltinTools(t *testing.T) {
	origBase := patchedNewMCPClient
	origOpts := patchedNewMCPClientWithOptions
	patchedNewMCPClient = func(ctx context.Context, spec string, handler func(context.Context, *mcp.ClientSession)) (*mcp.ClientSession, error) {
		return newInMemoryMCPSession(t), nil
	}
	patchedNewMCPClientWithOptions = func(context.Context, string, tool.MCPServerOptions, func(context.Context, *mcp.ClientSession)) (*mcp.ClientSession, error) {
		return newInMemoryMCPSession(t), nil
	}
	t.Cleanup(func() {
		patchedNewMCPClient = origBase
		patchedNewMCPClientWithOptions = origOpts
	})

	ctx := context.Background()
	root := t.TempDir()
	mm := &recordingMockModel{}

	sessionID := "test-session"
	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         root,
		SystemPrompt:        "you are helpful",
		EnabledBuiltinTools: []string{"read", "write", "subagent"},
		MCPServers:          []string{"stdio://fake"},
		AgentTypes: []AgentType{{
			Name:         "explorer",
			Description:  "只读搜索",
			AllowedTools: []string{"read"},
		}},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()
	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "ping"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)
	res, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
		"name":        "explorer",
		"instruction": "use echo",
		"type":        "explorer",
	})
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if !res.Success {
		t.Fatalf("expected subagent success, got: %s", res.Output)
	}

	childReq := childRequest(mm.calls, "explorer")
	if childReq == nil {
		t.Fatal("subagent runtime was not invoked")
	}
	childTools := toolNames(childReq.Tools)
	for _, want := range []string{"echo", "write", "read"} {
		if !hasTool(childTools, want) {
			t.Fatalf("child runtime missing %q: 类型白名单不应收窄工具面, got %v", want, childTools)
		}
	}
	// 逐字节锁定子面 = 主面 - subagent 系；MCP 工具与全部 builtin 必须原样保留。
	gotTools, err := json.Marshal(childReq.Tools)
	if err != nil {
		t.Fatalf("marshal child tools: %v", err)
	}
	wantTools := wantChildToolsJSON(t, &mm.calls[0])
	if !bytes.Equal(wantTools, gotTools) {
		t.Fatalf("child tool set drifted from main-minus-subagent:\nwant=%s\ngot=%s", wantTools, gotTools)
	}
}

// writeAgentTypeFile 在项目 .agents/subagents/ 下写一个类型定义文件，返回项目根目录。
func writeAgentTypeFile(t *testing.T, filename, content string) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, ".agents", "subagents")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, filename), []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", filename, err)
	}
	return root
}

// TestSubagentTool_LoadsAgentTypeFiles 验证项目目录的类型定义文件被加载——
// 维护者不写代码即可新增团队类型，这是文件来源存在的意义。
func TestSubagentTool_LoadsAgentTypeFiles(t *testing.T) {
	root := writeAgentTypeFile(t, "explorer.md", `---
name: explorer
description: 只读搜索型，适合定位代码
allowed-tools:
  - read
  - grep
---

先定位再总结，不要修改任何文件。
`)

	st := newSubagentTool(Options{ProjectRoot: root})
	at := st.lookupAgentType("explorer")
	if at.Name != "explorer" {
		t.Fatalf("explorer type not loaded, got %+v", at)
	}
	if at.Description != "只读搜索型，适合定位代码" {
		t.Fatalf("description = %q", at.Description)
	}
	if len(at.AllowedTools) != 2 || at.AllowedTools[0] != "read" || at.AllowedTools[1] != "grep" {
		t.Fatalf("allowed tools = %v", at.AllowedTools)
	}
	if !strings.Contains(at.SystemPrompt, "先定位再总结") {
		t.Fatalf("system prompt = %q", at.SystemPrompt)
	}
	if !strings.Contains(st.Description(), "explorer") {
		t.Fatalf("Description should list file-loaded type, got: %s", st.Description())
	}
	// 类型名匹配大小写不敏感，与工具名比较风格一致。
	if got := st.lookupAgentType("EXPLORER"); got.Name != "explorer" {
		t.Fatalf("case-insensitive lookup failed, got %+v", got)
	}
}

// TestSubagentTool_ProgrammaticOverridesFileType 验证编程注册覆盖同名文件定义——
// 嵌入场景的显式配置优先于项目目录残留文件。
func TestSubagentTool_ProgrammaticOverridesFileType(t *testing.T) {
	root := writeAgentTypeFile(t, "explorer.md", `---
name: explorer
description: 文件版描述
---

文件版提示词。
`)

	st := newSubagentTool(Options{
		ProjectRoot: root,
		AgentTypes: []AgentType{{
			Name:         "explorer",
			Description:  "编程版描述",
			SystemPrompt: "编程版提示词。",
		}},
	})
	at := st.lookupAgentType("explorer")
	if at.Description != "编程版描述" {
		t.Fatalf("programmatic registration should override file definition, got %q", at.Description)
	}
	if !strings.Contains(at.SystemPrompt, "编程版提示词") {
		t.Fatalf("system prompt should come from programmatic registration, got %q", at.SystemPrompt)
	}
}

// TestSubagentTool_SkipsMalformedAgentTypeFile 验证坏定义文件被跳过且不影响其他
// 类型加载——单个文件写错不应让整个类型系统不可用。
func TestSubagentTool_SkipsMalformedAgentTypeFile(t *testing.T) {
	root := writeAgentTypeFile(t, "broken.md", `---
description: 没有 name 的坏文件
---
`)
	if err := os.WriteFile(filepath.Join(root, ".agents", "subagents", "good.md"), []byte(`---
name: reviewer
description: 审查型
---

审查要严格。
`), 0o644); err != nil {
		t.Fatalf("write good.md: %v", err)
	}

	st := newSubagentTool(Options{ProjectRoot: root})
	if got := st.lookupAgentType("reviewer"); got.Name != "reviewer" {
		t.Fatalf("good file should still load, got %+v", got)
	}
	if len(st.opts.AgentTypes) != 1 {
		t.Fatalf("only good file should produce a type, got %d: %+v", len(st.opts.AgentTypes), st.opts.AgentTypes)
	}
}

// TestSubagentTool_NoAgentTypesDir 验证没有类型目录时不产生任何类型，默认行为不变。
func TestSubagentTool_NoAgentTypesDir(t *testing.T) {
	st := newSubagentTool(Options{ProjectRoot: t.TempDir()})
	if len(st.opts.AgentTypes) != 0 {
		t.Fatalf("no dir should yield no types, got %+v", st.opts.AgentTypes)
	}
}

func newInMemoryMCPSession(t *testing.T) *mcp.ClientSession {
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	server := mcp.NewServer(&mcp.Implementation{Name: "subagent-mcp-server", Version: "test"}, nil)
	server.AddTool(&mcp.Tool{
		Name:        "echo",
		Description: "echo text",
		InputSchema: map[string]any{"type": "object"},
	}, func(_ context.Context, _ *mcpsdk.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil
	})

	serverCtx, serverCancel := context.WithCancel(context.Background())
	serverSession, err := server.Connect(serverCtx, serverTransport, nil)
	if err != nil {
		t.Fatalf("mcp server connect: %v", err)
	}
	t.Cleanup(func() {
		_ = serverSession.Close()
		serverCancel()
	})

	client := mcp.NewClient(&mcp.Implementation{Name: "subagent-mcp-client", Version: "test"}, nil)
	clientSession, err := client.Connect(context.Background(), clientTransport, nil)
	if err != nil {
		t.Fatalf("mcp client connect: %v", err)
	}
	t.Cleanup(func() { _ = clientSession.Close() })
	return clientSession
}

func TestSubagentTool_ChildRuntimeInheritsMCPServers(t *testing.T) {
	origBase := patchedNewMCPClient
	origOpts := patchedNewMCPClientWithOptions
	fake := func(context.Context, string, tool.MCPServerOptions, func(context.Context, *mcp.ClientSession)) (*mcp.ClientSession, error) {
		return newInMemoryMCPSession(t), nil
	}
	patchedNewMCPClient = func(ctx context.Context, spec string, handler func(context.Context, *mcp.ClientSession)) (*mcp.ClientSession, error) {
		return newInMemoryMCPSession(t), nil
	}
	patchedNewMCPClientWithOptions = fake
	t.Cleanup(func() {
		patchedNewMCPClient = origBase
		patchedNewMCPClientWithOptions = origOpts
	})

	ctx := context.Background()
	root := t.TempDir()
	mm := &recordingMockModel{}

	sessionID := "test-session"
	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         root,
		SystemPrompt:        "you are helpful",
		EnabledBuiltinTools: []string{"read", "subagent"},
		MCPServers:          []string{"stdio://fake"},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()

	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "ping"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)
	ctxWithSession := WithToolSessionID(ctx, sessionID)
	if _, err := st.Execute(ctxWithSession, map[string]any{
		"name":        "analyzer",
		"instruction": "use echo",
	}); err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}

	if len(mm.calls) < 2 {
		t.Fatalf("expected at least 2 model calls, got %d", len(mm.calls))
	}
	mainTools := toolNames(mm.calls[0].Tools)
	childTools := toolNames(mm.calls[len(mm.calls)-1].Tools)

	if !hasTool(mainTools, "echo") {
		t.Fatalf("main runtime missing mcp echo tool, got %v", mainTools)
	}
	if !hasTool(mainTools, "subagent") {
		t.Fatalf("main runtime missing subagent tool, got %v", mainTools)
	}
	if !hasTool(childTools, "echo") {
		t.Fatalf("child runtime missing mcp echo tool, got %v", childTools)
	}
	// 新契约：子 runtime 不下发 subagent 系工具（agent-tool-issues P5），
	// MCP 工具面照常继承。
	if hasTool(childTools, "subagent") {
		t.Fatalf("child runtime should not expose subagent tool, got %v", childTools)
	}
}

func TestSubagentTool_LogsToFile(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	logDir := filepath.Join(root, ".agents", "logs")
	mm := &recordingMockModel{}

	sessionID := "test-session"
	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         root,
		LogDir:              logDir,
		SystemPrompt:        "you are helpful",
		EnabledBuiltinTools: []string{"read"},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()

	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "ping"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)
	ctxWithSession := WithToolSessionID(ctx, sessionID)
	if _, err := st.Execute(ctxWithSession, map[string]any{
		"name":        "analyzer",
		"instruction": "summarize",
	}); err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}

	logPath := filepath.Join(logDir, fmt.Sprintf("agentsdk-%s.log", time.Now().Format("20060102")))
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read subagent log file %s: %v", logPath, err)
	}
	if !strings.Contains(string(data), "[subagent] 子 agent 执行成功") {
		t.Fatalf("subagent success log missing from %s:\n%s", logPath, string(data))
	}
}

// eventRecorder 并发安全地记录 SubagentStart/SubagentComplete 事件，供生命周期
// 事件测试观测 hooks 总线（参照 subagent_async_test.go 的模式）。异步路径的
// middleware 在子 goroutine 中执行，快照读取必须加锁。
type eventRecorder struct {
	mu     sync.Mutex
	events []hooks.Event
}

func (r *eventRecorder) middleware() hooks.Middleware {
	return func(next hooks.MiddlewareHandler) hooks.MiddlewareHandler {
		return func(ctx context.Context, evt hooks.Event) error {
			switch evt.Type {
			case hooks.SubagentStart, hooks.SubagentComplete:
				r.mu.Lock()
				r.events = append(r.events, evt)
				r.mu.Unlock()
			}
			return next(ctx, evt)
		}
	}
}

func (r *eventRecorder) snapshot() []hooks.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]hooks.Event(nil), r.events...)
}

// waitFor 等待至少记录到 n 条事件后返回快照；超时返回当前快照供断言失败信息使用。
func (r *eventRecorder) waitFor(n int, timeout time.Duration) []hooks.Event {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if got := r.snapshot(); len(got) >= n {
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
	return r.snapshot()
}

// TestSubagentTool_PublishesLifecycleEvents 验证同步派发的完整生命周期都进入
// hooks 总线：开始与成功各一发事件，载荷带齐主/子会话标识、类型名、耗时、输出长度。
// 这条测试守住的是平台侧的审计与监控入口——事件丢失或字段缺失时 tool 本身照常
// 工作，只有断言事件才能发现观测链断裂。mock 注入 10ms 睡眠，使耗时不依赖
// 时钟粒度也可稳定测得（见 recordingMockModel.delay 注释）。
func TestSubagentTool_PublishesLifecycleEvents(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{delay: 10 * time.Millisecond}

	recorder := &eventRecorder{}
	sessionID := "test-session"
	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "you are helpful",
		EnabledBuiltinTools: []string{"read"},
		AgentTypes:          []AgentType{{Name: "explorer", Description: "只读搜索型"}},
		HookMiddleware:      []hooks.Middleware{recorder.middleware()},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()

	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "ping"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)
	res, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
		"name":        "analyzer",
		"instruction": "summarize",
		"type":        "explorer",
	})
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if !res.Success {
		t.Fatalf("expected subagent success, got: %s", res.Output)
	}

	dataMap, ok := res.Data.(map[string]any)
	if !ok {
		t.Fatalf("subagent result data is not map[string]any: %T", res.Data)
	}
	subSessionID, _ := dataMap["sub_session_id"].(string)
	if subSessionID == "" {
		t.Fatal("missing sub_session_id in result data")
	}

	events := recorder.snapshot()
	if len(events) != 2 {
		t.Fatalf("lifecycle events = %d, want 2 (start+complete): %+v", len(events), events)
	}
	if events[0].Type != hooks.SubagentStart {
		t.Fatalf("first event type = %s, want SubagentStart", events[0].Type)
	}
	if events[0].SessionID != sessionID {
		t.Fatalf("start event session = %q, want main session %q", events[0].SessionID, sessionID)
	}
	startPayload, ok := events[0].Payload.(hooks.SubagentStartPayload)
	if !ok {
		t.Fatalf("start payload type = %T", events[0].Payload)
	}
	if startPayload.AgentID != subSessionID {
		t.Fatalf("start payload agent id = %q, want %q", startPayload.AgentID, subSessionID)
	}
	if startPayload.AgentType != "explorer" {
		t.Fatalf("start payload agent type = %q, want explorer", startPayload.AgentType)
	}

	if events[1].Type != hooks.SubagentComplete {
		t.Fatalf("second event type = %s, want SubagentComplete", events[1].Type)
	}
	if events[1].SessionID != sessionID {
		t.Fatalf("complete event session = %q, want main session %q", events[1].SessionID, sessionID)
	}
	completePayload, ok := events[1].Payload.(hooks.SubagentCompletePayload)
	if !ok {
		t.Fatalf("complete payload type = %T", events[1].Payload)
	}
	if completePayload.TaskID != subSessionID {
		t.Fatalf("complete payload task id = %q, want %q", completePayload.TaskID, subSessionID)
	}
	if completePayload.Status != "success" {
		t.Fatalf("complete payload status = %q, want success", completePayload.Status)
	}
	if completePayload.AgentType != "explorer" {
		t.Fatalf("complete payload agent type = %q, want explorer", completePayload.AgentType)
	}
	// 完成事件携带子 agent 的原始输出；工具结果 Output 在此基础上追加了
	// [sub_session_id: ...] 后缀（模型只能看 Output，id 必须出现在那里）。故二者
	// 不再全等，而是"工具结果以子 agent 原始输出为前缀"。
	if !strings.HasPrefix(res.Output, completePayload.Output) {
		t.Fatalf("complete payload output = %q, should be the prefix of tool result output %q", completePayload.Output, res.Output)
	}
	if strings.Contains(completePayload.Output, subSessionID) {
		t.Fatalf("complete payload output should be the sub-agent output only, without the tool-result id suffix: %q", completePayload.Output)
	}
	if completePayload.OutputLength != len(completePayload.Output) {
		t.Fatalf("complete payload output length = %d, want %d", completePayload.OutputLength, len(completePayload.Output))
	}
	if completePayload.Duration < 5*time.Millisecond {
		t.Fatalf("complete payload duration = %s, want >= 5ms（mock 睡眠 10ms，耗时应为实测值而非占位）", completePayload.Duration)
	}
}

// TestSubagentTool_PublishesFailureEvent 验证子 agent 执行失败时同样发出完成事件
// （Status=error 且带错误信息）——失败不能被静默吞掉，否则平台侧只能看到工具调用
// 失败，无从判断子 agent 内部发生了什么。
func TestSubagentTool_PublishesFailureEvent(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{}
	failingModel := &failingMockModel{recordingMockModel: mm, failAfter: 1}

	recorder := &eventRecorder{}
	sessionID := "test-session"
	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: failingModel},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "you are helpful",
		EnabledBuiltinTools: []string{"read"},
		HookMiddleware:      []hooks.Middleware{recorder.middleware()},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()

	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "ping"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)
	res, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
		"name":        "analyzer",
		"instruction": "this will fail",
	})
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if res.Success {
		t.Fatalf("expected failure when child runtime fails, got success: %s", res.Output)
	}

	events := recorder.snapshot()
	if len(events) != 2 {
		t.Fatalf("lifecycle events = %d, want 2 (start+complete): %+v", len(events), events)
	}
	payload, ok := events[1].Payload.(hooks.SubagentCompletePayload)
	if !ok {
		t.Fatalf("complete payload type = %T", events[1].Payload)
	}
	if payload.Status != "error" {
		t.Fatalf("failure event status = %q, want error", payload.Status)
	}
	if payload.Error == "" {
		t.Fatal("failure event missing error message")
	}
}

// TestSubagentTool_EventPublishFailureDoesNotAffectDispatch 验证事件发布失败时
// 派发结果与回传不受影响——观测链路故障不应让子 agent 任务本身失败。
func TestSubagentTool_EventPublishFailureDoesNotAffectDispatch(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{}

	breakPublish := func(next hooks.MiddlewareHandler) hooks.MiddlewareHandler {
		return func(ctx context.Context, evt hooks.Event) error {
			if evt.Type == hooks.SubagentStart || evt.Type == hooks.SubagentComplete {
				return errors.New("event bus unavailable")
			}
			return next(ctx, evt)
		}
	}

	sessionID := "test-session"
	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "you are helpful",
		EnabledBuiltinTools: []string{"read"},
		HookMiddleware:      []hooks.Middleware{breakPublish},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()

	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "ping"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)
	res, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
		"name":        "analyzer",
		"instruction": "summarize",
	})
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if !res.Success {
		t.Fatalf("dispatch should succeed despite event publish failure, got: %s", res.Output)
	}
	if res.Output == "" {
		t.Fatal("dispatch output missing")
	}
}

// gatedMockModel 从第 gateAt 次调用起阻塞，直到 release 关闭或 ctx 取消，
// 用于确定性地验证异步派发时序：Execute 先返回、子 agent 后执行。
type gatedMockModel struct {
	mu      sync.Mutex
	calls   int
	gateAt  int
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (m *gatedMockModel) Complete(ctx context.Context, req model.Request) (*model.Response, error) {
	m.mu.Lock()
	m.calls++
	n := m.calls
	m.mu.Unlock()
	if n >= m.gateAt {
		m.once.Do(func() { close(m.entered) })
		select {
		case <-m.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &model.Response{
		Message:    model.Message{Role: "assistant", Content: "async output"},
		StopReason: "end_turn",
	}, nil
}

func (m *gatedMockModel) CompleteStream(ctx context.Context, req model.Request, cb model.StreamHandler) error {
	resp, err := m.Complete(ctx, req)
	if err != nil {
		return err
	}
	if cb != nil {
		if err := cb(model.StreamResult{Final: true, Response: resp}); err != nil {
			return err
		}
	}
	return nil
}

// TestSubagentTool_AsyncDispatchReturnsImmediately 验证后台派发不阻塞当前对话：
// Execute 在子 agent 尚未产出结果时即返回（含任务标识），子 agent 放行后经事件
// 总线回报成功，载荷契约与同步路径一致。这条测试守住的是 IM 场景首响延迟不被
// 长耗时子任务拖住这一核心收益。
func TestSubagentTool_AsyncDispatchReturnsImmediately(t *testing.T) {
	ctx := context.Background()
	gm := &gatedMockModel{gateAt: 2, entered: make(chan struct{}), release: make(chan struct{})}
	recorder := &eventRecorder{}

	sessionID := "test-session"
	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: gm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "you are helpful",
		EnabledBuiltinTools: []string{"read"},
		HookMiddleware:      []hooks.Middleware{recorder.middleware()},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()

	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "ping"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)

	type execOutcome struct {
		res *tool.ToolResult
		err error
	}
	execDone := make(chan execOutcome, 1)
	go func() {
		res, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
			"name":        "analyzer",
			"instruction": "long running task",
			"background":  true,
		})
		execDone <- execOutcome{res: res, err: err}
	}()

	var res *tool.ToolResult
	select {
	case outcome := <-execDone:
		if outcome.err != nil {
			t.Fatalf("Execute returned error: %v", outcome.err)
		}
		res = outcome.res
	case <-time.After(5 * time.Second):
		t.Fatal("async Execute blocked waiting for child result")
	}
	if !res.Success {
		t.Fatalf("expected async dispatch success, got: %s", res.Output)
	}
	data, ok := res.Data.(map[string]any)
	if !ok {
		t.Fatalf("result data is not map[string]any: %T", res.Data)
	}
	if data["async"] != true {
		t.Fatalf("async flag missing in result data: %+v", data)
	}
	subSessionID, _ := data["sub_session_id"].(string)
	if subSessionID == "" {
		t.Fatal("async dispatch missing sub_session_id")
	}
	if !strings.Contains(res.Output, subSessionID) {
		t.Fatalf("async output missing task id %q: %s", subSessionID, res.Output)
	}

	// 子 agent 此刻应在后台阻塞于 model 调用；放行后应收到成功完成事件。
	select {
	case <-gm.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("async child never started")
	}
	close(gm.release)

	events := recorder.waitFor(2, 2*time.Second)
	if len(events) != 2 {
		t.Fatalf("lifecycle events = %d, want 2: %+v", len(events), events)
	}
	payload, ok := events[1].Payload.(hooks.SubagentCompletePayload)
	if !ok {
		t.Fatalf("complete payload type = %T", events[1].Payload)
	}
	if payload.Status != "success" {
		t.Fatalf("async complete status = %q, want success", payload.Status)
	}
	if payload.TaskID != subSessionID {
		t.Fatalf("async complete task id = %q, want %q", payload.TaskID, subSessionID)
	}
	if payload.Output != "async output" || payload.OutputLength != len("async output") {
		t.Fatalf("async complete payload = %+v", payload)
	}
}

// TestSubagentTool_AsyncFailureEvent 验证异步子 agent 执行失败时同样发出失败
// 事件且带错误信息——后台路径的失败不能被静默吞掉。
func TestSubagentTool_AsyncFailureEvent(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{}
	failingModel := &failingMockModel{recordingMockModel: mm, failAfter: 1}
	recorder := &eventRecorder{}

	sessionID := "test-session"
	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: failingModel},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "you are helpful",
		EnabledBuiltinTools: []string{"read"},
		HookMiddleware:      []hooks.Middleware{recorder.middleware()},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()

	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "ping"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)
	res, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
		"name":        "analyzer",
		"instruction": "this will fail",
		"background":  true,
	})
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if !res.Success {
		t.Fatalf("async dispatch should report accepted, got: %s", res.Output)
	}

	events := recorder.waitFor(2, 2*time.Second)
	if len(events) != 2 {
		t.Fatalf("lifecycle events = %d, want 2: %+v", len(events), events)
	}
	payload, ok := events[1].Payload.(hooks.SubagentCompletePayload)
	if !ok {
		t.Fatalf("complete payload type = %T", events[1].Payload)
	}
	if payload.Status != "error" {
		t.Fatalf("async failure status = %q, want error", payload.Status)
	}
	if payload.Error == "" {
		t.Fatal("async failure event missing error message")
	}
}

// TestSubagentTool_AsyncShutdownOnRuntimeClose 验证主 Runtime 关闭时在途的异步
// 子任务被取消且 Close 不挂死——否则进程退出时会泄漏 goroutine，IM 服务重启时
// 表现为主进程卡住。
func TestSubagentTool_AsyncShutdownOnRuntimeClose(t *testing.T) {
	ctx := context.Background()
	gm := &gatedMockModel{gateAt: 2, entered: make(chan struct{}), release: make(chan struct{})}
	recorder := &eventRecorder{}

	sessionID := "test-session"
	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: gm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "you are helpful",
		EnabledBuiltinTools: []string{"read"},
		HookMiddleware:      []hooks.Middleware{recorder.middleware()},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}

	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "ping"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)
	res, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
		"name":        "analyzer",
		"instruction": "long running task",
		"background":  true,
	})
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if !res.Success {
		t.Fatalf("expected async dispatch success, got: %s", res.Output)
	}

	select {
	case <-gm.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("async child never started")
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- mainRT.Close() }()
	select {
	case <-closeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Close blocked on in-flight async task")
	}

	// 任务被取消后应发出失败事件，失败不静默。
	events := recorder.waitFor(2, 2*time.Second)
	if len(events) != 2 {
		t.Fatalf("lifecycle events = %d, want 2: %+v", len(events), events)
	}
	payload, ok := events[1].Payload.(hooks.SubagentCompletePayload)
	if !ok {
		t.Fatalf("complete payload type = %T", events[1].Payload)
	}
	if payload.Status != "error" {
		t.Fatalf("cancelled task status = %q, want error", payload.Status)
	}
	if payload.Error == "" {
		t.Fatal("cancelled task event missing error message")
	}
}

// TestSubagentTool_ConcurrentAsyncDispatchesAreIsolated 验证并发后台派发各自
// 隔离：子会话标识唯一，各自的子 history 只包含自己的 [Subtask] 消息——
// 并行任务之间串数据会让多个子 agent 互相污染上下文。
func TestSubagentTool_ConcurrentAsyncDispatchesAreIsolated(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{}
	recorder := &eventRecorder{}

	sessionID := "test-session"
	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "you are helpful",
		EnabledBuiltinTools: []string{"read"},
		HookMiddleware:      []hooks.Middleware{recorder.middleware()},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()

	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "ping"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)

	resA, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
		"name":        "alpha",
		"instruction": "task-alpha",
		"background":  true,
	})
	if err != nil {
		t.Fatalf("Execute alpha returned error: %v", err)
	}
	resB, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
		"name":        "beta",
		"instruction": "task-beta",
		"background":  true,
	})
	if err != nil {
		t.Fatalf("Execute beta returned error: %v", err)
	}

	subA, _ := resA.Data.(map[string]any)["sub_session_id"].(string)
	subB, _ := resB.Data.(map[string]any)["sub_session_id"].(string)
	if subA == "" || subB == "" {
		t.Fatalf("missing sub session ids: %q %q", subA, subB)
	}
	if subA == subB {
		t.Fatalf("concurrent dispatches reused sub session id: %s", subA)
	}

	events := recorder.waitFor(4, 3*time.Second)
	if len(events) != 4 {
		t.Fatalf("lifecycle events = %d, want 4: %+v", len(events), events)
	}

	var alphaReq, betaReq *model.Request
	for i := range mm.calls {
		if subtaskMessage(&mm.calls[i], "alpha") != "" {
			alphaReq = &mm.calls[i]
		}
		if subtaskMessage(&mm.calls[i], "beta") != "" {
			betaReq = &mm.calls[i]
		}
	}
	if alphaReq == nil || betaReq == nil {
		t.Fatal("both children should have been invoked")
	}
	alphaSubtask := subtaskMessage(alphaReq, "alpha")
	betaSubtask := subtaskMessage(betaReq, "beta")
	if !strings.Contains(alphaSubtask, "task-alpha") || subtaskMessage(alphaReq, "beta") != "" {
		t.Fatalf("alpha child history not isolated: %q", alphaSubtask)
	}
	if !strings.Contains(betaSubtask, "task-beta") || subtaskMessage(betaReq, "alpha") != "" {
		t.Fatalf("beta child history not isolated: %q", betaSubtask)
	}
}

// subtaskMessage 返回请求中属于指定子任务的 [Subtask] 消息内容，不存在时返回空串。
// [Subtask] 消息位于 fork 历史的末尾、子 agent 自身 prompt 之前，不在最后一条。
func subtaskMessage(req *model.Request, name string) string {
	for _, msg := range req.Messages {
		if strings.Contains(msg.Content, "[Subtask] "+name+":") {
			return msg.Content
		}
	}
	return ""
}

// childRequest 返回第一条携带 "[Subtask] <name>:" 消息的模型请求，即该名字
// 子 agent 的真实子请求。隔离上下文后子请求只有一条 delegation 消息，恒短于
// 主请求，不能用"最长消息请求"启发式定位——那会恒选主请求、子请求断言落空。
func childRequest(calls []model.Request, name string) *model.Request {
	for i := range calls {
		if subtaskMessage(&calls[i], name) != "" {
			return &calls[i]
		}
	}
	return nil
}

// wantChildToolsJSON 返回主请求工具面剔除 subagent 系四工具后的 JSON 编码，
// 作为子请求工具面的逐字节预期（现行契约：注册保留、下发隐藏、Execute 拒绝兜底）。
func wantChildToolsJSON(t *testing.T, mainReq *model.Request) []byte {
	t.Helper()
	var mainWithoutSubagent []model.ToolDefinition
	for _, def := range mainReq.Tools {
		if strings.EqualFold(def.Name, subagentToolName) ||
			strings.EqualFold(def.Name, subagentStatusToolName) ||
			strings.EqualFold(def.Name, subagentStopToolName) ||
			strings.EqualFold(def.Name, subagentOutputToolName) {
			continue
		}
		mainWithoutSubagent = append(mainWithoutSubagent, def)
	}
	b, err := json.Marshal(mainWithoutSubagent)
	if err != nil {
		t.Fatalf("marshal expected child tools: %v", err)
	}
	return b
}

// requestContent 把请求的全部消息内容（正文 + tool 执行结果）拼接成一个字符串，
// 供跨消息断言检索。tool 结果只存在于 ToolCalls[].Result，不拼进来会漏掉工具
// 回传内容（如 subagent no-op 的拒绝文案）。
func requestContent(req *model.Request) string {
	var b strings.Builder
	for _, msg := range req.Messages {
		b.WriteString(msg.Content)
		b.WriteString("\n")
		for _, call := range msg.ToolCalls {
			b.WriteString(call.Result)
			b.WriteString("\n")
		}
	}
	return b.String()
}

// TestSubagentTool_ResumeCarriesPriorHistory 验证携带子会话标识追问时，子 agent
// 带着此前完整工作记忆续跑：追问请求同时包含第一轮与第二轮的 [Subtask] 指令，
// 复用同一子会话标识，且主会话历史不被污染。这条测试守住的是"追问=接续而非
// 重开"——若续跑退化成重新 fork 主上下文，token 被浪费、此前的分析脉络丢失，
// 只有比对两轮指令是否同处一个请求才能发现。
func TestSubagentTool_ResumeCarriesPriorHistory(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{}

	sessionID := "test-session"
	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "you are helpful",
		EnabledBuiltinTools: []string{"read"},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()

	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "ping"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)
	ctxWithSession := WithToolSessionID(ctx, sessionID)

	res1, err := st.Execute(ctxWithSession, map[string]any{
		"name":        "analyzer",
		"instruction": "第一轮分析",
	})
	if err != nil {
		t.Fatalf("first Execute returned error: %v", err)
	}
	if !res1.Success {
		t.Fatalf("expected first dispatch success, got: %s", res1.Output)
	}
	data1, ok := res1.Data.(map[string]any)
	if !ok {
		t.Fatalf("first result data is not map[string]any: %T", res1.Data)
	}
	subSessionID, _ := data1["sub_session_id"].(string)
	if subSessionID == "" {
		t.Fatal("first dispatch missing sub_session_id")
	}

	mainBefore, _ := mainRT.SessionHistory(sessionID)

	res2, err := st.Execute(ctxWithSession, map[string]any{
		"name":           "analyzer",
		"instruction":    "第二轮追问",
		"sub_session_id": subSessionID,
	})
	if err != nil {
		t.Fatalf("resume Execute returned error: %v", err)
	}
	if !res2.Success {
		t.Fatalf("expected resume success, got: %s", res2.Output)
	}
	data2, ok := res2.Data.(map[string]any)
	if !ok {
		t.Fatalf("resume result data is not map[string]any: %T", res2.Data)
	}
	if got, _ := data2["sub_session_id"].(string); got != subSessionID {
		t.Fatalf("resume reused different sub session id: got %q, want %q", got, subSessionID)
	}

	// 追问的子请求（最后一次 model 调用）必须同时带着两轮子任务指令。
	resumeReq := mm.calls[len(mm.calls)-1]
	joined := requestContent(&resumeReq)
	for _, want := range []string{
		"[Subtask] analyzer: 第一轮分析",
		"[Subtask] analyzer: 第二轮追问",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("resume request missing %q, got:\n%s", want, joined)
		}
	}

	// 多轮追问不污染主会话历史。
	mainAfter, _ := mainRT.SessionHistory(sessionID)
	if len(mainAfter) != len(mainBefore) {
		t.Fatalf("main history mutated by resume: before=%d after=%d", len(mainBefore), len(mainAfter))
	}
}

// TestSubagentTool_ResumeRejectsForeignSubSessionID 验证归属校验：别的会话派发的
// 子会话标识、以及本会话从未派发过的合法格式标识，都必须被明确拒绝，且不派发任何
// 子 agent。这条测试守住的是跨会话隔离——丢了它，一个会话就能读到另一个会话
// 子 agent 的工作记忆。
func TestSubagentTool_ResumeRejectsForeignSubSessionID(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{}

	sessionID := "test-session"
	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "you are helpful",
		EnabledBuiltinTools: []string{"read"},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()

	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "ping"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)

	res1, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
		"name":        "analyzer",
		"instruction": "分析",
	})
	if err != nil {
		t.Fatalf("first Execute returned error: %v", err)
	}
	if !res1.Success {
		t.Fatalf("expected first dispatch success, got: %s", res1.Output)
	}
	data1, _ := res1.Data.(map[string]any)
	subSessionID, _ := data1["sub_session_id"].(string)

	callsBefore := len(mm.calls)

	// 别的会话携带本会话派发的子会话标识 → 拒绝。
	res2, err := st.Execute(WithToolSessionID(ctx, "other-session"), map[string]any{
		"name":           "analyzer",
		"instruction":    "追问",
		"sub_session_id": subSessionID,
	})
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if res2.Success {
		t.Fatal("expected rejection for foreign sub session id, got success")
	}
	if !strings.Contains(res2.Output, "不属于当前会话") {
		t.Fatalf("foreign rejection message unclear: %q", res2.Output)
	}

	// 格式合法但本会话未派发过的标识 → 拒绝。
	res3, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
		"name":           "analyzer",
		"instruction":    "追问",
		"sub_session_id": "test-session-sub-00000000-0000-0000-0000-000000000000",
	})
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if res3.Success {
		t.Fatal("expected rejection for unknown sub session id, got success")
	}
	if !strings.Contains(res3.Output, "找不到子会话") {
		t.Fatalf("unknown-id rejection message unclear: %q", res3.Output)
	}

	if len(mm.calls) != callsBefore {
		t.Fatalf("rejected resume should not dispatch a sub agent: calls before=%d after=%d", callsBefore, len(mm.calls))
	}
}

// TestSubagentTool_ResumeKeepsTypeConfig 验证追问派发的类型配置与首次派发一致：
// 不传 type 参数时沿用首次的类型（追加提示词与拒绝换型），显式传同名类型也被
// 接受；system prompt 与工具面同样不漂移。这条测试守住恢复链上的类型语义——
// 追加提示词必须随缓存类型一起沿用；工具面则与主 agent 全量一致（白名单不再
// 收窄），且追问各轮之间不得漂移。
func TestSubagentTool_ResumeKeepsTypeConfig(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{}

	sessionID := "test-session"
	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "you are helpful",
		EnabledBuiltinTools: []string{"read", "write", "subagent"},
		CustomTools:         []tool.Tool{dummyCustomTool{}},
		AgentTypes: []AgentType{
			{Name: "explorer", Description: "只读搜索型", AllowedTools: []string{"read"}, SystemPrompt: "只做只读检索"},
			{Name: "writer", Description: "写入型", AllowedTools: []string{"write"}},
		},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()

	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "ping"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)
	ctxWithSession := WithToolSessionID(ctx, sessionID)

	res1, err := st.Execute(ctxWithSession, map[string]any{
		"name":        "explorer",
		"instruction": "第一轮检索",
		"type":        "explorer",
	})
	if err != nil {
		t.Fatalf("first Execute returned error: %v", err)
	}
	if !res1.Success {
		t.Fatalf("expected first dispatch success, got: %s", res1.Output)
	}
	data1, _ := res1.Data.(map[string]any)
	subSessionID, _ := data1["sub_session_id"].(string)

	// 追问不传 type：沿用首次派发的 explorer 类型（追加提示词）。
	res2, err := st.Execute(ctxWithSession, map[string]any{
		"name":           "explorer",
		"instruction":    "追问一",
		"sub_session_id": subSessionID,
	})
	if err != nil || !res2.Success {
		t.Fatalf("resume Execute failed: err=%v res=%+v", err, res2)
	}

	// 追问显式传同名类型：同样被接受，配置不变。
	res3, err := st.Execute(ctxWithSession, map[string]any{
		"name":           "explorer",
		"instruction":    "追问二",
		"sub_session_id": subSessionID,
		"type":           "explorer",
	})
	if err != nil || !res3.Success {
		t.Fatalf("resume Execute with same type failed: err=%v res=%+v", err, res3)
	}

	firstReq := mm.calls[1]
	resumeReq := mm.calls[2]
	sameTypeReq := mm.calls[3]

	firstTools := strings.Join(toolNames(firstReq.Tools), ",")
	resumeTools := strings.Join(toolNames(resumeReq.Tools), ",")
	sameTypeTools := strings.Join(toolNames(sameTypeReq.Tools), ",")
	if resumeTools != firstTools || sameTypeTools != firstTools {
		t.Fatalf("resume tool face drifted: first=%q resume=%q sameType=%q", firstTools, resumeTools, sameTypeTools)
	}
	// 白名单不再收窄：追问请求带全量常规工具（含 customEcho），与首次派发逐项
	// 一致；subagent 系在子会话内一律不下发（agent-tool-issues P5）；类型配置
	// 的沿用体现在追加提示词上（见下）。
	for _, want := range []string{"read", "write", "customEcho"} {
		if !hasTool(toolNames(resumeReq.Tools), want) {
			t.Fatalf("resume request missing %q: %v", want, toolNames(resumeReq.Tools))
		}
	}
	if hasTool(toolNames(resumeReq.Tools), subagentToolName) {
		t.Fatalf("resume request should not expose subagent: %v", toolNames(resumeReq.Tools))
	}

	// 类型的身份 system prompt 随缓存类型一起沿用。
	if !strings.Contains(resumeReq.System, "只做只读检索") {
		t.Fatalf("resume request system missing cached type identity:\n%s", resumeReq.System)
	}

	// system prompt 与首次派发一致（沿用缓存的类型身份），且不同于主 runtime 身份。
	if resumeReq.System != firstReq.System {
		t.Fatalf("resume system prompt drifted from first dispatch: resume=%q first=%q", resumeReq.System, firstReq.System)
	}
	if resumeReq.System == mm.calls[0].System {
		t.Fatalf("resume system prompt should not equal main identity: %q", resumeReq.System)
	}
}

// TestSubagentTool_ResumeRejectsTypeMismatch 验证追问时显式传入与首次派发不同的
// 类型会被拒绝。类型决定工具白名单，追问换型等于悄悄改写子 agent 的权限面，
// 必须显式报错而非静默切换。
func TestSubagentTool_ResumeRejectsTypeMismatch(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{}

	sessionID := "test-session"
	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "you are helpful",
		EnabledBuiltinTools: []string{"read", "write"},
		AgentTypes: []AgentType{
			{Name: "explorer", Description: "只读搜索型", AllowedTools: []string{"read"}},
			{Name: "writer", Description: "写入型", AllowedTools: []string{"write"}},
		},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()

	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "ping"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)

	res1, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
		"name":        "explorer",
		"instruction": "第一轮检索",
		"type":        "explorer",
	})
	if err != nil {
		t.Fatalf("first Execute returned error: %v", err)
	}
	data1, _ := res1.Data.(map[string]any)
	subSessionID, _ := data1["sub_session_id"].(string)

	callsBefore := len(mm.calls)

	res2, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
		"name":           "explorer",
		"instruction":    "追问",
		"sub_session_id": subSessionID,
		"type":           "writer",
	})
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if res2.Success {
		t.Fatal("expected rejection for type mismatch on resume, got success")
	}
	if !strings.Contains(res2.Output, "不一致") {
		t.Fatalf("type-mismatch rejection message unclear: %q", res2.Output)
	}
	if len(mm.calls) != callsBefore {
		t.Fatalf("rejected resume should not dispatch a sub agent: calls before=%d after=%d", callsBefore, len(mm.calls))
	}
}

// TestSubagentTool_CloseClearsSubSessionCache 验证主 Runtime 关闭后子会话缓存被
// 清理：此前可追问的子会话标识立即失效，且不会借机关出新的子 runtime。这条测试
// 守住的是缓存生命周期——缓存若活得比主 runtime 久，就是跨实例的内存泄漏与
// 上下文错认。
func TestSubagentTool_CloseClearsSubSessionCache(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{}

	sessionID := "test-session"
	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "you are helpful",
		EnabledBuiltinTools: []string{"read"},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}

	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "ping"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)

	res1, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
		"name":        "analyzer",
		"instruction": "分析",
	})
	if err != nil {
		t.Fatalf("first Execute returned error: %v", err)
	}
	data1, _ := res1.Data.(map[string]any)
	subSessionID, _ := data1["sub_session_id"].(string)

	if err := mainRT.Close(); err != nil {
		t.Fatalf("close main runtime: %v", err)
	}

	callsBefore := len(mm.calls)

	res2, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
		"name":           "analyzer",
		"instruction":    "追问",
		"sub_session_id": subSessionID,
	})
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if res2.Success {
		t.Fatal("expected resume to fail after main runtime close")
	}
	if !strings.Contains(res2.Output, "找不到子会话") {
		t.Fatalf("post-close rejection message unclear: %q", res2.Output)
	}
	if len(mm.calls) != callsBefore {
		t.Fatalf("post-close resume dispatched a sub agent: calls before=%d after=%d", callsBefore, len(mm.calls))
	}
}

// TestRuntimeClearSubagentSession 验证显式清理入口：清除后该子会话不可追问，
// 重复清除与空标识安全返回 false，且不派发任何子 agent。
func TestRuntimeClearSubagentSession(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{}

	sessionID := "test-session"
	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "you are helpful",
		EnabledBuiltinTools: []string{"read"},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()

	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "ping"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)

	res1, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
		"name":        "analyzer",
		"instruction": "分析",
	})
	if err != nil {
		t.Fatalf("first Execute returned error: %v", err)
	}
	data1, _ := res1.Data.(map[string]any)
	subSessionID, _ := data1["sub_session_id"].(string)

	if !mainRT.ClearSubagentSession(subSessionID) {
		t.Fatal("ClearSubagentSession returned false for a cached sub session")
	}
	if mainRT.ClearSubagentSession(subSessionID) {
		t.Fatal("second ClearSubagentSession should return false")
	}
	if mainRT.ClearSubagentSession("") {
		t.Fatal("ClearSubagentSession with empty id should return false")
	}

	callsBefore := len(mm.calls)

	res2, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
		"name":           "analyzer",
		"instruction":    "追问",
		"sub_session_id": subSessionID,
	})
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if res2.Success {
		t.Fatal("expected resume to fail after explicit clear")
	}
	if !strings.Contains(res2.Output, "找不到子会话") {
		t.Fatalf("post-clear rejection message unclear: %q", res2.Output)
	}
	if len(mm.calls) != callsBefore {
		t.Fatalf("rejected resume should not dispatch a sub agent: calls before=%d after=%d", callsBefore, len(mm.calls))
	}
}

// subagentDeltaModel 是一个按请求路由的流式 mock：含 [Subtask] 的请求来自子
// runtime，产出子 agent 的 delta；其余请求来自主 runtime——首次产出 subagent 工具
// 调用，之后产出主 agent 的 delta。用于验证子 agent 的流式输出不会混入主事件流。
type subagentDeltaModel struct {
	mu    sync.Mutex
	calls int
}

func (m *subagentDeltaModel) Complete(ctx context.Context, req model.Request) (*model.Response, error) {
	m.mu.Lock()
	m.calls++
	idx := m.calls
	m.mu.Unlock()
	return m.response(req, idx), nil
}

func (m *subagentDeltaModel) response(req model.Request, idx int) *model.Response {
	if hasSubtaskRequest(req) {
		return &model.Response{
			Message:    model.Message{Role: "assistant", Content: "CHILD_FINAL"},
			StopReason: "end_turn",
		}
	}
	if idx == 1 {
		return &model.Response{
			Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
				ID: "call-1", Name: subagentToolName,
				Arguments: map[string]any{"name": "child", "instruction": "do it"},
			}}},
			StopReason: "tool_use",
		}
	}
	return &model.Response{
		Message:    model.Message{Role: "assistant", Content: "MAIN_FINAL"},
		StopReason: "end_turn",
	}
}

func (m *subagentDeltaModel) CompleteStream(ctx context.Context, req model.Request, cb model.StreamHandler) error {
	m.mu.Lock()
	m.calls++
	idx := m.calls
	m.mu.Unlock()
	resp := m.response(req, idx)
	if cb == nil {
		return nil
	}
	switch {
	case hasSubtaskRequest(req):
		if err := cb(model.StreamResult{Delta: "CHILD_DELTA"}); err != nil {
			return err
		}
	case idx != 1:
		if err := cb(model.StreamResult{Delta: "MAIN_DELTA"}); err != nil {
			return err
		}
	}
	return cb(model.StreamResult{Final: true, Response: resp})
}

func hasSubtaskRequest(req model.Request) bool {
	for _, msg := range req.Messages {
		if strings.Contains(msg.Content, "[Subtask]") {
			return true
		}
	}
	return false
}

type subagentDeltaFactory struct{ m model.Model }

func (f subagentDeltaFactory) Model(context.Context) (model.Model, error) { return f.m, nil }

// TestSubagentTool_ChildStreamDoesNotLeakIntoMainStream 验证主会话用 RunStream 派发
// 子 agent 时，子 agent 的流式 delta 不会混入主事件流。子 agent 在隔离 context 中
// 运行（流式出口被置为 no-op），用户可见的主回复只含主 agent 文本。若有人把主会话的
// 流式出口原样传给子 runtime，这里会观察到子 agent 的 delta。
func TestSubagentTool_ChildStreamDoesNotLeakIntoMainStream(t *testing.T) {
	m := &subagentDeltaModel{}
	rt, err := New(context.Background(), Options{
		ModelFactory:        subagentDeltaFactory{m: m},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "main",
		EnabledBuiltinTools: []string{"read", "subagent"},
		AutoCompact:         CompactConfig{Enabled: false},
	})
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer rt.Close()

	ch, err := rt.RunStream(context.Background(), Request{SessionID: "s", Prompt: "go"})
	if err != nil {
		t.Fatalf("RunStream: %v", err)
	}
	var deltas []string
	for ev := range ch {
		if ev.Delta != nil {
			deltas = append(deltas, ev.Delta.Text)
		}
	}
	if len(deltas) == 0 {
		t.Fatal("main stream produced no deltas")
	}
	joined := strings.Join(deltas, "")
	if !strings.Contains(joined, "MAIN_DELTA") {
		t.Fatalf("main stream missing main agent delta, got: %v", deltas)
	}
	if strings.Contains(joined, "CHILD_DELTA") {
		t.Fatalf("sub-agent delta leaked into main stream: %v", deltas)
	}
}

// TestSubagentTool_CompletionHandlerReceivesIsolatedHistory 验证宿主注册的
// SubagentCompletionHandler 在子 agent 完成后被调用一次，且携带的是子会话自身的
// 隔离历史（含 [Subtask]、不含主会话内容），并带上子会话标识。这条测试守住
// "宿主能拿到完整子会话上下文用于排查"这一意图：若回调退化为只给主会话历史、
// 或漏带标识，外层就无法把子会话单独落盘。
func TestSubagentTool_CompletionHandlerReceivesIsolatedHistory(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{}

	sessionID := "test-session"
	var got []SubagentCompletion
	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "you are a helpful assistant",
		EnabledBuiltinTools: []string{"read"},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "MAIN_SECRET"}}, nil
			}
			return nil, nil
		},
		AutoCompact:               CompactConfig{Enabled: false},
		SubagentCompletionHandler: func(c SubagentCompletion) { got = append(got, c) },
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()

	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "ping"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)
	res, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
		"name":        "analyzer",
		"instruction": "summarize",
	})
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if !res.Success {
		t.Fatalf("expected subagent success, got: %s", res.Output)
	}

	if len(got) != 1 {
		t.Fatalf("expected exactly 1 completion callback, got %d", len(got))
	}
	c := got[0]
	if c.MainSessionID != sessionID {
		t.Fatalf("completion main session = %q, want %q", c.MainSessionID, sessionID)
	}
	if c.SubSessionID == "" || c.SubSessionID == sessionID {
		t.Fatalf("completion sub session id invalid: %q", c.SubSessionID)
	}
	if c.Name != "analyzer" {
		t.Fatalf("completion name = %q, want analyzer", c.Name)
	}
	if c.Err != nil {
		t.Fatalf("completion err = %v, want nil", c.Err)
	}
	if len(c.History) == 0 {
		t.Fatal("completion history is empty")
	}
	var joined strings.Builder
	for _, m := range c.History {
		joined.WriteString(m.Content)
	}
	if !strings.Contains(joined.String(), "[Subtask] analyzer") {
		t.Fatalf("completion history missing delegation message: %q", joined.String())
	}
	if strings.Contains(joined.String(), "MAIN_SECRET") {
		t.Fatalf("completion history leaked main session content: %q", joined.String())
	}
}

// TestSubagentTool_CompletionHandlerFiresOnFailure 验证子 agent 执行失败时回调
// 依然触发且带错误——失败的子会话恰恰是最需要排查的对象，漏掉它等于丢掉了
// 最有价值的诊断信息。
func TestSubagentTool_CompletionHandlerFiresOnFailure(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{}
	failingModel := &failingMockModel{recordingMockModel: mm, failAfter: 1}

	sessionID := "test-session"
	var got []SubagentCompletion
	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: failingModel},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "you are a helpful assistant",
		EnabledBuiltinTools: []string{"read"},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact:               CompactConfig{Enabled: false},
		SubagentCompletionHandler: func(c SubagentCompletion) { got = append(got, c) },
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()

	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "ping"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)
	res, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
		"name":        "analyzer",
		"instruction": "this will fail",
	})
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if res.Success {
		t.Fatalf("expected failure, got success: %s", res.Output)
	}
	if len(got) != 1 {
		t.Fatalf("expected exactly 1 completion callback on failure, got %d", len(got))
	}
	if got[0].Err == nil {
		t.Fatal("completion err = nil, want non-nil on failure")
	}
}

// fixedStopModel 每次调用都返回相同 content+stop_reason：用于测试"撞输出上限
// 仍空收尾"的场景（reasoning 模型面对整批大生成的极端形态）。
type fixedStopModel struct {
	calls   int
	content string
	stop    string
}

func (m *fixedStopModel) Complete(context.Context, model.Request) (*model.Response, error) {
	return nil, errors.New("unexpected non-streaming call")
}

func (m *fixedStopModel) CompleteStream(_ context.Context, _ model.Request, cb model.StreamHandler) error {
	m.calls++
	return cb(model.StreamResult{Final: true, Response: &model.Response{
		Message:    model.Message{Role: "assistant", Content: m.content},
		StopReason: m.stop,
	}})
}

// TestSubagentTool_EmptyOutputTruncationFailsDispatch 验证意图：reasoning 模型
// （思考与输出共享单次 max_tokens）面对整批大生成时会把预算烧在思考流上，子 agent
// 收尾时无文本无工具调用，Run 不报错、仓库零改动，父回合却收到"成功+空报告"
// （空转假成功）。完整链路应为：单次调用撞输出上限截断（SDK 不再自动升档重试，
// 输出预算归宿主管理）→ runLoop 返回截断响应 → dispatch 把"输出预算耗尽 + 空输出"
// 判为失败，让父回合可感知、可重试；若业务语义变化（例如允许子 agent 静默完成），
// 这条测试应当挂起提示重新审视。
func TestSubagentTool_EmptyOutputTruncationFailsDispatch(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	mm := &fixedStopModel{content: "", stop: "length"}
	var captured SubagentCompletion
	opts := Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "main",
		EnabledBuiltinTools: []string{"read"},
		AutoCompact:         CompactConfig{Enabled: false},
		SubagentCompletionHandler: func(c SubagentCompletion) {
			captured = c
		},
	}
	rt, err := New(ctx, opts)
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	defer rt.Close()

	st := newSubagentTool(opts)
	st.bindRuntime(rt)
	res, err := st.Execute(WithToolSessionID(ctx, "s"), map[string]any{
		"name":        "child",
		"instruction": "干活",
	})
	// subagentTool.Execute 把 dispatch 的 error 包装成 Success=false 的 ToolResult，
	// 模型侧看到的是失败结果；父回合据此可感知可重试。
	if err != nil {
		t.Fatalf("Execute returned error (failure should be a ToolResult, not error): %v", err)
	}
	if res.Success {
		t.Fatalf("expected failure on empty-output truncation, got success: %+v", res)
	}
	if !strings.Contains(res.Output, "输出被截断") {
		t.Fatalf("result should mention truncation, got: %s", res.Output)
	}
	// 无升档重试：单次模型调用即返回截断响应。
	if mm.calls != 1 {
		t.Fatalf("expected 1 model call, got %d", mm.calls)
	}
	if captured.Err == nil {
		t.Fatal("SubagentCompletion.Err = nil, want truncation error")
	}
	if captured.StopReason != "length" {
		t.Fatalf("SubagentCompletion.StopReason = %q, want %q", captured.StopReason, "length")
	}
}

// TestSubagentTool_TruncatedButNonEmptyOutputNotFailed 验证对照语义：末轮虽撞输出
// 上限、但有文本产出时不得判失败——工作可能已完成，只是总结
// 被截断；SDK 只透传 stop_reason 供宿主自行判断，避免误伤已完成的任务。
func TestSubagentTool_TruncatedButNonEmptyOutputNotFailed(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	mm := &fixedStopModel{content: "已完成，总结如上", stop: "length"}
	var captured SubagentCompletion
	opts := Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "main",
		EnabledBuiltinTools: []string{"read"},
		AutoCompact:         CompactConfig{Enabled: false},
		SubagentCompletionHandler: func(c SubagentCompletion) {
			captured = c
		},
	}
	rt, err := New(ctx, opts)
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	defer rt.Close()

	st := newSubagentTool(opts)
	st.bindRuntime(rt)
	res, err := st.Execute(WithToolSessionID(ctx, "s"), map[string]any{
		"name":        "child",
		"instruction": "干活",
	})
	if err != nil {
		t.Fatalf("Execute should succeed with non-empty output, got error: %v", err)
	}
	if !res.Success {
		t.Fatalf("expected success, got: %s", res.Output)
	}
	if captured.Err != nil {
		t.Fatalf("SubagentCompletion.Err = %v, want nil", captured.Err)
	}
	if captured.StopReason != "length" {
		t.Fatalf("SubagentCompletion.StopReason = %q, want %q", captured.StopReason, "length")
	}
}

// ---- 对齐 Claude 的失败子 agent 续跑语义：失败缓存历史、partial 标记、
// 取消例外、宿主落盘回落。----

// failOnceMockModel 只在第 failOn 次调用返回错误，其余调用透传底层
// recordingMockModel：主回合与续跑不受影响，只有首次子 agent 迭代失败。
type failOnceMockModel struct {
	*recordingMockModel
	failOn int
	count  int
	mu     sync.Mutex
}

func (m *failOnceMockModel) Complete(ctx context.Context, req model.Request) (*model.Response, error) {
	m.mu.Lock()
	m.count++
	n := m.count
	m.mu.Unlock()
	if n == m.failOn {
		return nil, errors.New("模型调用失败")
	}
	return m.recordingMockModel.Complete(ctx, req)
}

func (m *failOnceMockModel) CompleteStream(ctx context.Context, req model.Request, cb model.StreamHandler) error {
	resp, err := m.Complete(ctx, req)
	if err != nil {
		return err
	}
	if cb != nil {
		if err := cb(model.StreamResult{Final: true, Response: resp}); err != nil {
			return err
		}
	}
	return nil
}

// TestSubagentTool_FailedDispatchCachesHistoryForResume 验证对齐 Claude 的核心语义：
// 执行失败的子 agent 不再丢光上下文——失败结果透出 sub_session_id 与续跑指引，
// 凭 ID 追问可带着失败前的完整工作记忆在原子会话续跑。丢了它，出错/到限的子
// agent 只能从零重派，长任务前功尽弃。
func TestSubagentTool_FailedDispatchCachesHistoryForResume(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{}
	// 第 2 次模型调用 = 首次派发的子 agent 首轮迭代：失败；续跑时成功。
	fm := &failOnceMockModel{recordingMockModel: mm, failOn: 2}

	sessionID := "test-session"
	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: fm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "you are helpful",
		EnabledBuiltinTools: []string{"read"},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()
	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "ping"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)
	var subID string
	st.opts.SubagentCompletionHandler = func(c SubagentCompletion) { subID = c.SubSessionID }

	res, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
		"name":        "analyzer",
		"instruction": "第一轮分析",
	})
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if res.Success {
		t.Fatalf("expected dispatch failure, got success: %s", res.Output)
	}
	if subID == "" {
		t.Fatal("failure completion missing sub session id")
	}
	// 失败结果必须透出续跑凭据：模型只能看到 Output，ID 不在里面就无法续跑。
	if !strings.Contains(res.Output, "sub_session_id") || !strings.Contains(res.Output, subID) {
		t.Fatalf("failure output missing resume credential %q: %s", subID, res.Output)
	}

	res2, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
		"name":           "analyzer",
		"instruction":    "第二轮追问",
		"sub_session_id": subID,
	})
	if err != nil {
		t.Fatalf("resume after failure returned error: %v", err)
	}
	if !res2.Success {
		t.Fatalf("expected resume success, got: %s", res2.Output)
	}

	// 续跑请求必须带着失败前的任务上下文（历史回放）+ 本轮追问。
	resumeReq := mm.calls[len(mm.calls)-1]
	joined := requestContent(&resumeReq)
	for _, want := range []string{"[Subtask] analyzer: 第一轮分析", "[Subtask] analyzer: 第二轮追问"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("resume request missing %q, got:\n%s", want, joined)
		}
	}
}

// TestSubagentTool_CanceledDispatchDoesNotCacheHistory 验证取消例外：用户亲手终止
//（subagent_stop / Runtime 关闭 / 父回合取消）的子 agent 不保留续跑凭据，凭 ID
// 追问必须被拒绝——对齐 Claude「用户手动取消不可续」语义，已终止的任务不留
// 可恢复状态。
func TestSubagentTool_CanceledDispatchDoesNotCacheHistory(t *testing.T) {
	// 子 agent 首轮模型调用进入 gate，ctx 取消解除阻塞（主会话不先跑）。
	gm := &gatedMockModel{gateAt: 1, entered: make(chan struct{}), release: make(chan struct{})}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sessionID := "test-session"
	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: gm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "you are helpful",
		EnabledBuiltinTools: []string{"read"},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	}
	mainRT, err := New(context.Background(), mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)
	var subID string
	st.opts.SubagentCompletionHandler = func(c SubagentCompletion) { subID = c.SubSessionID }

	type outcome struct{ res *tool.ToolResult }
	done := make(chan outcome, 1)
	go func() {
		res, _ := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
			"name":        "analyzer",
			"instruction": "长耗时任务",
		})
		done <- outcome{res: res}
	}()

	select {
	case <-gm.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("child never started")
	}
	cancel()

	select {
	case out := <-done:
		if out.res == nil || out.res.Success {
			t.Fatalf("expected failure result on cancel, got: %+v", out.res)
		}
		if strings.Contains(out.res.Output, "sub_session_id") {
			t.Fatalf("canceled output should not carry resume credential: %s", out.res.Output)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Execute did not return after cancel")
	}

	if subID == "" {
		t.Fatal("completion handler missing sub session id")
	}
	// 取消的子会话不缓存：凭 ID 追问必须被拒绝，而不是带着空上下文假续跑。
	res, err := st.Execute(WithToolSessionID(context.Background(), sessionID), map[string]any{
		"name":           "analyzer",
		"instruction":    "试图续跑",
		"sub_session_id": subID,
	})
	if err != nil {
		t.Fatalf("resume Execute returned error: %v", err)
	}
	if res.Success {
		t.Fatalf("resume of canceled sub session should be rejected, got: %s", res.Output)
	}
	if !strings.Contains(res.Output, "找不到子会话") {
		t.Fatalf("expected not-found rejection, got: %s", res.Output)
	}
}

// TestSubagentTool_ResumeFallsBackToHostLoader 验证进程重启后的续跑路径：内存缓存
// 未命中时经宿主 SubagentHistoryLoader 加载落盘快照，历史照常回放续跑，loader 收到
// 正确的主/子会话标识。这是 Claude 磁盘 transcript（agent-*.jsonl 重启后可续）的
// 对齐实现，丢了它重启后所有失败子会话都变成不可续跑的孤儿。
func TestSubagentTool_ResumeFallsBackToHostLoader(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{}

	sessionID := "test-session"
	subID := sessionID + "-sub-abc123"
	var gotMain, gotSub string
	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "you are helpful",
		EnabledBuiltinTools: []string{"read"},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
		SubagentHistoryLoader: func(mainID, subSID string) (SubagentHistorySnapshot, error) {
			gotMain, gotSub = mainID, subSID
			return SubagentHistorySnapshot{
				History: []message.Message{{Role: "user", Content: "[Subtask] analyzer: 重启前的任务"}},
			}, nil
		},
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)
	res, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
		"name":           "analyzer",
		"instruction":    "重启后追问",
		"sub_session_id": subID,
	})
	if err != nil {
		t.Fatalf("resume via loader returned error: %v", err)
	}
	if !res.Success {
		t.Fatalf("expected resume success via loader, got: %s", res.Output)
	}
	if gotMain != sessionID || gotSub != subID {
		t.Fatalf("loader args = (%q, %q), want (%q, %q)", gotMain, gotSub, sessionID, subID)
	}

	// 续跑请求必须同时带落盘快照里的任务上下文与本轮追问。
	joined := requestContent(&mm.calls[0])
	for _, want := range []string{"[Subtask] analyzer: 重启前的任务", "重启后追问"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("resume request missing %q, got:\n%s", want, joined)
		}
	}
}

// TestSubagentTool_ResumeRejectsWhenHostLoaderFails 验证回落加载的失败语义：
// loader 报错或快照为空一律按"找不到子会话"拒绝，绝不静默派发全新子 agent——
// 否则重启后凭错误 ID 的追问会悄悄丢光上下文，模型却以为在续跑。
func TestSubagentTool_ResumeRejectsWhenHostLoaderFails(t *testing.T) {
	ctx := context.Background()
	sessionID := "test-session"

	cases := []struct {
		name   string
		loader func(string, string) (SubagentHistorySnapshot, error)
	}{
		{"加载报错", func(string, string) (SubagentHistorySnapshot, error) {
			return SubagentHistorySnapshot{}, errors.New("disk io error")
		}},
		{"快照为空", func(string, string) (SubagentHistorySnapshot, error) {
			return SubagentHistorySnapshot{}, nil
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mainOpts := Options{
				ModelFactory:          recordingMockModelFactory{model: &recordingMockModel{}},
				ProjectRoot:           t.TempDir(),
				SystemPrompt:          "you are helpful",
				AutoCompact:           CompactConfig{Enabled: false},
				SubagentHistoryLoader: tc.loader,
			}
			mainRT, err := New(ctx, mainOpts)
			if err != nil {
				t.Fatalf("create main runtime: %v", err)
			}
			defer mainRT.Close()

			st := newSubagentTool(mainOpts)
			st.bindRuntime(mainRT)
			res, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
				"name":           "analyzer",
				"instruction":    "续跑",
				"sub_session_id": sessionID + "-sub-xyz",
			})
			if err != nil {
				t.Fatalf("Execute returned error: %v", err)
			}
			if res.Success {
				t.Fatalf("resume should be rejected, got: %s", res.Output)
			}
			if !strings.Contains(res.Output, "找不到子会话") {
				t.Fatalf("expected not-found rejection, got: %s", res.Output)
			}
		})
	}
}

// TestSubagentFailureOutput_TextByErrorKind 验证失败输出的文案分支：取消不给续跑
// 凭据（不可续语义），到限给 partial 标记，其余错误给 ID + 续跑指引——模型据此
// 决定续跑还是拆任务重派。
func TestSubagentFailureOutput_TextByErrorKind(t *testing.T) {
	const id = "test-session-sub-abc"

	canceled := subagentFailureOutput(context.Canceled, id)
	if strings.Contains(canceled, "sub_session_id") || strings.Contains(canceled, id) {
		t.Fatalf("canceled output should not carry resume credential: %s", canceled)
	}

	maxIter := subagentFailureOutput(ErrMaxIterations, id)
	if !strings.Contains(maxIter, "partial") || !strings.Contains(maxIter, "sub_session_id") || !strings.Contains(maxIter, id) {
		t.Fatalf("max-iterations output should carry partial marker and id: %s", maxIter)
	}

	generic := subagentFailureOutput(errors.New("boom"), id)
	if !strings.Contains(generic, "boom") || !strings.Contains(generic, "sub_session_id") || !strings.Contains(generic, id) {
		t.Fatalf("generic failure output should carry reason and id: %s", generic)
	}
}

// subtaskLoopModel 模拟"收到子任务指令就无限请求工具"的模型：主回合请求
//（不含 [Subtask]）返回 end_turn 正常收尾，子 agent 请求永远返回工具调用，
// 让子 agent 只能靠 maxTurns/迭代上限停下。
type subtaskLoopModel struct {
	mu    sync.Mutex
	calls []model.Request
}

func (m *subtaskLoopModel) Complete(_ context.Context, req model.Request) (*model.Response, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, req)
	for _, msg := range req.Messages {
		if strings.Contains(msg.Content, "[Subtask] ") {
			return &model.Response{
				Message: model.Message{
					Role: "assistant",
					ToolCalls: []model.ToolCall{{
						ID:        fmt.Sprintf("call-%d", len(m.calls)),
						Name:      "read",
						Arguments: map[string]any{"file_path": "x.txt"},
					}},
				},
				StopReason: "tool_use",
			}, nil
		}
	}
	return &model.Response{
		Message:    model.Message{Role: "assistant", Content: "main done"},
		StopReason: "end_turn",
	}, nil
}

func (m *subtaskLoopModel) CompleteStream(ctx context.Context, req model.Request, cb model.StreamHandler) error {
	resp, err := m.Complete(ctx, req)
	if err != nil {
		return err
	}
	if cb != nil {
		return cb(model.StreamResult{Final: true, Response: resp})
	}
	return nil
}

func (m *subtaskLoopModel) subtaskCallCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for i := range m.calls {
		if subtaskMessage(&m.calls[i], "analyzer") != "" {
			n++
		}
	}
	return n
}

// TestSubagentTool_MaxTurnsPartialAndResumable 验证 max_turns 参数的到限语义：
// 子 agent 消耗完 maxTurns 轮后以 partial（未完成但可续）收尾而非静默假成功——
// 派发结果必须带 partial 标记与 sub_session_id，模型凭它追问即可带完整工作
// 记忆续跑（对齐 Claude Code maxTurns→partial 语义）；且实际模型调用次数
// 不得超过 maxTurns，超限值才是真预算而不是摆设。
func TestSubagentTool_MaxTurnsPartialAndResumable(t *testing.T) {
	ctx := context.Background()
	mdl := &subtaskLoopModel{}

	sessionID := "test-session"
	mainOpts := Options{
		Model: mdl,
		// 主 agent 迭代上限 2：续跑派发不传 max_turns 时继承它，无限循环模型
		// 也会在 2 轮被截断成 partial（MaxIterations=0 是不限次，mock 死循环
		// 会喂爆内存）。
		MaxIterations:       2,
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "you are helpful",
		EnabledBuiltinTools: []string{"read"},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()

	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "ping"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)
	res, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
		"name":        "analyzer",
		"instruction": "long running task",
		"max_turns":   2,
	})
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if res.Success {
		t.Fatalf("max_turns reached should be partial failure, got success: %s", res.Output)
	}
	if !strings.Contains(res.Output, "partial") || !strings.Contains(res.Output, "sub_session_id") {
		t.Fatalf("max_turns output should carry partial marker and resume id: %s", res.Output)
	}
	if got := mdl.subtaskCallCount(); got != 2 {
		t.Fatalf("subagent model calls = %d, want exactly maxTurns=2", got)
	}

	// 到限子会话可凭 sub_session_id 续跑（宽容语义闭环）：从 Output 解析 ID，
	// 与真实回传口径一致。
	idx := strings.Index(res.Output, "[sub_session_id: ")
	if idx < 0 {
		t.Fatalf("output missing sub_session_id: %s", res.Output)
	}
	rest := res.Output[idx+len("[sub_session_id: "):]
	end := strings.Index(rest, "]")
	if end < 0 {
		t.Fatalf("unterminated sub_session_id marker: %s", res.Output)
	}
	resumeID := rest[:end]

	res2, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
		"name":           "analyzer",
		"instruction":    "继续",
		"sub_session_id": resumeID,
	})
	if err != nil {
		t.Fatalf("resume Execute returned error: %v", err)
	}
	if res2.Success {
		t.Fatalf("resume without max_turns runs unlimited until main MaxIterations; expected partial again: %s", res2.Output)
	}
	if got := mdl.subtaskCallCount(); got != 4 {
		t.Fatalf("subagent model calls after resume = %d, want 4 (2+2)", got)
	}
	// 续跑请求带着第一轮的子任务指令（完整工作记忆），而不是从零开始。
	last := mdl.calls[len(mdl.calls)-1]
	joined := requestContent(&last)
	if !strings.Contains(joined, "long running task") {
		t.Fatalf("resume request should carry prior subtask instruction, got:\n%s", joined)
	}
}

// TestSubagentTool_MaxTurnsNegativeRejected 验证非法 max_turns（负数）在参数
// 校验层被拒绝且不派发任何子 agent：预算参数错误静默吞掉会让"无限制"成为
// 默认事实，与调用方意图相反。
func TestSubagentTool_MaxTurnsNegativeRejected(t *testing.T) {
	ctx := context.Background()
	mdl := &subtaskLoopModel{}

	sessionID := "test-session"
	mainOpts := Options{
		Model:               mdl,
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "you are helpful",
		EnabledBuiltinTools: []string{"read"},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()

	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "ping"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)
	before := mdl.subtaskCallCount()
	res, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
		"name":        "analyzer",
		"instruction": "task",
		"max_turns":   -1,
	})
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if res.Success {
		t.Fatal("negative max_turns should be rejected")
	}
	if !strings.Contains(res.Output, "max_turns") {
		t.Fatalf("rejection should name the offending parameter: %s", res.Output)
	}
	if mdl.subtaskCallCount() != before {
		t.Fatal("rejected dispatch should not start a subagent")
	}
}

// TestSubagentTool_ChildRuntimeInheritsDisallowedTools 验证子 runtime 权限继承
// （full-parity TC-0108）：主会话禁用清单（DisallowedTools）必须同样约束子
// agent。若子 runtime 重建工具注册表时不带父清单，admin 禁用的危险工具会在
// 子 agent 里复活——模型只要学会派子 agent 就能绕过宿主的工具禁用策略，
// 权限边界被整体击穿。断言两级：父请求工具面不含禁用项、子请求工具面同样
// 不含，且非禁用工具照常继承（禁用是点名拦截，不是全量收缩）。
func TestSubagentTool_ChildRuntimeInheritsDisallowedTools(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	mm := &recordingMockModel{}

	sessionID := "test-session"
	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         root,
		SystemPrompt:        "you are helpful",
		EnabledBuiltinTools: []string{"read", "bash", "subagent"},
		DisallowedTools:     []string{"Bash"},
		HistoryLoader: func(sid string) ([]message.Message, error) {
			if sid == sessionID {
				return []message.Message{{Role: "user", Content: "hello"}}, nil
			}
			return nil, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	}

	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()
	if _, err := mainRT.Run(ctx, Request{SessionID: sessionID, Prompt: "ping"}); err != nil {
		t.Fatalf("main run: %v", err)
	}

	mainTools := toolNames(mm.calls[0].Tools)
	if hasTool(mainTools, "bash") {
		t.Fatalf("main runtime should not expose disallowed bash, got %v", mainTools)
	}

	st := newSubagentTool(mainOpts)
	st.bindRuntime(mainRT)
	if _, err := st.Execute(WithToolSessionID(ctx, sessionID), map[string]any{
		"name":        "analyzer",
		"instruction": "check tools",
	}); err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}

	childReq := childRequest(mm.calls, "analyzer")
	if childReq == nil {
		t.Fatal("subagent runtime was not invoked")
	}
	childTools := toolNames(childReq.Tools)
	if hasTool(childTools, "bash") {
		t.Fatalf("child runtime must inherit parent disallowed list, bash leaked: %v", childTools)
	}
	if !hasTool(childTools, "read") {
		t.Fatalf("child runtime missing allowed read tool, got %v", childTools)
	}
}
