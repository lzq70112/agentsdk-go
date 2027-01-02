package api

import (
	"path/filepath"
	"testing"
)

// 票 05（GB-211）：显式目录锚点不得成为 deny 规则的等价逃逸通道——path=workdir
// 时工具实际枚举的就是 workdir，与缺省 path 等价，必须按缺省口径从严命中。
func TestMatchDenyExplicitWorkdirPathHitsLikeDefault(t *testing.T) {
	rules := mustCompile(t, "Glob(.env)")
	root := t.TempDir()
	if _, ok := matchDeny(rules, "glob", map[string]any{"pattern": "**", "path": root}, root); !ok {
		t.Error("explicit path=workdir must hit deny Glob(.env) (default-root scan is equivalent)")
	}
	// 大小写不同的盘符/段写法（Windows 常见）同样从严命中，不留同义异形口子。
	if _, ok := matchDeny(rules, "glob", map[string]any{"pattern": "**", "path": filepath.ToSlash(root)}, root); !ok {
		t.Error("explicit path=workdir (slash form) must hit deny Glob(.env)")
	}
	// 否定规则挖除后（! 挖除命中）不从严命中：无正模式命中即不拒。
	unguarded := mustCompile(t, "Glob(!"+filepath.Join(root, "secret")+")")
	if _, ok := matchDeny(unguarded, "glob", map[string]any{"pattern": "**", "path": root}, root); ok {
		t.Error("negate-only rule set must not hit default/workdir enumeration")
	}
}

// 票 05（GB-211）验收边界：显式 workdir 之外路径仍按既有边界校验评估，不因
// 本票从严逻辑扩大拒面。
func TestMatchDenyExplicitOutsideWorkdirStillRuleEvaluated(t *testing.T) {
	rules := mustCompile(t, "Glob(.env)")
	root := t.TempDir()
	if _, ok := matchDeny(rules, "glob", map[string]any{"pattern": "**", "path": t.TempDir()}, root); ok {
		t.Error("explicit non-workdir path without .env must not hit")
	}
	if _, ok := matchDeny(rules, "glob", map[string]any{"pattern": "**", "path": filepath.Join(root, ".env")}, root); !ok {
		t.Error("explicit .env path must still hit")
	}
}
