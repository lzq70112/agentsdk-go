package sandbox

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func startTestUpstream(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestAllowlistProxyPlainHTTPDenied 票 07 验收①核心语义：白名单外域名的
// HTTP 请求被代理拒绝（403），请求不落到上游。
func TestAllowlistProxyPlainHTTPDenied(t *testing.T) {
	policy := NewDomainAllowList("allowed.example.com")
	proxy := NewAllowlistProxy(policy)
	t.Cleanup(proxy.Close)
	addr, err := proxy.Start()
	if err != nil {
		t.Fatalf("start proxy: %v", err)
	}

	upstream := startTestUpstream(t, "secret")
	u, _ := url.Parse(upstream.URL)
	req, _ := http.NewRequest("GET", "http://"+u.Host+"/path", nil)
	resp, err := httpProxyRequest(t, addr, req)
	if err != nil {
		t.Fatalf("proxy request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-allowlisted host must be denied 403, got %d", resp.StatusCode)
	}
}

// TestAllowlistProxyPlainHTTPAllowed 隔离面：白名单内域名经代理正常转发。
func TestAllowlistProxyPlainHTTPAllowed(t *testing.T) {
	upstream := startTestUpstream(t, "ok")
	u, _ := url.Parse(upstream.URL)
	hostOnly, _, _ := net.SplitHostPort(u.Host)
	policy := NewDomainAllowList("localhost", hostOnly) // upstream host 是 127.0.0.1
	proxy := NewAllowlistProxy(policy)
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
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "ok" {
		t.Fatalf("allowlisted host must be forwarded, got %d %q", resp.StatusCode, string(body))
	}
}

// TestAllowlistProxyWildcardAndSubdomain 票 07 验收②：*. 通配与隐式子域
// 规则经代理路由层生效。
func TestAllowlistProxyWildcardAndSubdomain(t *testing.T) {
	cases := []struct {
		allow  string
		host   string
		expect bool
	}{
		{"*.example.com", "api.example.com", true},
		{"*.example.com", "a.b.example.com", true},
		{"example.com", "api.example.com", true}, // 隐式子域
		{"example.com", "notexample.com", false}, // 后缀陷阱不误放
		{"example.com", "example.org", false},
	}
	policy := NewDomainAllowList()
	proxy := NewAllowlistProxy(policy)
	t.Cleanup(proxy.Close)
	addr, err := proxy.Start()
	if err != nil {
		t.Fatalf("start proxy: %v", err)
	}
	for _, tc := range cases {
		policy.Allow(tc.allow)
		err := proxy.checkHost(tc.host)
		if tc.expect && err != nil {
			t.Fatalf("host %q with allow %q must pass, got %v", tc.host, tc.allow, err)
		}
		if !tc.expect && !errors.Is(err, ErrDomainDenied) {
			t.Fatalf("host %q with allow %q must be denied, got %v", tc.host, tc.allow, err)
		}
	}
	_ = addr
}

// TestAllowlistProxyConnectTunnelDenied CONNECT 隧道（HTTPS）同样按白名单
// 判定，白名单外直接断开且不建立到上游的连接。
func TestAllowlistProxyConnectTunnelDenied(t *testing.T) {
	policy := NewDomainAllowList("allowed.example.com")
	proxy := NewAllowlistProxy(policy)
	t.Cleanup(proxy.Close)
	addr, err := proxy.Start()
	if err != nil {
		t.Fatalf("start proxy: %v", err)
	}

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("CONNECT evil.example.com:443 HTTP/1.1\r\nHost: evil.example.com:443\r\n\r\n")); err != nil {
		t.Fatalf("write connect: %v", err)
	}
	buf := make([]byte, 512)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("read connect response: %v", err)
	}
	if !strings.Contains(string(buf[:n]), "403") {
		t.Fatalf("CONNECT to non-allowlisted host must get 403, got: %q", string(buf[:n]))
	}
}

// TestAllowlistProxyConnectTunnelAllowed 隔离面：白名单 host 的 CONNECT 建
// 立到目标的隧道（200）。
func TestAllowlistProxyConnectTunnelAllowed(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer upstream.Close()
	u, _ := url.Parse(upstream.URL)
	host := u.Host

	policy := NewDomainAllowList(host)
	proxy := NewAllowlistProxy(policy)
	t.Cleanup(proxy.Close)
	addr, err := proxy.Start()
	if err != nil {
		t.Fatalf("start proxy: %v", err)
	}

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("CONNECT " + host + " HTTP/1.1\r\nHost: " + host + "\r\n\r\n")); err != nil {
		t.Fatalf("write connect: %v", err)
	}
	buf := make([]byte, 512)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("read connect response: %v", err)
	}
	if !strings.Contains(string(buf[:n]), "200") {
		t.Fatalf("CONNECT to allowlisted host must get 200, got: %q", string(buf[:n]))
	}
}

// TestAllowlistProxyFailClosed 票 07 验收④：策略校验组件不可用/未初始化时
// fail-closed（拒绝放行），不允许白名单校验失效退化成全放行。
func TestAllowlistProxyFailClosed(t *testing.T) {
	// nil 策略 = 校验器不可用 → 必须拒绝（fail-closed），不是全放行。
	proxy := NewAllowlistProxy(nil)
	t.Cleanup(proxy.Close)
	addr, err := proxy.Start()
	if err != nil {
		t.Fatalf("start proxy: %v", err)
	}

	req, _ := http.NewRequest("GET", "http://anywhere.example.com/x", nil)
	resp, err := httpProxyRequest(t, addr, req)
	if err != nil {
		t.Fatalf("proxy request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("nil policy must fail closed (403), got %d", resp.StatusCode)
	}
}

// httpProxyRequest 经代理发一个绝对 URI 的 plain HTTP 请求。
func httpProxyRequest(t *testing.T, proxyAddr string, req *http.Request) (*http.Response, error) {
	t.Helper()
	conn, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	path := req.URL.RequestURI()
	target := req.URL.Scheme + "://" + req.Host + path
	rewritten, _ := http.NewRequest(req.Method, target, nil)
	if err := rewritten.Write(conn); err != nil {
		return nil, err
	}
	return http.ReadResponse(bufio.NewReader(conn), rewritten)
}

// TestAllowlistProxyExplicitExceptionEntries 验证白名单显式例外条目（票 07
// 决策「白名单支持显式例外条目」，full-parity TC-0705）：通配条目拒绝后的
// 域，只要有一条显式例外条目点名，就必须放行。例外条目是精细放行的唯一
// 手段——若显式点名不生效，运维只能放大通配面，白名单就失去最小授权意义。
// 断言三条语义：显式条目自身生效、其隐式子域随行、未点名的邻居域仍被拒。
func TestAllowlistProxyExplicitExceptionEntries(t *testing.T) {
	policy := NewDomainAllowList()
	proxy := NewAllowlistProxy(policy)
	t.Cleanup(proxy.Close)
	if _, err := proxy.Start(); err != nil {
		t.Fatalf("start proxy: %v", err)
	}

	policy.Allow("internal.example.com")
	cases := []struct {
		host   string
		expect bool
	}{
		{"internal.example.com", true},     // 例外条目显式点名
		{"api.internal.example.com", true}, // 例外条目的隐式子域
		{"example.com", false},             // 未点名的父域不随行
		{"external.example.com", false},    // 未点名的邻居域仍被拒
		{"notinternal.example.com", false}, // 后缀陷阱不误放（notexample bug 回归同型）
	}
	for _, tc := range cases {
		err := proxy.checkHost(tc.host)
		if tc.expect && err != nil {
			t.Fatalf("exception host %q must be allowed, got %v", tc.host, err)
		}
		if !tc.expect && !errors.Is(err, ErrDomainDenied) {
			t.Fatalf("non-exception host %q must be denied, got %v", tc.host, err)
		}
	}

	// 例外条目生效于真实转发路径：例外域经代理到达上游并返回 200。
	upstream := startTestUpstream(t, "ok")
	u, _ := url.Parse(upstream.URL)
	hostOnly, _, _ := net.SplitHostPort(u.Host)
	policy.Allow(hostOnly)
	req, _ := http.NewRequest("GET", upstream.URL+"/path", nil)
	resp, err := httpProxyRequest(t, proxy.Addr(), req)
	if err != nil {
		t.Fatalf("proxy request: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "ok" {
		t.Fatalf("exception host must reach upstream, got %d %q", resp.StatusCode, string(body))
	}
}
