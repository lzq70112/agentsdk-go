package api

import (
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/config"
)

func TestAllowedByManagedPoliciesPrefersDeny(t *testing.T) {
	deny := []config.MCPServerRule{{ServerName: "svc"}, {URL: "http://svc"}}
	allow := []config.MCPServerRule{{ServerName: "svc"}}
	if allowed := allowedByManagedPolicies("svc", "http://svc", allow, deny); allowed {
		t.Fatal("deny rule should win over allow list")
	}
}

func TestCollectMCPServersMergesSourcesAndDedups(t *testing.T) {
	settings := &config.Settings{
		MCP: &config.MCPConfig{
			Servers: map[string]config.MCPServerConfig{
				"settings-server": {Type: "http", URL: "http://settings.example"},
			},
		},
	}
	servers := collectMCPServers(settings, []string{"http://settings.example", "http://other.example"}, nil, nil, nil)
	if len(servers) != 2 {
		t.Fatalf("expected deduped two servers, got %d: %+v", len(servers), servers)
	}
}

// TestCollectMCPServersSameUrlNameStable 验证异名同 URL 去重时胜者确定：
// map 遍历随机曾让 mcp__<server>__<tool> 工具名随 New() 漂移、打破 tools
// 前缀稳定（KV 缓存），排序后必须恒由字母序第一的名字胜出。
func TestCollectMCPServersSameUrlNameStable(t *testing.T) {
	settings := &config.Settings{
		MCP: &config.MCPConfig{
			Servers: map[string]config.MCPServerConfig{
				"zeta":  {Type: "http", URL: "http://same.example"},
				"alpha": {Type: "http", URL: "http://same.example"},
			},
		},
	}
	var first string
	for i := 0; i < 20; i++ {
		servers := collectMCPServers(settings, nil, nil, nil, nil)
		if len(servers) != 1 {
			t.Fatalf("expected 1 deduped server, got %d: %+v", len(servers), servers)
		}
		if first == "" {
			first = servers[0].Name
		} else if servers[0].Name != first {
			t.Fatalf("server name drifted across runs: %q vs %q", first, servers[0].Name)
		}
	}
	if first != "alpha" {
		t.Fatalf("expected alphabetically first name to win dedup, got %q", first)
	}
}

func TestCollectMCPServersPreservesSettingsOptions(t *testing.T) {
	settings := &config.Settings{
		MCP: &config.MCPConfig{
			Servers: map[string]config.MCPServerConfig{
				"api": {
					Type:               "http",
					URL:                "http://settings.example",
					Headers:            map[string]string{"Authorization": "Bearer x"},
					Env:                map[string]string{"K": "V"},
					TimeoutSeconds:     7,
					EnabledTools:       []string{"echo"},
					DisabledTools:      []string{"sum"},
					ToolTimeoutSeconds: 9,
				},
			},
		},
	}
	servers := collectMCPServers(settings, nil, nil, nil, nil)
	if len(servers) != 1 {
		t.Fatalf("expected one server, got %d: %+v", len(servers), servers)
	}
	if servers[0].Name != "api" {
		t.Fatalf("expected api server name, got %q", servers[0].Name)
	}
	if servers[0].TimeoutSeconds != 7 {
		t.Fatalf("expected timeoutSeconds=7, got %d", servers[0].TimeoutSeconds)
	}
	if servers[0].Headers["Authorization"] != "Bearer x" {
		t.Fatalf("expected headers propagated, got %+v", servers[0].Headers)
	}
	if servers[0].Env["K"] != "V" {
		t.Fatalf("expected env propagated, got %+v", servers[0].Env)
	}
	if len(servers[0].EnabledTools) != 1 || servers[0].EnabledTools[0] != "echo" {
		t.Fatalf("expected enabled tools propagated, got %+v", servers[0].EnabledTools)
	}
	if len(servers[0].DisabledTools) != 1 || servers[0].DisabledTools[0] != "sum" {
		t.Fatalf("expected disabled tools propagated, got %+v", servers[0].DisabledTools)
	}
	if servers[0].ToolTimeoutSeconds != 9 {
		t.Fatalf("expected toolTimeoutSeconds=9, got %d", servers[0].ToolTimeoutSeconds)
	}
}

func TestMatchesRuleIgnoresEmptyRule(t *testing.T) {
	rules := []config.MCPServerRule{{}}
	if matchesRule("svc", "http://example", rules) {
		t.Fatal("blank rule should not match anything")
	}
	rules = []config.MCPServerRule{{URL: "HTTP://EXAMPLE"}}
	if !matchesRule("svc", "http://example", rules) {
		t.Fatal("expected case-insensitive URL match")
	}
}

func TestCollectMCPServersStdioSpec(t *testing.T) {
	settings := &config.Settings{
		MCP: &config.MCPConfig{
			Servers: map[string]config.MCPServerConfig{
				"stdio": {Type: "stdio", Command: "echo", Args: []string{"hi"}},
			},
		},
	}
	servers := collectMCPServers(settings, nil, nil, nil, nil)
	if len(servers) != 1 {
		t.Fatalf("expected one server, got %d", len(servers))
	}
	if servers[0].Spec != "stdio://echo hi" {
		t.Fatalf("unexpected stdio spec %q", servers[0].Spec)
	}
}

func TestAllowedByManagedPoliciesAllowList(t *testing.T) {
	allow := []config.MCPServerRule{{URL: "http://allowed"}}
	if !allowedByManagedPolicies("svc", "http://allowed", allow, nil) {
		t.Fatalf("expected allowlist to permit matching target")
	}
	if allowedByManagedPolicies("svc", "http://denied", allow, nil) {
		t.Fatalf("expected allowlist to deny non-matching target")
	}
}

func TestCollectMCPServersSkipsDisabled(t *testing.T) {
	t.Parallel()

	settings := &config.Settings{
		MCP: &config.MCPConfig{
			Servers: map[string]config.MCPServerConfig{
				"context7":    {Type: "http", URL: "http://context7.example"},
				"k8s-tools":   {Type: "http", URL: "http://k8s.example"},
				"plain-extra": {Type: "http", URL: "http://extra.example"},
			},
		},
	}
	// 大小写不敏感匹配配置名；显式 spec（无配置名）不受名单影响。
	servers := collectMCPServers(settings, []string{"http://explicit.example"}, []string{"Context7 ", "plain-extra"}, nil, nil)
	if len(servers) != 2 {
		t.Fatalf("expected disabled servers skipped, got %d: %+v", len(servers), servers)
	}
	for _, srv := range servers {
		if srv.Name == "context7" {
			t.Fatal("disabled server context7 should not be collected")
		}
	}
	found := false
	for _, srv := range servers {
		if srv.Name == "k8s-tools" {
			found = true
		}
	}
	if !found {
		t.Fatal("non-disabled server k8s-tools should remain")
	}
}

// 票 03：项目级 .mcp.json 来源合并，优先级 settings > 项目级 > plugin。
func TestCollectMCPServersProjectLevelPriority(t *testing.T) {
	settings := &config.Settings{
		MCP: &config.MCPConfig{
			Servers: map[string]config.MCPServerConfig{
				"svc": {Type: "http", URL: "http://settings.example"},
			},
		},
	}
	project := map[string]config.MCPServerConfig{
		"svc":       {Type: "http", URL: "http://project.example"},
		"proj-only": {Type: "stdio", Command: "echo"},
	}
	servers := collectMCPServers(settings, nil, nil, nil, project)
	if len(servers) != 2 {
		t.Fatalf("expected 2 servers, got %d: %+v", len(servers), servers)
	}
	for _, s := range servers {
		if s.Name == "svc" && s.URL != "http://settings.example" {
			t.Fatalf("settings entry must win over project-level, got %+v", s)
		}
	}
}

func TestCollectMCPServersProjectBeatsPlugin(t *testing.T) {
	project := map[string]config.MCPServerConfig{
		"svc": {Type: "http", URL: "http://project.example"},
	}
	plugin := map[string]config.MCPServerConfig{
		"svc":       {Type: "http", URL: "http://plugin.example"},
		"plug-only": {Type: "stdio", Command: "echo"},
	}
	servers := collectMCPServers(nil, nil, nil, plugin, project)
	if len(servers) != 2 {
		t.Fatalf("expected 2 servers, got %d: %+v", len(servers), servers)
	}
	for _, s := range servers {
		if s.Name == "svc" && s.URL != "http://project.example" {
			t.Fatalf("project entry must win over plugin, got %+v", s)
		}
	}
}

func TestCollectMCPServersNilProjectOK(t *testing.T) {
	settings := &config.Settings{
		MCP: &config.MCPConfig{
			Servers: map[string]config.MCPServerConfig{
				"svc": {Type: "http", URL: "http://settings.example"},
			},
		},
	}
	servers := collectMCPServers(settings, nil, nil, nil, nil)
	if len(servers) != 1 {
		t.Fatalf("expected 1 server, got %+v", servers)
	}
}
