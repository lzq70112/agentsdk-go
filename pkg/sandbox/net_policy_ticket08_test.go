package sandbox

import "testing"

// 票 08 / GB-205：默认网段规则 `192.168.*` 等前缀通配对后缀匹配器是死配置，
// 改为对 IP 字面量目标生效的前缀语义；同时支持 CIDR 网段规则。
func TestMatchesHostIPWildcardAndCIDRTicket08(t *testing.T) {
	p := NewDomainAllowList("192.168.*", "10.*", "172.16.0.0/12", "example.com")
	cases := []struct {
		host string
		ok   bool
	}{
		{"192.168.1.1", true},
		{"10.2.3.4", true},
		{"172.16.5.5", true},
		{"172.31.255.255", true},
		{"192.169.0.1", false},
		{"172.32.0.1", false},
		// 网段通配只对 IP 字面量生效：10.evil.com 不得借 "10.*" 混过
		{"10.evil.com", false},
		// 域名规则不受影响
		{"sub.example.com", true},
		{"example.org", false},
	}
	for _, tc := range cases {
		err := p.Validate(tc.host)
		if tc.ok && err != nil {
			t.Fatalf("host %q should be allowed, got %v", tc.host, err)
		}
		if !tc.ok && err == nil {
			t.Fatalf("host %q should be denied", tc.host)
		}
	}
}

// 票 08 / GB-205（rebinding）：非内网字面量 host 解析到内网 IP 必须拒绝；
// 内网字面量 host（IP 直连 / localhost）不受影响；公网 IP 正常放行。
func TestValidateResolvedAddressTicket08P(t *testing.T) {
	p := NewDomainAllowList("192.168.*", "10.*", "example.com", "localhost", "127.0.0.1")
	cases := []struct {
		host string
		addr string
		deny bool
	}{
		{"evil.example", "192.168.1.5:443", true},
		{"evil.example", "127.0.0.1:80", true},
		{"evil.example", "10.0.0.7:8443", true},
		{"192.168.1.5", "192.168.1.5:443", false},
		{"localhost", "127.0.0.1:80", false},
		{"example.com", "93.184.216.34:443", false},
	}
	for _, tc := range cases {
		err := p.ValidateResolvedAddress(tc.host, tc.addr)
		if tc.deny && err == nil {
			t.Fatalf("host %q -> %s should be denied (DNS rebinding)", tc.host, tc.addr)
		}
		if !tc.deny && err != nil {
			t.Fatalf("host %q -> %s should be allowed, got %v", tc.host, tc.addr, err)
		}
	}
}
