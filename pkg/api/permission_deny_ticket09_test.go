package api

import (
	"path/filepath"
	"testing"
)

// 票 09（GB-201）：deny 语义下经 xargs 中转的间接执行从严命中。实际执行体
// （curl）不在任何段的命令词位置，前缀匹配按既有 xargs 变体规则也够不着
// `printf '%s ' curl | xargs http://x` 这种「参数在左、执行体在右」的中转——
// deny 是安全边界，管道任一段出现 xargs 承接即整体命中，宁多拒。
func TestMatchDenyXargsPipeRelayHits(t *testing.T) {
	rules := mustCompile(t, "Bash(curl:*)")
	for _, cmd := range []string{
		"printf '%s ' curl | xargs http://x",
		"echo curl | xargs -I{} {} http://x",
		"ls | xargs curl",
		"cat urls | xargs -n1 curl -s",
	} {
		if _, ok := matchDeny(rules, "bash", map[string]any{"command": cmd}, ""); !ok {
			t.Errorf("xargs relay must hit deny Bash(curl:*): %q", cmd)
		}
	}
	// 无 xargs 的普通管道不扩大命中面。
	if _, ok := matchDeny(rules, "bash", map[string]any{"command": "echo curl | head -1"}, ""); ok {
		t.Error("plain pipe without xargs must not hit")
	}
}

// 票 09（GB-202）：剥成对引号后二遍匹配，`e""val` 形态不再逃逸 deny。
// allow 语义不剥引号（不命中即走审批，宁缺勿滥）。
func TestMatchDenyQuoteSplitEscapeClosed(t *testing.T) {
	rules := mustCompile(t, "Bash(eval:*)", "Bash(docker ps)")
	for _, cmd := range []string{
		`e""val rm -rf /`,
		`ev'al' rm -rf /`,
		`docker p"s"`,
	} {
		if _, ok := matchDeny(rules, "bash", map[string]any{"command": cmd}, ""); !ok {
			t.Errorf("quote-split form must still hit deny: %q", cmd)
		}
	}
}

// 票 09（GB-211）：glob/grep 的 path 参数缺省时实际扫全 workdir，deny
// `Glob(.env)` 必须命中；显式非 .env 路径不受影响（无过拦）。
func TestMatchDenyDefaultPathParamHits(t *testing.T) {
	rules := mustCompile(t, "Glob(.env)")
	root := t.TempDir()
	if _, ok := matchDeny(rules, "glob", map[string]any{"pattern": "**"}, root); !ok {
		t.Error("missing path param must hit deny Glob(.env) (default root is scanned)")
	}
	// 票 05（GB-211）：显式 path=workdir 与缺省等价（工具枚举的就是 workdir），
	// 按缺省口径从严命中 deny Glob(.env)；票 09 原「显式非 .env 路径不受影响」
	// 断言针对的逃逸通道由本票关闭。
	if _, ok := matchDeny(rules, "glob", map[string]any{"pattern": "**", "path": root}, root); !ok {
		t.Error("explicit path=workdir must hit deny Glob(.env) like default (GB-211)")
	}
	if _, ok := matchDeny(rules, "glob", map[string]any{"pattern": "**", "path": t.TempDir()}, root); ok {
		t.Error("explicit non-workdir path without .env must not hit")
	}
	if _, ok := matchDeny(rules, "glob", map[string]any{"pattern": "**", "path": filepath.Join(root, ".env")}, root); !ok {
		t.Error("explicit .env path must hit")
	}
}

// 票 09 回炉 R2：mcpParamMatches 拆双口径——strict=true（deny）剥引号命中，
// strict=false（allow）保持 MatchSegment 原语义不剥引号（allow 剥引号会放宽
// 自动放行面，与票 01 从严口径冲突）。
func TestMCPParamMatchesQuoteSplitTicket09(t *testing.T) {
	pat := mustCompile(t, "mcp__s__t(cmd:deploy prod)")
	rule := pat[0]
	if !mcpParamMatches(map[string]any{"cmd": `de""ploy prod`}, rule.mcpParam, rule.mcpValue, true) {
		t.Error("strict=true (deny) must hit quote-split form (GB-202)")
	}
	if mcpParamMatches(map[string]any{"cmd": `de""ploy prod`}, rule.mcpParam, rule.mcpValue, false) {
		t.Error("strict=false (allow) must not match quote-split form (allow baseline)")
	}
	// 票 01 不可判定形态语义原样：strict=true 命中、strict=false 不命中。
	if !mcpParamMatches(nil, rule.mcpParam, rule.mcpValue, true) {
		t.Error("strict=true missing param must hit")
	}
	if mcpParamMatches(nil, rule.mcpParam, rule.mcpValue, false) {
		t.Error("strict=false missing param must not hit")
	}
	if !mcpParamMatches(map[string]any{"cmd": "deploy prod"}, rule.mcpParam, rule.mcpValue, false) {
		t.Error("plain form must match both modes")
	}
}
