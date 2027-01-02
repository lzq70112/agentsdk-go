package tool

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/mcp"
)

// 票 03 OAuth 第一落点：http/sse server 配置 token（headers）后请求带
// Authorization 头；401 时错误含 server 名透出。

func TestOAuthBearerTokenInjected(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
		// 回一个足够 MCP 客户端完成的 SSE/streamable 响应体不现实；此处只
		// 验证请求头已注入即可（后续解析失败不影响断言）。
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		return http.DefaultTransport.RoundTrip(req)
	})
	client := withInjectedHeaders(&http.Client{Transport: rt}, map[string]string{
		"Authorization": "Bearer secret-token",
	})
	req, _ := http.NewRequest(http.MethodPost, srv.URL, nil)
	if _, err := client.Do(req); err != nil {
		t.Fatalf("request failed: %v", err)
	}
	if got != "Bearer secret-token" {
		t.Fatalf("expected Authorization header injected, got %q", got)
	}
}

func TestOAuth401ErrorNamesServer(t *testing.T) {
	// 票面要求：401 错误含 server 名透出。注册路径会先经 Transport 层握手，
	// 服务端 401 时错误冒泡——此处断言包装函数把 server 名并入。
	err := wrapMCPAuthError("my-server", fmt.Errorf("mcp initialize: 401 Unauthorized"))
	if err == nil {
		t.Fatalf("expected error")
	}
	if !strings.Contains(err.Error(), "my-server") || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected server name and 401 in error, got %q", err.Error())
	}
}

// statusCarrier 是 #39 测试用的结构化状态码错误载体（模拟 SDK *apierror.Error
// 的 StatusCode() 面）。
type statusCarrier struct {
	code int
	msg  string
}

func (e *statusCarrier) Error() string   { return e.msg }
func (e *statusCarrier) StatusCode() int { return e.code }

// TestWrapMCPAuthErrorStructuredStatus 固化 #39：结构化 status 401/403 → 包装
// 为认证错误；普通错误（含 "14013" 数字）不误标。
func TestWrapMCPAuthErrorStructuredStatus(t *testing.T) {
	t.Parallel()
	if err := wrapMCPAuthError("srv", &statusCarrier{code: 401, msg: "post failed"}); err == nil || !strings.Contains(err.Error(), "srv") {
		t.Fatalf("structured 401 must be wrapped as auth error, got %v", err)
	}
	if err := wrapMCPAuthError("srv", &statusCarrier{code: 403, msg: "post failed"}); err == nil || !strings.Contains(err.Error(), "authentication failed") {
		t.Fatalf("structured 403 must be wrapped as auth error, got %v", err)
	}
	plain := fmt.Errorf("mcp call failed: error 14013: quota exceeded")
	if err := wrapMCPAuthError("srv", plain); err != plain {
		t.Fatalf("non-auth error with numeric 401/403 substring must pass through, got %v", err)
	}
	if err := wrapMCPAuthError("srv", &statusCarrier{code: 500, msg: "boom"}); err == nil || strings.Contains(err.Error(), "authentication failed") {
		t.Fatalf("structured non-401/403 must not be mislabeled, got %v", err)
	}
}

func TestMCPServerOptionsTokenConfig(t *testing.T) {
	// settings 侧 per-server headers/token 已由 MCPServerConfig.Headers 承载；
	// 此处验证 options 克隆保留 token（会话池签名一致性——token 变化必须换连接）。
	src := MCPServerOptions{Headers: map[string]string{"Authorization": "Bearer t1"}}
	clone := cloneMCPServerOptions(src)
	clone.Headers["Authorization"] = "Bearer t2"
	if src.Headers["Authorization"] != "Bearer t1" {
		t.Fatalf("clone must not mutate source headers")
	}
	k1 := mcpPoolKey("http://x", MCPServerOptions{Headers: map[string]string{"Authorization": "Bearer t1"}})
	k2 := mcpPoolKey("http://x", MCPServerOptions{Headers: map[string]string{"Authorization": "Bearer t2"}})
	if k1 == k2 {
		t.Fatalf("different tokens must produce different pool keys")
	}
	_ = context.Background()
	_ = mcp.NewClient
	_ = atomic.Int64{}
}

// 集成：http server 返回 401 时 RegisterMCPServerWithOptions 的错误透出
// server 名（票面验收：401 错误含 server 名）。stub 模拟 401（真实 SSE 端点
// 401 的响应体形态依赖 go-sdk 版本，stub 保持断言聚焦在错误包装层）。
func TestOAuth401RegisterErrorNamesServer(t *testing.T) {
	restore := withStubMCPClientWithOptions(t, func(_ context.Context, _ string, _ MCPServerOptions, _ mcpListChangedHandler) (*mcp.ClientSession, error) {
		return nil, fmt.Errorf("mcp initialize: unexpected status 401 Unauthorized")
	})
	defer restore()

	err := NewRegistry().RegisterMCPServerWithOptions(context.Background(), "http://auth.example/sse", "auth-server", MCPServerOptions{
		Headers: map[string]string{"Authorization": "Bearer bad"},
	})
	if err == nil {
		t.Fatalf("expected error")
	}
	if !strings.Contains(err.Error(), "auth-server") {
		t.Fatalf("expected server name in error, got %q", err.Error())
	}
	if !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected 401 in error, got %q", err.Error())
	}
}

func withStubMCPClientWithOptions(t *testing.T, fn func(context.Context, string, MCPServerOptions, mcpListChangedHandler) (*mcp.ClientSession, error)) func() {
	t.Helper()
	original := newMCPClientWithOptions
	newMCPClientWithOptions = fn
	return func() {
		newMCPClientWithOptions = original
	}
}
