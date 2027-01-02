package sandbox

import (
	"errors"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestAllowlistProxyPlainHTTPRebindingDenied 票 17 / #5：白名单域名解析到
// 内网 IP 时，plain HTTP 面与 CONNECT 面同口径拒绝（DNS rebinding 防护）。
func TestAllowlistProxyPlainHTTPRebindingDenied(t *testing.T) {
	origResolve := resolveTCPAddr
	resolveTCPAddr = func(network, addr string) (*net.TCPAddr, error) {
		return &net.TCPAddr{IP: net.IPv4(192, 168, 1, 5), Port: 80}, nil
	}
	t.Cleanup(func() { resolveTCPAddr = origResolve })

	proxy := NewAllowlistProxy(NewDomainAllowList("allowed.example.com"))
	t.Cleanup(proxy.Close)
	addr, err := proxy.Start()
	if err != nil {
		t.Fatalf("start proxy: %v", err)
	}

	req, _ := http.NewRequest("GET", "http://allowed.example.com/path", nil)
	resp, err := httpProxyRequest(t, addr, req)
	if err != nil {
		t.Fatalf("proxy request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("rebound intranet IP must be denied (403/502), got %d", resp.StatusCode)
	}
}

// TestAllowlistProxyPlainHTTPResolvedAllowed 票 17 / #5：公网解析放行，
// 请求正常转发到上游。
func TestAllowlistProxyPlainHTTPResolvedAllowed(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(upstream.Close)
	u, _ := url.Parse(upstream.URL)
	hostOnly, _, _ := net.SplitHostPort(u.Host)

	origResolve := resolveTCPAddr
	resolveTCPAddr = func(network, addr string) (*net.TCPAddr, error) {
		ip := net.ParseIP(hostOnly)
		if ip == nil {
			ip = net.IPv4(93, 184, 216, 34)
		}
		port, _ := net.LookupPort("tcp", strings.SplitN(addr, ":", 2)[1])
		return &net.TCPAddr{IP: ip, Port: port}, nil
	}
	t.Cleanup(func() { resolveTCPAddr = origResolve })

	proxy := NewAllowlistProxy(NewDomainAllowList("localhost", hostOnly))
	t.Cleanup(proxy.Close)
	addr, err := proxy.Start()
	if err != nil {
		t.Fatalf("start proxy: %v", err)
	}

	req, _ := http.NewRequest("GET", upstream.URL+"/path", nil)
	resp, err := httpProxyRequest(t, addr, req)
	if err != nil {
		t.Fatalf("proxy request: %v", err)
	}
	body := make([]byte, 16)
	n, _ := resp.Body.Read(body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body[:n]) != "ok" {
		t.Fatalf("public resolved IP must be forwarded, got %d %q", resp.StatusCode, string(body[:n]))
	}
}

// TestOpenValidatedCreateEEXISTChain 票 17 / #48：create=true 目标已存在时
// 错误链须可 errors.Is(err, fs.ErrExist)（接口契约 CreateValidatedPolicy）。
// Windows 专用构建约束由文件名 _windows 保证（CREATE_NEW 路径）。
func TestOpenValidatedCreateEEXISTChain(t *testing.T) {
	if os.PathSeparator != '\\' {
		t.Skip("windows path semantics")
	}
	dir := t.TempDir()
	policy := NewFileSystemAllowList(dir)
	target := filepath.Join(dir, "exists.txt")
	if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := policy.OpenValidatedCreate(target, true)
	if err == nil {
		t.Fatal("expected error for existing target")
	}
	if !errors.Is(err, fs.ErrExist) {
		t.Fatalf("error chain must contain fs.ErrExist, got %v", err)
	}
	if !errors.Is(err, ErrPathDenied) {
		t.Fatalf("error chain must contain ErrPathDenied, got %v", err)
	}
}

// TestWithinCaseFolding 票 17 / #50：Windows 下大小写不敏感前缀比对
// （注册 C:\Foo、请求 c:\foo\bar 放行）；非 Windows 恒等行为不变。
func TestWithinCaseFolding(t *testing.T) {
	if os.PathSeparator != '\\' {
		// 非 Windows：大小写敏感，行为不变。
		if within("/data/foo/bar", "/data/FOO") {
			t.Fatal("non-windows must stay case-sensitive")
		}
		return
	}
	if !within(`c:\foo\bar`, `C:\Foo`) {
		t.Fatal("windows prefix match must fold case")
	}
	if !within(`C:\Foo`, `c:\foo`) {
		t.Fatal("windows exact match must fold case")
	}
	if within(`c:\foobar`, `C:\Foo`) {
		t.Fatal("prefix must respect path boundary after folding")
	}
}

// TestValidateCaseInsensitiveAllowlist 票 17 / #50 端到端：注册大写路径、
// 请求小写路径，Validate 放行。
func TestValidateCaseInsensitiveAllowlist(t *testing.T) {
	if os.PathSeparator != '\\' {
		t.Skip("windows semantics")
	}
	dir := t.TempDir()
	policy := NewFileSystemAllowList(strings.ToUpper(dir[:1])+dir[1:])
	if err := policy.Validate(strings.ToLower(dir[:1]) + dir[1:]); err != nil {
		t.Fatalf("case-insensitive allowlist validate failed: %v", err)
	}
}
