package tool

import (
	"context"
	"testing"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/mcp"
)

func poolTestTransport(server *stubMCPServer) func(context.Context, string) (mcp.Transport, error) {
	return func(context.Context, string) (mcp.Transport, error) {
		return &stubTransport{server: server}, nil
	}
}

// 池核心语义：同 key 复用同一条会话，引用归零才真正断连，归零后重新
// acquire 建立新连接（宿主 RemoveMCPServer 后手动 AddMCPServer 的路径）。
func TestMCPPoolReusesSessionAndRefcounts(t *testing.T) {
	server := &stubMCPServer{tools: []*mcp.Tool{{Name: "echo", InputSchema: map[string]any{"type": "object"}}}}
	restore := withStubMCPTransport(t, poolTestTransport(server))
	defer restore()

	ctx := context.Background()
	s1, key, err := acquireMCPSession(ctx, "pool-spec-reuse", MCPServerOptions{}, nil)
	if err != nil || s1 == nil {
		t.Fatalf("first acquire: %v", err)
	}
	s2, key2, err := acquireMCPSession(ctx, "pool-spec-reuse", MCPServerOptions{}, nil)
	if err != nil || s2 == nil {
		t.Fatalf("second acquire: %v", err)
	}
	if s1 != s2 || key != key2 {
		t.Fatalf("expected pooled session reuse, got distinct sessions/keys")
	}

	if err := releaseMCPSession(key, s1); err != nil {
		t.Fatalf("first release: %v", err)
	}
	if server.Closed() {
		t.Fatalf("session closed before refcnt reached zero")
	}
	if err := releaseMCPSession(key, s2); err != nil {
		t.Fatalf("second release: %v", err)
	}
	if !server.Closed() {
		t.Fatalf("expected session closed after last release")
	}

	s3, _, err := acquireMCPSession(ctx, "pool-spec-reuse", MCPServerOptions{}, nil)
	if err != nil || s3 == nil {
		t.Fatalf("re-acquire after drain: %v", err)
	}
	if s3 == s1 {
		t.Fatalf("expected fresh session after drain")
	}
	if err := releaseMCPSession(key, s3); err != nil {
		t.Fatalf("final release: %v", err)
	}
}

// 不同 options 必须算出不同池签名：连接参数不同的 server 不能共享会话。
func TestMCPPoolDistinctOptionsDistinctSessions(t *testing.T) {
	server := &stubMCPServer{tools: []*mcp.Tool{{Name: "echo", InputSchema: map[string]any{"type": "object"}}}}
	restore := withStubMCPTransport(t, poolTestTransport(server))
	defer restore()

	ctx := context.Background()
	s1, k1, err := acquireMCPSession(ctx, "pool-spec-opts", MCPServerOptions{}, nil)
	if err != nil {
		t.Fatalf("acquire base: %v", err)
	}
	s2, k2, err := acquireMCPSession(ctx, "pool-spec-opts", MCPServerOptions{Timeout: 5 * time.Second}, nil)
	if err != nil {
		t.Fatalf("acquire with timeout: %v", err)
	}
	if s1 == s2 || k1 == k2 {
		t.Fatalf("expected distinct sessions/keys for distinct options")
	}
	_ = releaseMCPSession(k1, s1)
	_ = releaseMCPSession(k2, s2)
}

// 主/子 Runtime 共享路径：两个 Registry 注册同一 spec 拿到同一条池化会话，
// 先关者只归还引用，最后归还者触发断连。
func TestRegistryCloseReleasesPooledRef(t *testing.T) {
	server := &stubMCPServer{tools: []*mcp.Tool{{Name: "echo", InputSchema: map[string]any{"type": "object"}}}}
	restore := withStubMCPTransport(t, poolTestTransport(server))
	defer restore()

	ctx := context.Background()
	r1, r2 := NewRegistry(), NewRegistry()
	if err := r1.RegisterMCPServer(ctx, "pool-spec-registry", ""); err != nil {
		t.Fatalf("register r1: %v", err)
	}
	if err := r2.RegisterMCPServer(ctx, "pool-spec-registry", ""); err != nil {
		t.Fatalf("register r2: %v", err)
	}

	if r1.mcpSessions[0].session != r2.mcpSessions[0].session {
		t.Fatalf("expected shared pooled session across registries")
	}
	if r1.mcpSessions[0].poolKey == "" || r2.mcpSessions[0].poolKey == "" {
		t.Fatalf("expected pool keys recorded on both registries")
	}

	r1.Close()
	if server.Closed() {
		t.Fatalf("session closed while r2 still holds a reference")
	}
	if _, err := r2.Get("echo"); err != nil {
		t.Fatalf("r2 tool unavailable after r1 close: %v", err)
	}

	r2.Close()
	if !server.Closed() {
		t.Fatalf("expected session closed after last registry released")
	}
}

// 测试注入 stub 的兼容性：替换 newMCPClient 后会话不入池，poolKey 为空串，
// Registry.Close 保持直关语义。
func TestRegistryStubSessionBypassesPool(t *testing.T) {
	server := &stubMCPServer{tools: []*mcp.Tool{{Name: "echo", InputSchema: map[string]any{"type": "object"}}}}
	restore := withStubMCPClient(t, sessionFactory(server))
	defer restore()

	r := NewRegistry()
	if err := r.RegisterMCPServer(context.Background(), "stub-spec", ""); err != nil {
		t.Fatalf("register: %v", err)
	}
	if key := r.mcpSessions[0].poolKey; key != "" {
		t.Fatalf("expected stub session to bypass pool, got key %q", key)
	}
	r.Close()
	if !server.Closed() {
		t.Fatalf("expected stub session closed directly")
	}
}

// release 兜底：key 不在池（或 session 不匹配）时直关，调用方语义不变。
func TestReleaseMCPSessionFallsBackToDirectClose(t *testing.T) {
	server := &stubMCPServer{}
	session, err := server.newSession()
	if err != nil {
		t.Fatalf("new session: %v", err)
	}
	if err := releaseMCPSession("definitely-not-pooled", session); err != nil {
		t.Fatalf("release fallback: %v", err)
	}
	if !server.Closed() {
		t.Fatalf("expected direct close for non-pooled session")
	}
}
