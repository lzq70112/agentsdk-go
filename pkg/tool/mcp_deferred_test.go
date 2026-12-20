package tool

import (
	"context"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/mcp"
)

// 票11：MCP 工具接入 deferred 机制——server 级 Deferred 标志必须传导到每个
// remoteTool wrapper 的 ShouldDefer()。该标志是宿主按 MCP 服务器粒度做工具
// 瘦身的数据通路：零值 false=现状全量下发，true=经 ToolSearch 按需暴露。
func TestRemoteToolShouldDeferFollowsServerOption(t *testing.T) {
	server := &stubMCPServer{tools: []*mcp.Tool{
		{Name: "click", Description: "click a button", InputSchema: map[string]any{"type": "object"}},
		{Name: "type", Description: "type text", InputSchema: map[string]any{"type": "object"}},
	}}
	restore := withStubMCPTransport(t, poolTestTransport(server))
	defer restore()

	ctx := context.Background()
	r := NewRegistry()
	if err := r.RegisterMCPServerWithOptions(ctx, "deferred-mcp-spec", "cua", MCPServerOptions{Deferred: true}); err != nil {
		t.Fatalf("register deferred server: %v", err)
	}
	for _, impl := range r.List() {
		if !ShouldDefer(impl) {
			t.Fatalf("tool %s must report ShouldDefer=true for deferred server", impl.Name())
		}
	}

	// 零值回归：未标记 deferred 的 server 工具保持全量下发语义（不实现
	// ShouldDefer 语义分支时 ShouldDefer 恒 false，与机制引入前一致）。
	r2 := NewRegistry()
	if err := r2.RegisterMCPServerWithOptions(ctx, "plain-mcp-spec", "ctx7", MCPServerOptions{}); err != nil {
		t.Fatalf("register plain server: %v", err)
	}
	for _, impl := range r2.List() {
		if ShouldDefer(impl) {
			t.Fatalf("tool %s must stay resident when server not marked deferred", impl.Name())
		}
	}
}

// tools/list_changed 刷新会按存储的 opts 重建 wrapper：Deferred 标志必须随之
// 保留，否则刷新后 deferred 工具漏回下发列表、打穿 tools 字节稳定契约。
func TestRemoteToolShouldDeferSurvivesToolListRefresh(t *testing.T) {
	server := &stubMCPServer{tools: []*mcp.Tool{{Name: "click", InputSchema: map[string]any{"type": "object"}}}}
	restore := withStubMCPTransport(t, poolTestTransport(server))
	defer restore()

	ctx := context.Background()
	r := NewRegistry()
	if err := r.RegisterMCPServerWithOptions(ctx, "deferred-refresh-spec", "cua", MCPServerOptions{Deferred: true}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := r.refreshMCPTools(ctx, "deferred-refresh-spec", ""); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	for _, impl := range r.List() {
		if !ShouldDefer(impl) {
			t.Fatalf("tool %s lost deferred flag after tool list refresh", impl.Name())
		}
	}
}
