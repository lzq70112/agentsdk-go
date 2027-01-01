package sandbox

import "testing"

// 票 08 / GB-205：CONNECT 目标 host 解析出的 IP 落在内网/loopback 而白名单
// 只放行公网域名时拒绝（DNS rebinding 复核）——经 Dial Control 钩子在建立
// 连接前拦截。
func TestProxyResolvedIPCheckTicket08(t *testing.T) {
	if err := NewDomainAllowList("example.com").ValidateResolvedAddress("evil.example", "192.168.1.5:443"); err == nil {
		t.Fatal("rebinding target 192.168.1.5 must be denied")
	}
	if err := NewDomainAllowList("example.com").ValidateResolvedAddress("example.com", "93.184.216.34:443"); err != nil {
		t.Fatalf("public IP should pass: %v", err)
	}
}
