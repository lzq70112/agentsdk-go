package api

import (
	"context"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/config"
	"github.com/lzq70112/agentsdk-go/pkg/mcp"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// markDisabledForTest 把 serverID 的 reconnect 记账标记为 disabled 终态，
// 与 startReconnectLoop 重连预算耗尽路径的落点（mcpReconnectState.disabled
// = true）一致。测试专用：生产代码不得调用。
func markDisabledForTest(t *testing.T, reg *tool.Registry, serverID string) {
	t.Helper()
	info := reg.FindMCPServerInfo(serverID)
	if info == nil {
		t.Fatalf("mcp server %q not registered", serverID)
	}
	st := info.ReconnectState()
	if st == nil {
		t.Fatalf("mcp server %q has no reconnect state", serverID)
	}
	st.MarkDisabledForTest()
}

// freshInMemoryDialer 返回一个拨号器：每次调用起一个全新进程内 MCP server
//（InMemoryTransport 单次连接语义，重建注册路径需要新会话而非复用已关闭的
// 旧会话），暴露 click 工具。测试结束自动清理最新会话。
func freshInMemoryDialer(t *testing.T) func(context.Context, string, tool.MCPServerOptions, func(context.Context, *mcp.ClientSession)) (*mcp.ClientSession, error) {
	t.Helper()
	var latest *mcp.ClientSession
	t.Cleanup(func() {
		if latest != nil {
			_ = latest.Close()
		}
	})
	return func(context.Context, string, tool.MCPServerOptions, func(context.Context, *mcp.ClientSession)) (*mcp.ClientSession, error) {
		serverTransport, clientTransport := mcp.NewInMemoryTransports()
		srv := mcp.NewServer(&mcp.Implementation{Name: "cua-srv", Version: "test"}, nil)
		srv.AddTool(&mcp.Tool{Name: "click", Description: "click a button", InputSchema: map[string]any{"type": "object"}},
			func(context.Context, *mcpsdk.CallToolRequest) (*mcp.CallToolResult, error) {
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "clicked"}}}, nil
			})
		serverCtx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go func() { _ = srv.Run(serverCtx, serverTransport) }()
		client := mcp.NewClient(&mcp.Implementation{Name: "stub-cli", Version: "test"}, nil)
		session, err := client.Connect(context.Background(), clientTransport, nil)
		if err != nil {
			cancel()
			return nil, err
		}
		latest = session
		return session, nil
	}
}

// 票04（缺陷 S2-01）：disabled 终态 server 按 reconnect 错误文案指引重新
// AddMCPServer 同名时，不得被幂等短路成虚假成功——必须走重建路径（清旧
// server 状态与 disabled 标记、正常注册），使工具恢复可调用。非 disabled
// 的重复 Add 幂等语义不变（回归）。
func TestAddMCPServerReregistersDisabledServer(t *testing.T) {
	root := newClaudeProject(t)
	_, _ = withInMemoryMCPServer(t)
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", Content: "idle"}},
	}}

	rt, err := New(context.Background(), Options{ProjectRoot: root, Model: mdl})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	cfg := config.MCPServerConfig{Type: "stdio", Command: "stub"}
	if err := rt.AddMCPServer(context.Background(), "cua", cfg); err != nil {
		t.Fatalf("first add: %v", err)
	}

	var serverID string
	for _, s := range rt.ListMCPServers() {
		if s.Name == "cua" {
			serverID = s.ServerID
		}
	}
	if serverID == "" {
		t.Fatalf("server not registered: %+v", rt.ListMCPServers())
	}
	markDisabledForTest(t, rt.registry, serverID)

	// 修复前：幂等命中直接 return nil，disabled 不清除（虚假成功、死循环）。
	origDialer := patchedNewMCPClientWithOptions
	patchedNewMCPClientWithOptions = freshInMemoryDialer(t)
	defer func() { patchedNewMCPClientWithOptions = origDialer }()
	if err := rt.AddMCPServer(context.Background(), "cua", cfg); err != nil {
		t.Fatalf("re-register disabled server: %v", err)
	}
	if rt.registry.IsMCPServerDisabled(serverID) {
		t.Fatalf("disabled flag must be cleared after re-register")
	}

	// 重建后工具必须恢复可调用（server 名 cua → 工具名 cua__click）。
	res, err := rt.registry.Execute(context.Background(), "cua__click", map[string]any{})
	if err != nil {
		t.Fatalf("tool call after re-register must succeed, got: %v", err)
	}
	if res == nil || !res.Success {
		t.Fatalf("expected success tool result, got %+v", res)
	}
}

// 回归：非 disabled 的重复 AddMCPServer 保持票14 幂等语义（不重建、不报错），
// 修复不得误伤幂等快路径。
func TestAddMCPServerIdempotentUnchangedForHealthyServer(t *testing.T) {
	root := newClaudeProject(t)
	session, _ := withInMemoryMCPServer(t)
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", Content: "idle"}},
	}}

	rt, err := New(context.Background(), Options{ProjectRoot: root, Model: mdl})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	cfg := config.MCPServerConfig{Type: "stdio", Command: "stub"}
	if err := rt.AddMCPServer(context.Background(), "cua", cfg); err != nil {
		t.Fatalf("first add: %v", err)
	}
	before := session.ID()
	if err := rt.AddMCPServer(context.Background(), "cua", cfg); err != nil {
		t.Fatalf("duplicate add must stay idempotent: %v", err)
	}
	if rt.registry.IsMCPServerDisabled("stdio://stub") {
		t.Fatalf("healthy server must never be marked disabled by re-add")
	}
	if session.ID() != before {
		t.Fatalf("idempotent path must not rebuild the session")
	}
}
