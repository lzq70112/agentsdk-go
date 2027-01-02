package skills

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 票 T28/#76：KeywordMatcher 词边界——"test" 不得命中 "latest"（裸子串
// 假激活）；整词命中仍须匹配。
func TestKeywordMatcherWordBoundary(t *testing.T) {
	m := KeywordMatcher{All: []string{"test"}}
	if res := m.Match(ActivationContext{Prompt: "run the latest suite"}); res.Matched {
		t.Fatalf("裸子串假激活：'test' 不应命中 'latest'")
	}
	if res := m.Match(ActivationContext{Prompt: "run the test suite"}); !res.Matched {
		t.Fatal("整词 'test' 应命中")
	}
	if res := m.Match(ActivationContext{Prompt: "re-test the flow"}); !res.Matched {
		t.Fatal("连字符分隔 're-test' 中的 'test' 应命中（分隔符算词边界）")
	}
	any := KeywordMatcher{Any: []string{"lint"}}
	if res := any.Match(ActivationContext{Prompt: "use eslint config"}); res.Matched {
		t.Fatalf("裸子串假激活：'lint' 不应命中 'eslint'")
	}
	if res := any.Match(ActivationContext{Prompt: "run lint now"}); !res.Matched {
		t.Fatal("整词 'lint' 应命中")
	}
}

// 票 T28/#76：DisableAutoActivation 默认值对齐官方——未写时自动激活
//（false）；显式 true 才禁用。
func TestDisableAutoActivationDefaultsToFalse(t *testing.T) {
	root := t.TempDir()
	write := func(rel, content string) {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(".agents", "skills", "auto", "SKILL.md"),
		strings.Join([]string{"---", "name: auto", "description: d", "---", "body"}, "\n"))
	write(filepath.Join(".agents", "skills", "manual", "SKILL.md"),
		strings.Join([]string{"---", "name: manual", "description: d", "disable-auto-activation: true", "---", "body"}, "\n"))

	regs, errs := LoadFromFS(LoaderOptions{ProjectRoot: root})
	if len(errs) > 0 {
		t.Fatalf("errs: %v", errs)
	}
	byName := map[string]Definition{}
	for _, r := range regs {
		byName[r.Definition.Name] = r.Definition
	}
	if byName["auto"].DisableAutoActivation {
		t.Fatal("未写 disable-auto-activation 应默认可自动激活（false，对齐官方）")
	}
	if !byName["manual"].DisableAutoActivation {
		t.Fatal("显式 true 应禁用自动激活")
	}
}
