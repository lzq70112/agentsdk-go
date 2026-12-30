package api

import (
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
	toolbuiltin "github.com/lzq70112/agentsdk-go/pkg/tool/builtin"
)

// 票04 Runtime 级：websearch 进默认工具面，且构造时带上当前 sandbox 的
// 网络策略（与票03 webfetch 同一接缝，被 deny 的 host 由工具侧拒绝出站）。
func TestRegisterToolsWiresWebSearchWithNetworkPolicy(t *testing.T) {
	registry := tool.NewRegistry()
	opts := Options{ProjectRoot: t.TempDir()}
	opts.webFetchNetPolicy = sandbox.NewDomainAllowList("localhost")
	if _, _, err := registerTools(registry, opts, nil, nil); err != nil {
		t.Fatalf("register tools: %v", err)
	}
	impl, err := registry.Get("websearch")
	if err != nil {
		t.Fatalf("websearch must be registered by default: %v", err)
	}
	ws, ok := impl.(*toolbuiltin.WebSearchTool)
	if !ok {
		t.Fatalf("registered tool type = %T, want *toolbuiltin.WebSearchTool", impl)
	}
	if ws.Schema() == nil {
		t.Fatal("websearch schema missing")
	}
	for _, prop := range []string{"query", "allowed_domains", "blocked_domains"} {
		if _, ok := ws.Schema().Properties[prop]; !ok {
			t.Errorf("schema missing %q", prop)
		}
	}
}

func TestRegisterToolsWebSearchDisallowedTool(t *testing.T) {
	registry := tool.NewRegistry()
	opts := Options{ProjectRoot: t.TempDir(), DisallowedTools: []string{"WebSearch"}}
	if _, _, err := registerTools(registry, opts, nil, nil); err != nil {
		t.Fatalf("register tools: %v", err)
	}
	if _, err := registry.Get("websearch"); err == nil {
		t.Fatal("websearch must not be registered when disallowed")
	}
}
