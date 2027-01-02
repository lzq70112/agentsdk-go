package tool

import (
	"testing"
)

// 票 16：#42 过滤前缀语义 / #43 secrets 高置信族 / #44 additionalProperties。

// TestMCPToolFilterServerPrefix 固化 #42：disabled=[mcp__srv] 或 [mcp__srv__*]
// 或裸 [srv] → 该 server 全部工具被禁；单工具精确禁用不回归；enabled 前缀放行。
func TestMCPToolFilterServerPrefix(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		disabled   []string
		enabled    []string
		remoteName string // server 侧原名
		localName  string // registry 登记名
		want       bool
	}{
		{"disabled mcp__srv blocks all", []string{"mcp__srv"}, nil, "greet", "srv__greet", false},
		{"disabled mcp__srv__* blocks all", []string{"mcp__srv__*"}, nil, "greet", "srv__greet", false},
		{"disabled bare srv blocks all", []string{"srv"}, nil, "greet", "srv__greet", false},
		{"disabled mcp-prefixed local name", []string{"mcp__srv"}, nil, "greet", "mcp__srv__greet", false},
		{"other server unaffected", []string{"mcp__srv"}, nil, "greet", "other__greet", true},
		{"single tool precise disable still works", []string{"srv__greet"}, nil, "greet", "srv__greet", false},
		{"single tool precise disable no collateral", []string{"srv__greet"}, nil, "other", "srv__other", true},
		{"enabled prefix admits whole server", nil, []string{"mcp__srv"}, "greet", "srv__greet", true},
		{"enabled prefix blocks other server", nil, []string{"mcp__srv"}, "greet", "other__greet", false},
	}
	for _, tc := range cases {
		f := newMCPToolFilter(tc.enabled, tc.disabled)
		if got := f.allows(tc.remoteName, tc.localName); got != tc.want {
			t.Fatalf("%s: allows(%q,%q) = %v, want %v", tc.name, tc.remoteName, tc.localName, got, tc.want)
		}
	}
}

// TestSecretPatternsHighConfidenceFamilies 表驱动 #43：JWT/AIza/sk_live_/URL
// 凭据/Bearer 样本命中；普通 token 样本不命中。
func TestSecretPatternsHighConfidenceFamilies(t *testing.T) {
	t.Parallel()
	hits := []struct {
		name    string
		content string
	}{
		// 样本经运行时拼接构造，避免被 GitHub secret scanning 对测试字面量的误报（GH013）。
		{"jwt", "eyJhbGciOiJIUzI1NiJ9." + "eyJzdWIiOiIxMjM0NTY3ODkwIn0." + "dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U"},
		{"google api key", "key=" + "AIzaSy" + "A-1234567890abcdefghijklmnopqrstuv"},
		{"stripe live", "sk_live_" + "51H8xYzAbCdEfGhIjKlMnOpQr"},
		{"url credentials", "postgres://admin:s3cr3tpass@db.example.com:5432/app"},
		{"bearer header", "Authorization: Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9xx"},
	}
	for _, tc := range hits {
		if err := ScanSecrets(tc.content); err == nil {
			t.Fatalf("%s must be detected as secret", tc.name)
		}
	}
	misses := []struct {
		name    string
		content string
	}{
		{"ordinary token word", "the session token expired, please re-login"},
		{"plain url", "https://db.example.com:5432/app"},
		{"short bearer", "Bearer abc"},
		{"sk test key", "sk_test_123456"},
		{"ey prefix only", "eyJjustsomebase64notajwt"},
		{"code snippet", "config.APIKey = os.Getenv(\"API_KEY\")"},
	}
	for _, tc := range misses {
		if err := ScanSecrets(tc.content); err != nil {
			t.Fatalf("%s must NOT be flagged, got %v", tc.name, err)
		}
	}
}

// TestValidatorAdditionalProperties 固化 #44：additionalProperties=false →
// 未知参数被拒；缺省（未设）→ 不拒。
func TestValidatorAdditionalProperties(t *testing.T) {
	t.Parallel()
	v := DefaultValidator{}
	schema := &JSONSchema{
		Type:       "object",
		Properties: map[string]interface{}{"query": map[string]interface{}{"type": "string"}},
		Required:   []string{"query"},
	}
	params := map[string]interface{}{"query": "hi", "extra": "oops"}

	closed := *schema
	strict := false
	closed.AdditionalProperties = &strict
	if err := v.Validate(params, &closed); err == nil {
		t.Fatal("additionalProperties=false must reject unknown fields")
	}

	open := *schema
	permissive := true
	open.AdditionalProperties = &permissive
	if err := v.Validate(params, &open); err != nil {
		t.Fatalf("additionalProperties=true must admit unknown fields, err = %v", err)
	}

	unset := *schema // 缺省（未设）不拒
	if err := v.Validate(params, &unset); err != nil {
		t.Fatalf("unset additionalProperties must not reject, err = %v", err)
	}
}
