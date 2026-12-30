package api

// 子票 A 补充锚定：白名单前缀条目（agent 资源 MCP server 维度的展开形态
// `mcp__<server>__`）在工具下发面（availableToolsFromList）与执行面
//（runtimeToolExecutor.isAllowed）的放行语义。

import (
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// TestWhitelistAllowsMcpPrefix 锚定前缀匹配本体：精确条目精确匹配；
// `mcp__<server>__` 前缀条目放行该 server 下的注册工具，不放行其他
// server 与非 MCP 工具。
func TestWhitelistAllowsMcpPrefix(t *testing.T) {
	wl := map[string]struct{}{
		"read":            {},
		"mcp__context7__": {},
	}
	if !whitelistAllows(wl, "read") {
		t.Fatal("精确条目应放行")
	}
	if !whitelistAllows(wl, "mcp__context7__query-docs") {
		t.Fatal("server 前缀条目应放行该 server 的工具")
	}
	if whitelistAllows(wl, "mcp__cua-driver__click") {
		t.Fatal("其他 server 的工具不应被放行")
	}
	if whitelistAllows(wl, "write") {
		t.Fatal("清单外工具不应被放行")
	}
}

// TestAvailableToolsMcpPrefixFilter 锚定下发面收窄：前缀条目只放行命中
// server 的注册工具。
func TestAvailableToolsMcpPrefixFilter(t *testing.T) {
	registry := tool.NewRegistry()
	registry.Register(&stubTool{name: "read"})
	registry.Register(&stubTool{name: "write"})
	registry.Register(&stubTool{name: "mcp__context7__query-docs"})
	registry.Register(&stubTool{name: "mcp__cua-driver__click"})

	defs := availableToolsFromList(registry.List(), map[string]struct{}{
		"read":            {},
		"mcp__context7__": {},
	}, nil)
	have := map[string]bool{}
	for _, d := range defs {
		have[d.Name] = true
	}
	if !have["read"] || !have["mcp__context7__query-docs"] {
		t.Fatalf("白名单内工具应下发: %v", have)
	}
	if have["write"] || have["mcp__cua-driver__click"] {
		t.Fatalf("白名单外工具不应下发: %v", have)
	}
}
