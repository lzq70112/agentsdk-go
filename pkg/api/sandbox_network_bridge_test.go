package api

import (
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/config"
)

// settingsNetworkAllowDomains 提取 settings.Sandbox.Network.AllowDomains（票
// 07：settings Sandbox 段从声明变为真实配置面）。空配置返回 nil。
func TestSettingsNetworkAllowDomains(t *testing.T) {
	if got := settingsNetworkAllowDomains(nil); got != nil {
		t.Fatalf("nil settings must yield nil, got %v", got)
	}

	domains := []string{"api.example.com", "*.cdn.example.com", "", "  "}
	enabled := true
	s := &config.Settings{Sandbox: &config.SandboxConfig{
		Enabled: &enabled,
		Network: &config.SandboxNetworkConfig{AllowDomains: domains},
	}}
	got := settingsNetworkAllowDomains(s)
	if len(got) != 2 || got[0] != "api.example.com" || got[1] != "*.cdn.example.com" {
		t.Fatalf("unexpected domains %v", got)
	}
}

// startSandboxNetworkProxy 接线面：白名单非空时启动本地代理且策略生效；
// 空白名单返回 nil（不接线，旧行为）。
func TestStartSandboxNetworkProxy(t *testing.T) {
	if np, err := startSandboxNetworkProxy(nil); np != nil || err != nil {
		t.Fatalf("empty allowlist must not wire proxy, got %v err %v", np, err)
	}

	np, err := startSandboxNetworkProxy([]string{"api.example.com"})
	if err != nil {
		t.Fatalf("start proxy: %v", err)
	}
	defer np.stop()
	if np.addr == "" || !strings.HasPrefix(np.addr, "127.0.0.1:") {
		t.Fatalf("expected local proxy addr, got %q", np.addr)
	}
	if err := np.policy.Validate("api.example.com"); err != nil {
		t.Fatalf("allowlisted host must pass policy: %v", err)
	}
	if err := np.policy.Validate("evil.example.com"); err == nil {
		t.Fatal("non-allowlisted host must be denied by policy")
	}
}
