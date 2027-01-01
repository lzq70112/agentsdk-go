package api

import "testing"

// 票 04 验收①：mcp__<server>__<tool>(param:pattern) 参数级 deny 规则——
// 命中参数的调用被拒且带规则原文，不命中参数的调用放行。deny 是安全边界，
// allow 面同构（官方 permissions 规则允许参数级匹配）。

func TestCompileDenyRulesMCPParamRule(t *testing.T) {
	compiled, unenforceable := compileDenyRules([]string{
		"mcp__fs__read_file(path:/etc/*)",
		"mcp__fs__write_file(path:)",
		"mcp__fs__no_parens",
	})
	// 无括号形态按既有裸工具名规则编译（合法），仅 "param:" 空值归畸形告警。
	if len(unenforceable) != 1 || unenforceable[0] != "mcp__fs__write_file(path:)" {
		t.Fatalf("expected only malformed rule unenforceable, got %v", unenforceable)
	}
	if len(compiled) != 2 {
		t.Fatalf("expected 2 compiled rules, got %d", len(compiled))
	}
	r := compiled[0]
	if r.kind != denyMCPParam {
		t.Fatalf("expected denyMCPParam kind, got %v", r.kind)
	}
	if r.tool != "mcp__fs__read_file" || r.mcpParam != "path" {
		t.Fatalf("unexpected rule tool=%q param=%q", r.tool, r.mcpParam)
	}
	if r.raw != "mcp__fs__read_file(path:/etc/*)" {
		t.Fatalf("raw not preserved: %q", r.raw)
	}
}

func TestMatchDenyMCPParam(t *testing.T) {
	rules, _ := compileDenyRules([]string{"mcp__fs__read_file(path:/etc/*)"})
	if _, hit := matchDeny(rules, "mcp__fs__read_file", map[string]any{"path": "/etc/passwd"}, ""); !hit {
		t.Fatal("expected deny hit for matching param")
	}
	if _, hit := matchDeny(rules, "mcp__fs__read_file", map[string]any{"path": "/home/user/a.txt"}, ""); hit {
		t.Fatal("expected no deny for non-matching param")
	}
	// 缺参数不命中（工具调用会因 schema 校验失败，不构成绕过面）。
	if _, hit := matchDeny(rules, "mcp__fs__read_file", map[string]any{}, ""); hit {
		t.Fatal("expected no deny when param missing")
	}
	// 非标量参数（对象）不参与标量匹配。
	if _, hit := matchDeny(rules, "mcp__fs__read_file", map[string]any{"path": map[string]any{"x": 1}}, ""); hit {
		t.Fatal("expected no deny for non-scalar param")
	}
	// 裸工具名 deny 对 mcp 工具仍然生效（既有语义不回退）。
	bare, _ := compileDenyRules([]string{"mcp__fs__read_file"})
	if _, hit := matchDeny(bare, "mcp__fs__read_file", map[string]any{"path": "x"}, ""); !hit {
		t.Fatal("expected bare mcp tool deny to hit")
	}
}

func TestMatchDenyMCPParamExact(t *testing.T) {
	rules, _ := compileDenyRules([]string{"mcp__db__query(table:users)"})
	if _, hit := matchDeny(rules, "mcp__db__query", map[string]any{"table": "users"}, ""); !hit {
		t.Fatal("expected exact param deny hit")
	}
	if _, hit := matchDeny(rules, "mcp__db__query", map[string]any{"table": "users_backup"}, ""); hit {
		t.Fatal("exact match must not prefix-match")
	}
	// 标量数字参数按字符串化后精确匹配（官方字符串口径的裁剪项）。
	numRules, _ := compileDenyRules([]string{"mcp__db__query(limit:0)"})
	if _, hit := matchDeny(numRules, "mcp__db__query", map[string]any{"limit": float64(0)}, ""); !hit {
		t.Fatal("expected numeric scalar param deny hit")
	}
}

func TestMatchAllowMCPParam(t *testing.T) {
	rules, unenf := compileAllowRules([]string{"mcp__fs__read_file(path:/var/log/*)"})
	if len(unenf) != 0 {
		t.Fatalf("mcp param allow rule should be enforceable, got %v", unenf)
	}
	if _, hit := matchAllow(rules, "mcp__fs__read_file", map[string]any{"path": "/var/log/syslog"}, ""); !hit {
		t.Fatal("expected allow hit for matching param")
	}
	if _, hit := matchAllow(rules, "mcp__fs__read_file", map[string]any{"path": "/etc/shadow"}, ""); hit {
		t.Fatal("expected no allow for non-matching param")
	}
}
