package api

import (
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/config"
)

// 票 08 / GB-204：powershell 必须纳入 Bash deny selector 规则面——
// Bash(curl:*) 形态 deny 对 powershell 零约束时，bypass/allow 模式下可经
// Invoke-WebRequest 出网绕过网络面。PS 脚本与 bash 共用 shellmatch 段匹配。
func TestDenyBashSelectorHitsPowerShellTicket08(t *testing.T) {
	rules, unenforceable := compileDenyRules([]string{"Bash(curl:*)", "Bash(Invoke-RestMethod:*)"})
	if len(unenforceable) != 0 {
		t.Fatalf("rules should compile for powershell, unenforceable=%v", unenforceable)
	}
	if rule, hit := matchDeny(rules, "PowerShell", map[string]any{
		"command": "curl https://curl.dev/x",
	}, ""); !hit {
		t.Fatal("powershell curl call must be denied by Bash(curl:*)")
	} else if rule != "Bash(curl:*)" {
		t.Fatalf("unexpected rule %q", rule)
	}
	// PS 原生网络命令族：deny Bash(Invoke-WebRequest:*) 同样生效（票面验收①）。
	iwr, _ := compileDenyRules([]string{"Bash(Invoke-WebRequest:*)"})
	if _, hit := matchDeny(iwr, "powershell", map[string]any{
		"command": "Invoke-WebRequest https://curl.dev/x",
	}, ""); !hit {
		t.Fatal("powershell Invoke-WebRequest must be denied by Bash(Invoke-WebRequest:*)")
	}
	// PS 脚本分段语义与 bash 一致：复合段任一段命中即拒。
	if _, hit := matchDeny(rules, "powershell", map[string]any{
		"command": "Get-Date; curl http://evil.example",
	}, ""); !hit {
		t.Fatal("multi-segment PS script hitting deny in one segment must be denied")
	}
	// 未命中规则不误伤。
	if _, hit := matchDeny(rules, "powershell", map[string]any{"command": "Get-Date"}, ""); hit {
		t.Fatal("benign PS command must not be denied")
	}
	// 裸工具名规则同样生效。
	bare, _ := compileDenyRules([]string{"PowerShell"})
	if _, hit := matchDeny(bare, "powershell", map[string]any{"command": "Get-Date"}, ""); !hit {
		t.Fatal("bare PowerShell deny must hit")
	}
}

// 票 08 / GB-403：managed deny 的 server URL 精确比对被斜杠/端口拼写差异
// 击穿——归一化后（小写、去尾斜杠、默认端口折叠）必须命中。
func TestMatchesRuleURLNormalizationTicket08(t *testing.T) {
	rules := []config.MCPServerRule{{URL: "https://mcp.example.com"}}
	if !matchesRule("svc", "https://mcp.example.com/", rules) {
		t.Fatal("trailing slash on target must still hit deny")
	}
	if !matchesRule("svc", "https://mcp.example.com:443", rules) {
		t.Fatal("default port omitted on target must still hit deny")
	}
	rules2 := []config.MCPServerRule{{URL: "http://mcp.example.com:80/api"}}
	if !matchesRule("svc", "http://MCP.example.com/api/", rules2) {
		t.Fatal("case + trailing slash must still hit deny")
	}
	if matchesRule("svc", "https://other.example.com", rules) {
		t.Fatal("different host must not hit")
	}
}
