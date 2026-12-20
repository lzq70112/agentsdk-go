package api

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/config"
	"github.com/lzq70112/agentsdk-go/pkg/mcp"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
	toolbuiltin "github.com/lzq70112/agentsdk-go/pkg/tool/builtin"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// withInMemoryMCPServer 起一个进程内 MCP server（InMemoryTransport，无子进程、
// 无网络，暴露 click 工具并计数调用），并经既有 go:linkname 注入点把两种拨号
// 器都指到该 server 的客户端会话——api 层 MCP 注册链（Register→Tools→CallTool）
// 全程离线可测。改写包级拨号器变量，禁用 t.Parallel。
func withInMemoryMCPServer(t *testing.T) (*mcp.ClientSession, *atomic.Int32) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	srv := mcp.NewServer(&mcp.Implementation{Name: "cua-srv", Version: "test"}, nil)
	var clicks atomic.Int32
	srv.AddTool(&mcp.Tool{Name: "click", Description: "click a button", InputSchema: map[string]any{"type": "object"}},
		func(context.Context, *mcpsdk.CallToolRequest) (*mcp.CallToolResult, error) {
			clicks.Add(1)
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "clicked"}}}, nil
		})
	go func() { _ = srv.Run(ctx, serverTransport) }()

	client := mcp.NewClient(&mcp.Implementation{Name: "stub-cli", Version: "test"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("connect in-memory mcp: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })

	origBase := patchedNewMCPClient
	origOpts := patchedNewMCPClientWithOptions
	patchedNewMCPClient = func(context.Context, string, func(context.Context, *mcp.ClientSession)) (*mcp.ClientSession, error) {
		return session, nil
	}
	patchedNewMCPClientWithOptions = func(context.Context, string, tool.MCPServerOptions, func(context.Context, *mcp.ClientSession)) (*mcp.ClientSession, error) {
		return session, nil
	}
	t.Cleanup(func() {
		patchedNewMCPClient = origBase
		patchedNewMCPClientWithOptions = origOpts
	})
	return session, &clicks
}

// TestWithToolSearchAppendedForMCPDeferredConfig 锁定注册顺序修复的两半（票11
// 技术核心，票10 审查前瞻风险的死工具场景反向锁定）：① 只有 MCP server 配置
// deferred 时（builtin 无一 deferred），withToolSearch 也必须附加 tool_search
// ——否则 deferred 过滤生效而模型无发现工具，工具永久不可达；② ToolSearch 的
// 发现面必须在 Execute 时经注册表现读——它的构造早于 registerMCPServers，
// 构造期快照看不到后注册的 MCP 工具。
func TestWithToolSearchAppendedForMCPDeferredConfig(t *testing.T) {
	t.Parallel()

	reg := tool.NewRegistry()
	tools := withToolSearch(reg, nil, false, []mcpServer{{Name: "cua", Spec: "stdio://cua", Deferred: true}})
	if len(tools) != 1 || canonicalToolName(tools[0].Name()) != canonicalToolName(toolbuiltin.ToolSearchName) {
		t.Fatalf("expected tool_search appended for MCP-only deferred config, got %+v", tools)
	}

	// 模拟 withToolSearch 之后才发生的 MCP 注册（生产顺序：registerTools →
	// registerMCPServers）：后注册的 deferred 工具必须可被搜到、可精确点名激活。
	late := &deferredFooTool{}
	if err := reg.Register(late); err != nil {
		t.Fatalf("register late tool: %v", err)
	}
	search, ok := tools[0].(*toolbuiltin.ToolSearchTool)
	if !ok {
		t.Fatalf("expected ToolSearchTool, got %T", tools[0])
	}
	result, err := search.Execute(context.Background(), map[string]any{
		"query": "zzz-no-match",
		"names": []any{"foo"},
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	data, ok := result.Data.(map[string]any)
	if !ok {
		t.Fatalf("unexpected data: %+v", result.Data)
	}
	activated, _ := data["activated"].([]string)
	if len(activated) != 1 || activated[0] != "foo" {
		t.Fatalf("late-registered deferred tool not discoverable: %+v", activated)
	}
}

// TestWithToolSearchNotAppendedWithoutMCPDeferred 锁定存在性判定的负例：
// MCP server 未标记 deferred（默认零值）时不附加 tool_search；整体开关关闭时
// 即使 MCP 标记 deferred 也不附加——回归现状语义。
func TestWithToolSearchNotAppendedWithoutMCPDeferred(t *testing.T) {
	t.Parallel()

	reg := tool.NewRegistry()
	tools := withToolSearch(reg, nil, false, []mcpServer{{Name: "ctx7", Spec: "stdio://ctx7"}})
	if len(tools) != 0 {
		t.Fatalf("tool_search must not be appended without any deferred tool, got %+v", tools)
	}

	tools = withToolSearch(reg, nil, true, []mcpServer{{Name: "cua", Spec: "stdio://cua", Deferred: true}})
	if len(tools) != 0 {
		t.Fatalf("tool_search must not be appended when deferred mechanism disabled, got %+v", tools)
	}
}

// TestMCPDeferredServerToolsSearchableAndExecutable 端到端锁定票11主链路：
// settings 里 server 级 deferred=true 的 MCP 工具不进下发 tools 数组（验收①），
// system prompt 的静态清单列出它；ToolSearch 发现并激活后定义经 history 末尾
// 注入、当回合即可执行（验收②）。改写包级拨号器，不并行。
func TestMCPDeferredServerToolsSearchableAndExecutable(t *testing.T) {
	root := newClaudeProject(t)
	_, clicks := withInMemoryMCPServer(t)
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID:        "tool_1",
			Name:      toolbuiltin.ToolSearchName,
			Arguments: map[string]any{"query": "click"},
		}}}},
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID:        "tool_2",
			Name:      "cua__click",
			Arguments: map[string]any{},
		}}}},
		{Message: model.Message{Role: "assistant", Content: "done"}},
	}}

	rt, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       mdl,
		SettingsOverrides: &config.Settings{
			MCP: &config.MCPConfig{Servers: map[string]config.MCPServerConfig{
				"cua": {Type: "stdio", Command: "stub", Deferred: true},
			}},
		},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if _, err := rt.Run(context.Background(), Request{Prompt: "click the button"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(mdl.requests) != 3 {
		t.Fatalf("expected 3 model requests, got %d", len(mdl.requests))
	}
	// ① deferred MCP 工具不进 tools 数组，tool_search 常驻。
	if hasToolDef(mdl.requests[0], "cua__click") {
		t.Fatalf("deferred MCP tool must not join tools array: %+v", mdl.requests[0].Tools)
	}
	if !hasToolDef(mdl.requests[0], toolbuiltin.ToolSearchName) {
		t.Fatalf("tool_search must be dispatched for deferred MCP server: %+v", mdl.requests[0].Tools)
	}
	if want := "<available-deferred-tools>\ncua__click: click a button\n</available-deferred-tools>"; !contains(mdl.requests[0].System, want) {
		t.Fatalf("missing deferred MCP tool section in system prompt: %q", mdl.requests[0].System)
	}
	// ② 激活定义经 history 末尾注入；当回合即可执行。
	if !historyContainsActivation(mdl.requests[1].Messages, "cua__click") {
		t.Fatalf("activated MCP tool definition not injected into history: %+v", mdl.requests[1].Messages)
	}
	if clicks.Load() != 1 {
		t.Fatalf("expected MCP tool executed once after activation, got %d", clicks.Load())
	}
}

// TestAddMCPServerPropagatesDeferred 锁定动态注册路径的 Deferred 透传：
// config→MCPServerOptions 映射与 registerMCPServers 同构，漏传会让 admin
// 动态添加的 deferred server 配置静默丢失（配置字段一处生效一处不生效）。
// 边界（不在此锁定）：动态注册发生在 deferredToolState 快照之后，下发过滤
// 不生效、激活注入跳过——deferred 的完整生效以重启后 New() 路径为准。
func TestAddMCPServerPropagatesDeferred(t *testing.T) {
	root := newClaudeProject(t)
	_, _ = withInMemoryMCPServer(t)
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", Content: "idle"}},
	}}

	rt, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       mdl,
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if err := rt.AddMCPServer(context.Background(), "cua", config.MCPServerConfig{
		Type:     "stdio",
		Command:  "stub",
		Deferred: true,
	}); err != nil {
		t.Fatalf("add mcp server: %v", err)
	}
	impl, err := rt.registry.Get("cua__click")
	if err != nil {
		t.Fatalf("tool registered: %v", err)
	}
	if !tool.ShouldDefer(impl) {
		t.Fatalf("dynamically added deferred server tool must report ShouldDefer=true")
	}
}

// TestMCPNonDeferredServerKeepsFullDispatch 锁定零值回归（验收③）：server 未
// 标记 deferred（存量配置的默认形态）时工具全量下发、无 tool_search、无
// deferred 清单段——与机制引入前行为完全一致。
func TestMCPNonDeferredServerKeepsFullDispatch(t *testing.T) {
	root := newClaudeProject(t)
	_, clicks := withInMemoryMCPServer(t)
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID:        "tool_1",
			Name:      "cua__click",
			Arguments: map[string]any{},
		}}}},
		{Message: model.Message{Role: "assistant", Content: "done"}},
	}}

	rt, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       mdl,
		SettingsOverrides: &config.Settings{
			MCP: &config.MCPConfig{Servers: map[string]config.MCPServerConfig{
				"cua": {Type: "stdio", Command: "stub"},
			}},
		},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if _, err := rt.Run(context.Background(), Request{Prompt: "click the button"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(mdl.requests) == 0 {
		t.Fatal("expected model request")
	}
	req := mdl.requests[0]
	if !hasToolDef(req, "cua__click") {
		t.Fatalf("non-deferred MCP tool must be dispatched: %+v", req.Tools)
	}
	if hasToolDef(req, toolbuiltin.ToolSearchName) {
		t.Fatalf("tool_search must not be added without deferred config: %+v", req.Tools)
	}
	if contains(req.System, "<available-deferred-tools>") {
		t.Fatalf("deferred section must be absent without deferred config: %q", req.System)
	}
	if clicks.Load() != 1 {
		t.Fatalf("expected MCP tool executed, got %d", clicks.Load())
	}
}
