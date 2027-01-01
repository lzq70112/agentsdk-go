package sandbox

import (
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"
)

// DomainAllowList guards outbound hosts against a normalized white-list.
type DomainAllowList struct {
	mu    sync.RWMutex
	allow []string
}

// NewDomainAllowList creates an allowlist seeded with hosts.
func NewDomainAllowList(allowed ...string) *DomainAllowList {
	p := &DomainAllowList{}
	for _, host := range allowed {
		p.Allow(host)
	}
	return p
}

// Allow permits traffic towards host (exact or suffix match).
func (p *DomainAllowList) Allow(host string) {
	if p == nil {
		return
	}
	norm := normalizeHost(host)
	if norm == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, existing := range p.allow {
		if existing == norm {
			return
		}
	}
	p.allow = append(p.allow, norm)
}

// Allowed returns the normalised domains kept by the policy.
func (p *DomainAllowList) Allowed() []string {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]string, len(p.allow))
	copy(out, p.allow)
	return out
}

// Validate ensures host belongs to the allowlist.
func (p *DomainAllowList) Validate(host string) error {
	if p == nil {
		return fmt.Errorf("%w: policy not initialised", ErrDomainDenied)
	}
	target := normalizeHost(host)
	if target == "" {
		return fmt.Errorf("%w: empty host", ErrDomainDenied)
	}

	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, allowed := range p.allow {
		if matchesHost(target, allowed) {
			return nil
		}
	}
	return fmt.Errorf("%w: %s", ErrDomainDenied, target)
}

func normalizeHost(input string) string {
	host := strings.TrimSpace(strings.ToLower(input))
	if host == "" {
		return ""
	}
	if strings.Contains(host, "://") {
		if u, err := url.Parse(host); err == nil {
			host = u.Host
		}
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	} else if strings.HasPrefix(host, "[") && strings.Contains(host, "]") {
		if u, err := url.Parse("http://" + host); err == nil {
			host = strings.Trim(u.Host, "[]")
		}
	}
	host = strings.Trim(host, "[]")
	host = strings.TrimPrefix(host, ".")
	return host
}

func matchesHost(target, allowed string) bool {
	if allowed == "" {
		return false
	}
	if target == allowed {
		return true
	}
	// 网段规则（票 08 / GB-205）：`192.168.*` 这类前缀通配对后缀匹配器是
	// 死配置（默认白名单里的私有网段从未生效），对 IP 字面量目标启用前缀
	// 语义；CIDR 形态按网段判定。只对 IP 字面量生效——10.evil.com 不得
	// 借 "10.*" 混过。
	if isIPWildcardRule(allowed) {
		ip := net.ParseIP(target)
		if ip == nil {
			return false
		}
		if strings.HasSuffix(allowed, ".*") {
			prefix := strings.TrimSuffix(allowed, ".*")
			return strings.HasPrefix(target+".", prefix+".")
		}
		if _, ipnet, err := net.ParseCIDR(allowed); err == nil {
			return ipnet.Contains(ip)
		}
		return false
	}
	// wildcard prefix：必须命中「.suffix」边界，避免 notexample.com 误匹配
	// *.example.com（票 07 验收②钉住的规则行为）。
	if strings.HasPrefix(allowed, "*.") {
		suffix := strings.TrimPrefix(allowed, "*.")
		return strings.HasSuffix(target, "."+suffix) || target == suffix
	}
	return strings.HasSuffix(target, "."+allowed)
}

// isIPWildcardRule 报告 allowed 是否 IP 网段规则形态：a.b.* 通配或 CIDR。
func isIPWildcardRule(allowed string) bool {
	if strings.Contains(allowed, "/") {
		_, _, err := net.ParseCIDR(allowed)
		return err == nil
	}
	if !strings.HasSuffix(allowed, ".*") {
		return false
	}
	prefix := strings.TrimSuffix(allowed, ".*")
	if prefix == "" {
		return false
	}
	for _, seg := range strings.Split(prefix, ".") {
		if seg == "" {
			return false
		}
		for _, r := range seg {
			if (r < '0' || r > '9') && r != 'x' && r != 'X' {
				return false
			}
		}
	}
	return true
}

// ValidateResolvedAddress 对「域名 + 解析地址」组合复核（票 08 / GB-205
// DNS rebinding）：解析出的 IP 落在内网（loopback/私网/链路本地/未指定）
// 且该 IP 未被白名单放行时拒绝——公网域名被 rebinding 到内网是典型攻击
// 面；公网 IP 不强制过白名单（白名单是域名面，公网段无穷枚举不现实）。
// addr 为 host:port 或纯 IP；非 IP 字面量（DNS 失败等）返回域名判定结果，
// 由连接层报错。
func (p *DomainAllowList) ValidateResolvedAddress(host, addr string) error {
	if p == nil {
		return fmt.Errorf("%w: policy not initialised", ErrDomainDenied)
	}
	if err := p.Validate(host); err != nil {
		return err
	}
	rip, _, err := net.SplitHostPort(addr)
	if err != nil {
		rip = addr
	}
	rip = strings.Trim(rip, "[]")
	ip := net.ParseIP(rip)
	if ip == nil || !isIntranetIP(ip) {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, allowed := range p.allow {
		if matchesHost(strings.ToLower(rip), allowed) {
			return nil
		}
	}
	return fmt.Errorf("%w: %s resolved to intranet %s outside allowlist (dns rebinding check)", ErrDomainDenied, host, rip)
}

// isIntranetIP 报告 IP 是否内网面：loopback、私网（RFC1918/ULA）、链路本地、
// 未指定地址。
func isIntranetIP(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified()
}
