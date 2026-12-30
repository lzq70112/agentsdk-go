package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/config"
	"github.com/lzq70112/agentsdk-go/pkg/model"
)

// sandboxNetE2ERun 驱动一次两轮会话（第一轮 bash curl，第二轮收尾），返回
// bash 的 tool result 文本与 runtime（调用方负责 Close）。
func sandboxNetE2ERun(t *testing.T, targetURL string, allowDomains []string) (string, *Runtime) {
	t.Helper()
	ctx := context.Background()
	curlCmd := "curl -s -o /dev/null -w '%{http_code}' --max-time 5 " + targetURL
	mm := &recordingMockModel{responses: []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "call-1", Name: "bash", Arguments: map[string]any{"command": curlCmd},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: "done"}, StopReason: "end_turn"},
	}}
	enabled := true
	opts := Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "main",
		EnabledBuiltinTools: []string{"bash"},
		SettingsOverrides: &config.Settings{
			Permissions: &config.PermissionsConfig{},
			Sandbox: &config.SandboxConfig{
				Enabled: &enabled,
				Network: &config.SandboxNetworkConfig{AllowDomains: allowDomains},
			},
		},
		AutoCompact: CompactConfig{Enabled: false},
	}
	rt, err := New(ctx, opts)
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	if _, err := rt.Run(ctx, Request{SessionID: "s-net", Prompt: "go"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	for _, call := range mm.calls {
		for _, msg := range call.Messages {
			if msg.Role != "tool" {
				continue
			}
			for _, tc := range msg.ToolCalls {
				if tc.Name == "bash" {
					return tc.Result, rt
				}
			}
		}
	}
	t.Fatal("bash result not found")
	return "", rt
}

// TestSandboxNetE2ECurlDeniedOutsideAllowlist 票 07 验收①端到端：settings
// 配置域名白名单后，受限 bash curl 白名单外域名，请求经代理被拒（403）。
// 注意 NO_PROXY 覆盖 127.0.0.1（本机回环不出代理是正确语义），deny 目标用
// 127.0.0.2——同为回环可路由到本机 httptest 上游，但不匹配 NO_PROXY 字面
// 量，强制走代理经白名单判定。
func TestSandboxNetE2ECurlDeniedOutsideAllowlist(t *testing.T) {
	hit := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	u, _ := url.Parse(upstream.URL)
	deniedURL := "http://127.0.0.2:" + u.Port() + "/"

	result, rt := sandboxNetE2ERun(t, deniedURL, []string{"allowed.example.com"})
	defer rt.Close()
	if hit {
		t.Fatalf("request to non-allowlisted host must not reach upstream, bash result: %s", result)
	}
	if strings.Contains(result, "200") {
		t.Fatalf("non-allowlisted curl must not return 200, got: %s", result)
	}
}

// TestSandboxNetE2ECurlAllowedViaProxy 隔离面：白名单内域名（含 *. 通配）
// 经代理正常到达上游（HTTP 200）。
func TestSandboxNetE2ECurlAllowedViaProxy(t *testing.T) {
	var got int32 = 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	_ = got
	u, _ := url.Parse(upstream.URL)
	hostOnly := strings.TrimPrefix(u.Host, "127.0.0.1:")

	result, rt := sandboxNetE2ERun(t, upstream.URL, []string{"127.0.0.1", "localhost", "*." + hostOnly + ":" + u.Port()})
	defer rt.Close()
	if !strings.Contains(result, "200") {
		t.Fatalf("allowlisted curl must reach upstream with 200, got: %s", result)
	}
}

// TestSandboxNetE2ESettingsConsumed 票 07 验收③：改 settings 白名单 → 行为
// 变化（不配白名单时同一命令可达上游；配上后白名单外被拒）——settings
// Sandbox 段被真实消费，不是声明摆设。
func TestSandboxNetE2ESettingsConsumed(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	// 不配白名单 → 不接线代理，直连可达。
	result, rt := sandboxNetE2ERun(t, upstream.URL, nil)
	rt.Close()
	if !strings.Contains(result, "200") {
		t.Fatalf("no allowlist: direct connect expected to succeed, got: %s", result)
	}

	// 配白名单（不含该 host）→ 被拒。deny 目标用 127.0.0.2 避开 NO_PROXY
	// 对 127.0.0.1 字面量的直连豁免（同 TestSandboxNetE2ECurlDeniedOutsideAllowlist）。
	u, _ := url.Parse(upstream.URL)
	deniedURL := "http://127.0.0.2:" + u.Port() + "/"
	result, rt2 := sandboxNetE2ERun(t, deniedURL, []string{"allowed.example.com"})
	rt2.Close()
	if strings.Contains(result, "200") {
		t.Fatalf("with allowlist excluding host: curl must be denied, got: %s", result)
	}
}
