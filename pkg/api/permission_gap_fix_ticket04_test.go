package api

import (
	"path/filepath"
	"testing"
)

// 票 04 #1：view_image schema 主参数键为 "path"（view_image.go Required:
// ["path"]），filePathTools 此前误写 "file_path" 导致 view_image 的 deny/allow
// 路径规则永不命中（deny 全拒失效、allow 失效）。
func TestViewImageFilePathRuleKey(t *testing.T) {
	if key := filePathTools["view_image"]; key != "path" {
		t.Fatalf("filePathTools[view_image] = %q, want \"path\"", key)
	}
	if got := fileToolCallPath("view_image", map[string]any{"path": "secret/x.png"}); got != "secret/x.png" {
		t.Fatalf("fileToolCallPath(view_image, path) = %q, want secret/x.png", got)
	}
	// deny 规则命中：相对模式锚 workdir，传绝对路径验证拒绝。
	denyPos, unenf := compileDenyRules([]string{"view_image(secret/**)"})
	if len(unenf) != 0 {
		t.Fatalf("ViewImage selector unexpectedly unenforceable: %v", unenf)
	}
	root := t.TempDir()
	if rule, hit := matchDeny(denyPos, "view_image", map[string]any{"path": filepath.Join(root, "secret", "x.png")}, root); !hit {
		t.Fatalf("deny rule for view_image did not hit (rule=%q)", rule)
	}
	// allow 规则命中并放行。
	allow, unenfA := compileAllowRules([]string{"view_image(public/**)"})
	if len(unenfA) != 0 {
		t.Fatalf("allow selector unexpectedly unenforceable: %v", unenfA)
	}
	if _, hit := matchAllow(allow, "view_image", map[string]any{"path": filepath.Join(root, "public", "a.png")}, root); !hit {
		t.Fatal("allow rule for view_image did not hit")
	}
}

// 票 04 #15：allow 面对齐 deny 缺省从严口径——path 缺省时无 path 的 allow
// 规则不自动放行（与 deny 单独存在时行为一致：转审批）。
func TestAllowDefaultPathDoesNotAutoAllow(t *testing.T) {
	allow, unenf := compileAllowRules([]string{"Read(src/**)"})
	if len(unenf) != 0 {
		t.Fatalf("unexpected unenforceable: %v", unenf)
	}
	root := t.TempDir()
	// path 缺省：allow 不命中（从严 = 转审批），不因规则存在而自动放行。
	if _, hit := matchAllow(allow, "read", map[string]any{}, root); hit {
		t.Fatal("allow rule auto-allowed a default-path call; want hold for approval")
	}
	// 显式 path 在规则内：照常命中。
	if _, hit := matchAllow(allow, "read", map[string]any{"file_path": filepath.Join(root, "src", "a.go")}, root); !hit {
		t.Fatal("allow rule should hit explicit in-scope path")
	}
}

// 票 04 #23：restrict 交集按归一化键比对——语义等价但书写不同的规则不被误剔。
func TestRestrictIntersectionCanonicalKeys(t *testing.T) {
	// 同一语义规则：raw 书写不同（大小写 + 空白差异）。
	a, unenfA := compileAllowRules([]string{"Bash(git status)"})
	b, unenfB := compileAllowRules([]string{"  bash( git   status )  "})
	if len(unenfA)+len(unenfB) != 0 {
		t.Fatalf("unexpected unenforceable: %v %v", unenfA, unenfB)
	}
	if allowRuleCanonicalKey(a[0]) != allowRuleCanonicalKey(b[0]) {
		t.Fatalf("canonical keys differ: %q vs %q", allowRuleCanonicalKey(a[0]), allowRuleCanonicalKey(b[0]))
	}
	// 语义不同的规则键必须不同（交集不能误收）。
	c, _ := compileAllowRules([]string{"Bash(git push)"})
	if allowRuleCanonicalKey(a[0]) == allowRuleCanonicalKey(c[0]) {
		t.Fatal("distinct rules share canonical key")
	}
	// 端到端：restrict 档位下等价书写规则不被剔除。
	sessionRules := []string{"bash( git   status )"}
	staticCompiled := a
	sessionCompiled, _ := compileAllowRules(sessionRules)
	found := false
	for _, r := range sessionCompiled {
		for _, s := range staticCompiled {
			if allowRuleCanonicalKey(r) == allowRuleCanonicalKey(s) {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("semantically equivalent session rule was dropped from restrict intersection")
	}
}
