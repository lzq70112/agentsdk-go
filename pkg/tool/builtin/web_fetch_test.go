package toolbuiltin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// newFetchTestServer 起一个计数 HTTP 服务，返回固定 HTML；计数用于断言缓存命中。
func newFetchTestServer(t *testing.T, body string, hits *atomic.Int64) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestWebFetchToolNameAndSchema(t *testing.T) {
	impl := NewWebFetchTool()
	if impl.Name() != "webfetch" {
		t.Fatalf("name = %q", impl.Name())
	}
	schema := impl.Schema()
	if schema == nil {
		t.Fatal("schema is nil")
	}
	if got := schema.Properties["url"]; got == nil {
		t.Fatal("missing url property")
	}
	if got := schema.Properties["prompt"]; got == nil {
		t.Fatal("missing prompt property")
	}
}

func TestWebFetchConvertsHTMLAndExtracts(t *testing.T) {
	var hits atomic.Int64
	srv := newFetchTestServer(t, "<html><head><style>.x{color:red}</style></head><body><h1>Release Notes</h1><p>Version 1.2.3 adds caching.</p></body></html>", &hits)
	impl := NewWebFetchTool()

	res, err := impl.Execute(context.Background(), map[string]interface{}{
		"url":    srv.URL,
		"prompt": "summarize the release",
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !res.Success {
		t.Fatalf("not success: %+v", res)
	}
	// 提取的正文应含标题与正文文本，不应残留 style 内容与标签。
	for _, want := range []string{"Release Notes", "Version 1.2.3 adds caching."} {
		if !strings.Contains(res.Output, want) {
			t.Fatalf("output missing %q:\n%s", want, res.Output)
		}
	}
	if strings.Contains(res.Output, "<h1>") || strings.Contains(res.Output, "color:red") {
		t.Fatalf("output contains markup/style:\n%s", res.Output)
	}
}

func TestWebFetchUpgradesHTTPToHTTPS(t *testing.T) {
	if got := upgradeToHTTPS("http://example.com/page"); got != "https://example.com/page" {
		t.Fatalf("upgrade = %q", got)
	}
	if got := upgradeToHTTPS("https://example.com"); got != "https://example.com" {
		t.Fatalf("https untouched = %q", got)
	}
	// loopback 豁免：本地明文服务不升级。
	for _, u := range []string{"http://localhost:8080/x", "http://127.0.0.1:8080/x", "http://[::1]:8080/x"} {
		if got := upgradeToHTTPS(u); got != u {
			t.Fatalf("loopback %s should stay http, got %s", u, got)
		}
	}
}

func TestWebFetchCacheHitsWithinTTL(t *testing.T) {
	var hits atomic.Int64
	srv := newFetchTestServer(t, "<html><body>cached body</body></html>", &hits)
	impl := NewWebFetchTool()
	params := map[string]interface{}{"url": srv.URL, "prompt": "x"}

	if _, err := impl.Execute(context.Background(), params); err != nil {
		t.Fatalf("first call: %v", err)
	}
	if _, err := impl.Execute(context.Background(), params); err != nil {
		t.Fatalf("second call: %v", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("expected 1 upstream hit (cache), got %d", got)
	}
	// 独立实例不共享缓存（实例级缓存，避免测试与运行期串扰）。
	fresh := NewWebFetchTool()
	if _, err := fresh.Execute(context.Background(), params); err != nil {
		t.Fatalf("fresh instance call: %v", err)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("fresh instance should refetch, hits = %d", got)
	}
}

func TestWebFetchCacheTTLExpiry(t *testing.T) {
	var hits atomic.Int64
	srv := newFetchTestServer(t, "<html><body>t</body></html>", &hits)
	impl := NewWebFetchTool()
	params := map[string]interface{}{"url": srv.URL}

	if _, err := impl.Execute(context.Background(), params); err != nil {
		t.Fatalf("first call: %v", err)
	}
	// 把已缓存条目的过期时刻拨到过去，模拟 TTL 流逝。
	impl.cache.mu.Lock()
	key := srv.URL
	e := impl.cache.entries[key]
	e.expiresAt = time.Now().Add(-time.Second)
	impl.cache.entries[key] = e
	impl.cache.mu.Unlock()
	if _, err := impl.Execute(context.Background(), params); err != nil {
		t.Fatalf("second call: %v", err)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("expected refetch after TTL expiry, hits = %d", got)
	}
}

func TestWebFetchBodySizeCap(t *testing.T) {
	var hits atomic.Int64
	big := strings.Repeat("a", int(webFetchMaxBodyBytes)+1024)
	srv := newFetchTestServer(t, big, &hits)
	impl := NewWebFetchTool()

	res, err := impl.Execute(context.Background(), map[string]interface{}{"url": srv.URL})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !res.Success {
		t.Fatalf("oversized body should truncate, got error result: %+v", res)
	}
	if len(res.Output) > webFetchMaxBodyBytes {
		t.Fatalf("output exceeds cap: %d", len(res.Output))
	}
}

func TestWebFetchRejectsNonHTTPScheme(t *testing.T) {
	impl := NewWebFetchTool()
	_, err := impl.Execute(context.Background(), map[string]interface{}{"url": "file:///etc/passwd"})
	if err == nil {
		t.Fatal("file scheme should be rejected")
	}
	_, err = impl.Execute(context.Background(), map[string]interface{}{"url": "ftp://example.com"})
	if err == nil {
		t.Fatal("ftp scheme should be rejected")
	}
}

func TestWebFetchRequiresURL(t *testing.T) {
	impl := NewWebFetchTool()
	if _, err := impl.Execute(context.Background(), map[string]interface{}{}); err == nil {
		t.Fatal("missing url should error")
	}
}

func TestWebFetchHTTPErrorStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "gone", http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	impl := NewWebFetchTool()
	res, err := impl.Execute(context.Background(), map[string]interface{}{"url": srv.URL})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if res.Success {
		t.Fatal("404 should be a failed result")
	}
	if !strings.Contains(res.Output, "404") {
		t.Fatalf("output should carry status, got:\n%s", res.Output)
	}
}
