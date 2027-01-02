package api

import (
	"strings"
	"testing"
)

// 票 32 / GAP #84：powershell 调用继承 bash 工具的 selector 规则（对齐 deny
// 侧 powershellInheritsBash），裸 Bash 规则不外推。allow 免审批放行面下，
// PS 调用必须整条命中白名单才放行，否则走审批。
func TestAllowPowershellInheritsBashSelectors(t *testing.T) {
	compiled, unenforceable := compileAllowRules([]string{"Bash(git status)"})
	if len(unenforceable) != 0 {
		t.Fatalf("rule should be enforceable: %v", unenforceable)
	}
	if _, hit := matchAllow(compiled, "powershell", map[string]any{"command": "git status"}, ""); !hit {
		t.Fatal("powershell should inherit bash selector allow rule for matching command")
	}
	if _, hit := matchAllow(compiled, "powershell", map[string]any{"command": "Remove-Item C:\\"}, ""); hit {
		t.Fatal("powershell non-matching command must not be allow-free")
	}

	// 裸 Bash 规则不外推：整个 bash 工具放行 ≠ powershell 放行。
	bare, _ := compileAllowRules([]string{"Bash"})
	if _, hit := matchAllow(bare, "powershell", map[string]any{"command": "git status"}, ""); hit {
		t.Fatal("bare Bash allow rule must not extend to powershell")
	}
	// bash 调用本身仍命中。
	if _, hit := matchAllow(compiled, "bash", map[string]any{"command": "git status"}, ""); !hit {
		t.Fatal("bash matching command must stay allowed")
	}
}

// 票 32 / GAP #84：matchAllow 返回全部命中规则（" | " 连接），审计日志据此
// 列出完整命中面，消除「第一条」歧义。
func TestAllowAuditReturnsAllMatchingRules(t *testing.T) {
	compiled, unenforceable := compileAllowRules([]string{"Bash(git status)", "Bash(git:*)"})
	if len(unenforceable) != 0 {
		t.Fatalf("rules should be enforceable: %v", unenforceable)
	}
	rule, hit := matchAllow(compiled, "bash", map[string]any{"command": "git status"}, "")
	if !hit {
		t.Fatal("both rules should match `git status`")
	}
	if !strings.Contains(rule, "Bash(git status)") || !strings.Contains(rule, "Bash(git:*)") {
		t.Fatalf("returned rule text should list ALL matched rules, got %q", rule)
	}
	if !strings.Contains(rule, " | ") {
		t.Fatalf("multi-hit should join with ' | ', got %q", rule)
	}
}
