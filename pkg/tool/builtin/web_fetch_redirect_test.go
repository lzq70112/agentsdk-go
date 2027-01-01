package toolbuiltin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
)

// TestWebFetchRedirectToDeniedHostBlocked：入口 URL 在 allowlist（127.0.0.1），
// 302 跳到 [::1]（同 loopback 但 host 不同、不在 allowlist）——redirect 落地
// host 必须重跑域名校验，被拒且错误含最终 host。
func TestWebFetchRedirectToDeniedHostBlocked(t *testing.T) {
	dst := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("denied redirect target must not be contacted")
		_, _ = w.Write([]byte("secret"))
	}))
	t.Cleanup(dst.Close)
	// 把 [::1]:port 形式规范成 http://[::1]:port
	dstHost := strings.Replace(dst.URL, "127.0.0.1", "[::1]", 1)

	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, dstHost, http.StatusFound)
	}))
	t.Cleanup(src.Close)

	policy := sandbox.NewDomainAllowList("127.0.0.1")
	impl := NewWebFetchToolWithPolicy(policy)
	res, err := impl.Execute(context.Background(), map[string]interface{}{"url": src.URL})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if res.Success {
		t.Fatalf("redirect into denied host must fail: %+v", res)
	}
	if !strings.Contains(res.Output, "::1") {
		t.Fatalf("error must carry final host, got:\n%s", res.Output)
	}
}

// TestWebFetchRedirectFollowsAllowedHost：redirect 落地 host 在 allowlist 内时
// 正常跟随，不误伤。
func TestWebFetchRedirectFollowsAllowedHost(t *testing.T) {
	dst := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<html><body>final page</body></html>"))
	}))
	t.Cleanup(dst.Close)
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, dst.URL, http.StatusFound)
	}))
	t.Cleanup(src.Close)

	policy := sandbox.NewDomainAllowList("127.0.0.1")
	impl := NewWebFetchToolWithPolicy(policy)
	res, err := impl.Execute(context.Background(), map[string]interface{}{"url": src.URL})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !res.Success || !strings.Contains(res.Output, "final page") {
		t.Fatalf("allowed redirect should follow: %+v", res)
	}
}

// TestWebFetchRedirectPublicToIntranetBlocked：公网入口 URL 302 进内网
// （loopback/私网 IP 字面量）必须被阻断——票面口径 a 的安全主体。
func TestWebFetchRedirectPublicToIntranetBlocked(t *testing.T) {
	public, _ := url.Parse("https://example.com/")
	for _, target := range []string{
		"http://127.0.0.1:8080/x",
		"http://localhost:8080/x",
		"http://10.0.0.5/x",
		"http://192.168.1.10/x",
		"http://172.16.0.1/x",
		"http://[::1]:8080/x",
	} {
		tu, err := url.Parse(target)
		if err != nil {
			t.Fatalf("parse %s: %v", target, err)
		}
		err = checkWebFetchRedirectTarget(public, tu)
		if err == nil {
			t.Fatalf("public -> %s must be blocked", target)
		}
		if !strings.Contains(err.Error(), "intranet") {
			t.Fatalf("error should mention intranet, got: %v", err)
		}
	}
}

// TestWebFetchRedirectLoopbackToLoopbackAllowed：本地服务间互跳（自托管
// 场景）不阻断——loopback 直抓豁免是既有有意设计。
func TestWebFetchRedirectLoopbackToLoopbackAllowed(t *testing.T) {
	loop, _ := url.Parse("http://127.0.0.1:9000/a")
	dst, _ := url.Parse("http://localhost:9001/b")
	if err := checkWebFetchRedirectTarget(loop, dst); err != nil {
		t.Fatalf("loopback -> loopback should pass: %v", err)
	}
}

// TestWebFetchMaxRedirectsConfigurable：MaxRedirects=2 时第 3 跳报错。
func TestWebFetchMaxRedirectsConfigurable(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/next", http.StatusFound)
	}))
	t.Cleanup(srv.Close)

	impl := NewWebFetchToolWithOptions(WebFetchOptions{MaxRedirects: 2})
	res, err := impl.Execute(context.Background(), map[string]interface{}{"url": srv.URL})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if res.Success {
		t.Fatal("should exceed max redirects")
	}
	if !strings.Contains(res.Output, "max 2") {
		t.Fatalf("error should mention configured max, got:\n%s", res.Output)
	}
}

// TestWebFetchMaxRedirectsDefaultFollowsFour：不配置时默认 5，4 跳链应成功
// （零回归）。
func TestWebFetchMaxRedirectsDefaultFollowsFour(t *testing.T) {
	var hops int
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hops++
		if hops <= 4 {
			http.Redirect(w, r, srv.URL+"/hop", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte("landed"))
	}))
	t.Cleanup(srv.Close)

	impl := NewWebFetchTool()
	res, err := impl.Execute(context.Background(), map[string]interface{}{"url": srv.URL})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !res.Success || !strings.Contains(res.Output, "landed") {
		t.Fatalf("default 5 redirects should follow a 4-hop chain: %+v", res)
	}
}

// TestWebFetchRedirectChainIntranetViaPublicBlocked：审查修复回归——
// guard 按上一跳判定：公网中转 → 内网（云元数据）被拦；内网上一跳互跳放行。
func TestWebFetchRedirectChainIntranetViaPublicBlocked(t *testing.T) {
	meta, _ := url.Parse("http://169.254.169.254/latest/meta-data")
	public, _ := url.Parse("https://attacker.example/relay")
	if err := checkWebFetchRedirectTarget(public, meta); err == nil {
		t.Fatal("public relay -> intranet metadata must be blocked")
	}
	loop, _ := url.Parse("http://127.0.0.1:9000/a")
	if err := checkWebFetchRedirectTarget(loop, public); err != nil {
		t.Fatalf("intranet -> public hop must stay allowed: %v", err)
	}
	if err := checkWebFetchRedirectTarget(loop, meta); err != nil {
		t.Fatalf("intranet -> intranet hop must stay allowed: %v", err)
	}
}

// TestWebFetchMaxBodyBytesConfigurable：正文上限可配。
func TestWebFetchMaxBodyBytesConfigurable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("a", 200)))
	}))
	t.Cleanup(srv.Close)

	impl := NewWebFetchToolWithOptions(WebFetchOptions{MaxBodyBytes: 100})
	res, err := impl.Execute(context.Background(), map[string]interface{}{"url": srv.URL})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if len(res.Output) > 100 {
		t.Fatalf("output exceeds configured cap: %d", len(res.Output))
	}
}
