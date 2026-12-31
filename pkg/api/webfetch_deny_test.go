package api

import (
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

func TestCompileDenyRulesWebFetchDomain(t *testing.T) {
	compiled, unenforceable := compileDenyRules([]string{
		"WebFetch(example.com)",
		"WebFetch(*.internal.corp)",
		"webfetch",
		"WebFetch(https://example.com/path)", // 误用：URL 全文，应判为不可执行
		"WebFetch()",                         // 空 target
		"WebFetch(exa..com)",                 // 空段
	})
	if len(unenforceable) != 3 {
		t.Fatalf("expected 3 unenforceable, got %v", unenforceable)
	}
	if len(compiled) != 3 {
		t.Fatalf("expected 3 compiled, got %+v", compiled)
	}
	kinds := map[string]bool{"WebFetch(example.com)": true, "WebFetch(*.internal.corp)": true, "webfetch": false}
	for _, r := range compiled {
		if r.tool != "webfetch" {
			t.Fatalf("bad tool: %+v", r)
		}
		wantKind := denyDomain
		if !kinds[r.raw] {
			wantKind = denyBare
		}
		if r.kind != wantKind {
			t.Fatalf("rule %q: kind=%v want %v", r.raw, r.kind, wantKind)
		}
	}
}

func TestMatchDenyWebFetchDomain(t *testing.T) {
	rules, _ := compileDenyRules([]string{"WebFetch(example.com)", "WebFetch(*.internal.corp)"})
	cases := []struct {
		url  string
		want bool
	}{
		{"https://example.com/page", true},
		{"https://EXAMPLE.com/x", true},
		{"https://docs.example.com/x", true}, // 子域命中
		{"http://notexample.com/x", false},
		{"https://internal.corp/x", false},   // 裸域不命中 *.internal.corp
		{"https://a.internal.corp/x", true},  // 通配命中
		{"https://other.com/x", false},
		{"", false},
		{"not a url", false},
	}
	for _, tc := range cases {
		_, hit := matchDeny(rules, "webfetch", map[string]any{"url": tc.url}, "")
		if hit != tc.want {
			t.Errorf("url %q: hit=%v want %v", tc.url, hit, tc.want)
		}
	}
}

func TestMatchDenyWebFetchBareRule(t *testing.T) {
	rules, _ := compileDenyRules([]string{"webfetch"})
	_, hit := matchDeny(rules, "webfetch", map[string]any{"url": "https://anything.com"}, "")
	if !hit {
		t.Fatal("bare webfetch deny should reject any url")
	}
}

func TestRegisterToolsWebFetchWired(t *testing.T) {
	registry := tool.NewRegistry()
	opts := Options{ProjectRoot: t.TempDir(), EnabledBuiltinTools: []string{"webfetch"}}
	if _, _, err := registerTools(registry, opts, nil, nil); err != nil {
		t.Fatalf("register tools: %v", err)
	}
	impl, err := registry.Get("webfetch")
	if err != nil {
		t.Fatalf("webfetch not registered: %v", err)
	}
	schema := impl.Schema()
	if schema == nil || schema.Properties["url"] == nil || schema.Properties["prompt"] == nil {
		t.Fatalf("webfetch schema mismatch: %+v", schema)
	}
}
