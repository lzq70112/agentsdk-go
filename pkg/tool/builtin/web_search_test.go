package toolbuiltin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// newStubBraveServer 起一个模拟 Brave Search API 的测试服务器，返回
// 工具应指向的 base URL。响应体用真实 Brave 响应的 web.results 结构。
func newStubBraveServer(t *testing.T, results []map[string]string, seen *[]string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if seen != nil {
			*seen = append(*seen, r.URL.String())
		}
		if r.Header.Get("X-Subscription-Token") == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		type braveWeb struct {
			Results []map[string]string `json:"results"`
		}
		resp := map[string]any{"web": braveWeb{Results: results}}
		_ = json.NewEncoder(w).Encode(resp)
	}))
}

func TestWebSearchSchemaSupportsDomainFilters(t *testing.T) {
	ws := NewWebSearchTool()
	if ws.Name() != "websearch" {
		t.Fatalf("tool name = %q, want websearch", ws.Name())
	}
	schema := ws.Schema()
	if schema == nil {
		t.Fatal("schema is nil")
	}
	for _, prop := range []string{"query", "allowed_domains", "blocked_domains"} {
		if _, ok := schema.Properties[prop]; !ok {
			t.Errorf("schema missing property %q", prop)
		}
	}
	found := false
	for _, req := range schema.Required {
		if req == "query" {
			found = true
		}
	}
	if !found {
		t.Error("schema must require query")
	}
	md := ws.Metadata()
	if !md.IsReadOnly || !md.IsConcurrencySafe {
		t.Errorf("WebSearch should be read-only and concurrency-safe, got %+v", md)
	}
}

func TestWebSearchMissingAPIKeyReturnsDiagnosableError(t *testing.T) {
	// 票04：无 key 时返回明确可诊断错误，不静默空结果。
	ws := NewWebSearchTool()
	ws.SetAPIKey("") // 显式清空，压过环境变量
	// 关闭环境变量回退，避免宿主恰好设了 BRAVE_API_KEY 干扰断言。
	ws.SetAllowEnvKey(false)
	res, err := ws.Execute(context.Background(), map[string]any{"query": "go test"})
	if err != nil {
		t.Fatalf("missing key must be a tool result error, not exec error: %v", err)
	}
	if res == nil || res.Success {
		t.Fatalf("expected failing result, got %+v", res)
	}
	if !strings.Contains(res.Output, "BRAVE_API_KEY") {
		t.Errorf("error must name BRAVE_API_KEY for diagnosability, got: %s", res.Output)
	}
}

func TestWebSearchCallsBraveAndFiltersDomains(t *testing.T) {
	var seen []string
	srv := newStubBraveServer(t, []map[string]string{
		{"title": "Go Home", "url": "https://go.dev/doc/", "description": "official docs"},
		{"title": "Spam", "url": "https://spam.example.com/x", "description": "blocked"},
	}, &seen)
	defer srv.Close()

	ws := NewWebSearchTool()
	ws.SetAPIKey("test-key")
	ws.SetBaseURL(srv.URL)

	res, err := ws.Execute(context.Background(), map[string]any{
		"query":          "golang testing",
		"allowed_domains": []string{"go.dev"},
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !res.Success {
		t.Fatalf("expected success, got: %s", res.Output)
	}
	out := res.Output
	if !strings.Contains(out, "Go Home") || !strings.Contains(out, "https://go.dev/doc/") {
		t.Errorf("output should contain allowed result, got: %s", out)
	}
	if strings.Contains(out, "Spam") {
		t.Error("output must not contain result from domain outside allowed_domains")
	}
	if len(seen) != 1 || !strings.Contains(seen[0], "q=golang+testing") {
		t.Errorf("unexpected request: %v", seen)
	}
}

func TestWebSearchBlockedDomainsFiltered(t *testing.T) {
	srv := newStubBraveServer(t, []map[string]string{
		{"title": "Good", "url": "https://good.com/a", "description": "ok"},
		{"title": "Bad", "url": "https://bad.com/b", "description": "no"},
		{"title": "BadSub", "url": "https://cdn.bad.com/c", "description": "no"},
	}, nil)
	defer srv.Close()

	ws := NewWebSearchTool()
	ws.SetAPIKey("test-key")
	ws.SetBaseURL(srv.URL)

	res, err := ws.Execute(context.Background(), map[string]any{
		"query":          "mixed",
		"blocked_domains": []string{"bad.com"},
	})
	if err != nil || !res.Success {
		t.Fatalf("execute failed: %v / %s", err, resOutput(res))
	}
	if strings.Contains(res.Output, "Bad") || strings.Contains(res.Output, "bad.com") {
		t.Errorf("blocked domains (incl. subdomain) must be filtered, got: %s", res.Output)
	}
	if !strings.Contains(res.Output, "Good") {
		t.Errorf("unblocked result should remain, got: %s", res.Output)
	}
}

func resOutput(r *tool.ToolResult) string {
	if r == nil {
		return "<nil>"
	}
	return r.Output
}

func srvHost(s *httptest.Server) string {
	// httptest 的 127.0.0.1:<port> host 需按原样放行（DomainAllowList 精确匹配）。
	if u, err := url.Parse(s.URL); err == nil {
		return u.Host
	}
	return s.URL
}

func TestWebSearchDeniedHostNotRequested(t *testing.T) {
	// 票04：依赖 03 的域名权限接缝——被 deny 的 host 不发起请求。
	requested := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested = true
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"web":{"results":[]}}`))
	}))
	defer srv.Close()

	denied := sandbox.NewDomainAllowList("localhost")
	ws := NewWebSearchTool()
	ws.SetAPIKey("test-key")
	ws.SetBaseURL(srv.URL)
	ws.SetNetworkPolicy(denied)

	res, err := ws.Execute(context.Background(), map[string]any{"query": "q"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if requested {
		t.Fatal("request must not be sent when target host is denied by network policy")
	}
	if res.Success {
		t.Error("expected failing tool result with diagnosable reason")
	}
	if !strings.Contains(res.Output, "denied") && !strings.Contains(res.Output, "network") {
		t.Errorf("error should explain network denial, got: %s", res.Output)
	}
}

func TestWebSearchAllowedByPolicyWhenUnrestricted(t *testing.T) {
	var seen []string
	srv := newStubBraveServer(t, []map[string]string{
		{"title": "T", "url": "https://x.dev/", "description": "d"},
	}, &seen)
	defer srv.Close()

	// DomainAllowList 无「全放行」通配（"*" 也命中不了任何 host），放行面用
	// 显式 Allow 模拟宿主配置的默认本地白名单。
	allow := sandbox.NewDomainAllowList()
	allow.Allow(srvHost(srv))
	ws := NewWebSearchTool()
	ws.SetAPIKey("test-key")
	ws.SetBaseURL(srv.URL)
	ws.SetNetworkPolicy(allow)

	res, err := ws.Execute(context.Background(), map[string]any{"query": "q"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if len(seen) != 1 {
		t.Fatalf("expected exactly one upstream request, got %d", len(seen))
	}
	if !res.Success || !strings.Contains(res.Output, "T") {
		t.Errorf("unexpected result: %s", resOutput(res))
	}
}

func TestWebSearchAPIErrorSurfaces(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte("rate limited"))
	}))
	defer srv.Close()

	ws := NewWebSearchTool()
	ws.SetAPIKey("test-key")
	ws.SetBaseURL(srv.URL)

	res, err := ws.Execute(context.Background(), map[string]any{"query": "q"})
	if err != nil {
		t.Fatalf("API failure must be a tool result error, not exec error: %v", err)
	}
	if res.Success || !strings.Contains(res.Output, "429") {
		t.Errorf("expected failing result mentioning HTTP status, got: %s", resOutput(res))
	}
}

func TestWebSearchInvalidParams(t *testing.T) {
	// 空 query 等入参校验失败与其他失败路径契约一致：返回 Success:false 的
	// ToolResult，不返回裸 error——直接调用方不判 err 时不会拿到 nil panic。
	ws := NewWebSearchTool()
	ws.SetAPIKey("test-key")
	for _, params := range []map[string]any{
		{"query": "   "},
		{},
	} {
		res, err := ws.Execute(context.Background(), params)
		if err != nil {
			t.Errorf("params %v: empty query must fail as tool result, not exec error: %v", params, err)
			continue
		}
		if res == nil || res.Success {
			t.Errorf("params %v: expected failing result, got %+v", params, res)
		}
		if res != nil && !strings.Contains(res.Output, "query") {
			t.Errorf("params %v: error should mention query, got: %s", params, res.Output)
		}
	}
}

func TestWebSearchPolicyValidationErrorWrapped(t *testing.T) {
	// 网络策略校验错误必须作为可诊断失败落成 tool result，而非裸 error 中断回合。
	ws := NewWebSearchTool()
	ws.SetAPIKey("test-key")
	ws.SetBaseURL("http://127.0.0.1:1") // 不可达，配合放行策略走到请求阶段
	ws.SetNetworkPolicy(errPolicy{})
	res, err := ws.Execute(context.Background(), map[string]any{"query": "q"})
	if err != nil {
		t.Fatalf("policy failure must be tool result error: %v", err)
	}
	if res.Success || !strings.Contains(res.Output, errTestPolicy.Error()) {
		t.Errorf("policy error should surface in output, got: %s", resOutput(res))
	}
}

var errTestPolicy = errors.New("policy unreachable")

type errPolicy struct{}

func (errPolicy) Validate(string) error { return errTestPolicy }
func (errPolicy) Allow(string)          {}
func (errPolicy) Allowed() []string     { return nil }

func TestWebSearchNoSilentEmptyOnKeyMissing(t *testing.T) {
	// 组合场景：key 缺失 + 域过滤参数齐全，仍必须是明确错误而非空结果列表。
	ws := NewWebSearchTool()
	ws.SetAPIKey("")
	ws.SetAllowEnvKey(false)
	res, err := ws.Execute(context.Background(), map[string]any{
		"query":           "x",
		"allowed_domains": []string{"a.com"},
		"blocked_domains": []string{"b.com"},
	})
	if err != nil {
		t.Fatalf("unexpected exec error: %v", err)
	}
	if res == nil || res.Success || !strings.Contains(res.Output, "BRAVE_API_KEY") {
		t.Fatalf("missing key must produce diagnosable error, got %+v", res)
	}
	_ = fmt.Sprint() // keep fmt import if assertions change
}
