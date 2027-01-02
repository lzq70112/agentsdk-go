package toolbuiltin

import (
	"net/url"
	"strings"
	"testing"
)

func parseTestURL(raw string) (*url.URL, error) { return url.Parse(raw) }

// 票 11：SSRF 预检不存在 fail-open 路径——解析不了的 host 从严拒绝，
// 整数/八进制/十六进制等价形态必须被识别为内网而不是当普通域名放行。

// TestWebFetchNumericIPFormsTreatedAsIntranet：纯数字/混合进制形态
// （2130706433=127.0.0.1、0x7f.1、0177.0.0.1 等）归一化后必须判为内网，
// 不再走「ParseIP 失败 → 非内网」的 fail-open 分支。
func TestWebFetchNumericIPFormsTreatedAsIntranet(t *testing.T) {
	for _, host := range []string{
		"2130706433",   // decimal = 127.0.0.1
		"0x7f.1",       // hex mixed = 127.0.0.1
		"0177.0.0.1",   // octal = 127.0.0.1
		"0x7f000001",   // hex = 127.0.0.1
		"127.1",        // 省略形态 = 127.0.0.1
		"0x7f.0x0.0.1", // hex mixed 四段
		"3232235521",   // decimal = 192.168.0.1（私网）
		"0xA.0.0.1",    // hex = 10.0.0.1（私网）
	} {
		if !isWebFetchIntranetHost(host) {
			t.Fatalf("numeric form %q must be recognized as intranet", host)
		}
	}
	// 合法公网域名不受影响：仍按非内网处理。
	for _, host := range []string{"example.com", "sub.example.org", "xn--e1afmkfd.xn--p1ai"} {
		if isWebFetchIntranetHost(host) {
			t.Fatalf("domain %q must stay non-intranet", host)
		}
	}
}

// TestWebFetchDialRejectsNonCanonicalIntranetLiteral：等价数字形态虽然
// 语义上等价于 loopback/私网字面量，但不属于「本地明文服务」的 canonical
// 直抓豁免面——dial 复核必须从严拒绝。
func TestWebFetchDialRejectsNonCanonicalIntranetLiteral(t *testing.T) {
	for _, addr := range []string{
		"2130706433:80",
		"0x7f.1:8080",
		"0177.0.0.1:443",
		"127.1:80",
		"3232235521:80",
	} {
		err := checkWebFetchDialAddr(addr)
		if err == nil {
			t.Fatalf("non-canonical intranet literal %q must be rejected (fail-closed)", addr)
		}
		if !strings.Contains(err.Error(), "fail-closed") {
			t.Fatalf("error should be fail-closed rejection, got: %v", err)
		}
	}
	// canonical 字面量维持既有 loopback 直抓豁免，不误伤。
	for _, addr := range []string{"127.0.0.1:80", "localhost:8080", "[::1]:80"} {
		if err := checkWebFetchDialAddr(addr); err != nil {
			t.Fatalf("canonical literal %q must stay allowed: %v", addr, err)
		}
	}
	// 纯数字但等价于公网 IP 的形态不阻断（归一化 ≠ 一刀切封数字）。
	if err := checkWebFetchDialAddr("134744072:80"); err != nil { // 8.8.8.8
		t.Fatalf("numeric public form must stay allowed: %v", err)
	}
}

// TestWebFetchDialRejectsMalformedHost：既不是 IP 形态也不是合法域名的
// host，dial 复核从严拒绝——不存在「解析不了就放行」的路径。
func TestWebFetchDialRejectsMalformedHost(t *testing.T) {
	for _, addr := range []string{
		"bad host:80",
		"exa\"mple.com:80",
		"-leading-hyphen.example.com:80",
	} {
		err := checkWebFetchDialAddr(addr)
		if err == nil {
			t.Fatalf("malformed host %q must be rejected (fail-closed)", addr)
		}
		if !strings.Contains(err.Error(), "fail-closed") {
			t.Fatalf("error should be fail-closed rejection, got: %v", err)
		}
	}
}

// TestWebFetchRedirectToNumericIntranetBlocked：公网跳等价数字形态内网
// （畸形写法）必须被拦——redirect 预检同样不存在 fail-open。
func TestWebFetchRedirectToNumericIntranetBlocked(t *testing.T) {
	public, _ := parseTestURL("https://attacker.example/relay")
	for _, target := range []string{
		"http://2130706433/x",
		"http://0x7f.1/x",
		"http://0177.0.0.1/x",
	} {
		tu, err := parseTestURL(target)
		if err != nil {
			t.Fatalf("parse %s: %v", target, err)
		}
		if err := checkWebFetchRedirectTarget(public, tu); err == nil {
			t.Fatalf("public -> %s must be blocked", target)
		}
	}
	// 畸形非域名形态的重定向目标同样从严拒绝（直接构造 URL，绕过 url.Parse
	// 自身对畸形 host 的拒绝）。
	malformed := &url.URL{Scheme: "http", Host: "bad host"}
	if err := checkWebFetchRedirectTarget(public, malformed); err == nil {
		t.Fatal("malformed redirect target must be rejected (fail-closed)")
	}
}

// TestWebFetchCanonicalDomainStillAllowed：合法域名（含下划线标签、
// 多级子域、尾部点）不因 fail-closed 收严被误拒。
func TestWebFetchCanonicalDomainStillAllowed(t *testing.T) {
	for _, host := range []string{
		"example.com",
		"sub.example.org",
		"my_host.example.com",
		"example.com.",
		"xn--e1afmkfd.xn--p1ai",
	} {
		if !isWebFetchValidHostname(host) {
			t.Fatalf("valid domain %q must not be rejected", host)
		}
	}
}
