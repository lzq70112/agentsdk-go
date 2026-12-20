package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/mcp"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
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

// killableTransport 在 stub 基础上记录底层连接引用，可模拟「外部杀死 stdio
// 子进程」——直接断开底层连接（等价管道 EOF），不经 ClientSession.Close。
type killableTransport struct {
	server *stubMCPServer
	mu     sync.Mutex
	conns  []*stubConnection
}

func (t *killableTransport) Connect(context.Context) (mcp.Connection, error) {
	conn := newStubConnection(t.server)
	t.mu.Lock()
	t.conns = append(t.conns, conn)
	t.mu.Unlock()
	return conn, nil
}

func (t *killableTransport) killAll() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, c := range t.conns {
		_ = c.Close()
	}
}

// waitForPoolEviction 轮询等待死会话被驱逐出池（驱逐由 watcher 异步执行）。
func waitForPoolEviction(t *testing.T, key string, dead *mcp.ClientSession) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		globalMCPSessionPool.mu.Lock()
		e, ok := globalMCPSessionPool.entries[key]
		evicted := !ok || e.session != dead
		globalMCPSessionPool.mu.Unlock()
		if evicted {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("pooled dead session not evicted within 2s")
}

// 池命中路径零 connect：两个 Registry 注册同一 spec，transport 只建立一次，
// spawn 成本 ≈ 0（验收「单次 spawn 耗时下降」的离线锚）。
func TestRegistryRegisterSameSpecConnectsOnce(t *testing.T) {
	server := &stubMCPServer{tools: []*mcp.Tool{{Name: "echo", InputSchema: map[string]any{"type": "object"}}}}
	var connects atomic.Int32
	restore := withStubMCPTransport(t, func(context.Context, string) (mcp.Transport, error) {
		connects.Add(1)
		return &stubTransport{server: server}, nil
	})
	defer restore()

	ctx := context.Background()
	r1, r2 := NewRegistry(), NewRegistry()
	if err := r1.RegisterMCPServer(ctx, "pool-spec-connect-once", ""); err != nil {
		t.Fatalf("register r1: %v", err)
	}
	if err := r2.RegisterMCPServer(ctx, "pool-spec-connect-once", ""); err != nil {
		t.Fatalf("register r2: %v", err)
	}
	if got := connects.Load(); got != 1 {
		t.Fatalf("expected 1 transport connect for 2 registrations, got %d", got)
	}
	r1.Close()
	r2.Close()
}

// 池共享会话的并发安全：多 goroutine 经同一条会话并发 CallTool，响应可乱序
// （官方 server 端每请求一 goroutine），JSON-RPC 按 request id 配对必须互不
// 串线（-race 下验证）。
func TestMCPPoolConcurrentCallToolNoCrossTalk(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	srv := mcp.NewServer(&mcp.Implementation{Name: "stub-srv", Version: "test"}, nil)
	srv.AddTool(&mcp.Tool{Name: "echo", InputSchema: map[string]any{"type": "object"}},
		func(_ context.Context, req *mcpsdk.CallToolRequest) (*mcp.CallToolResult, error) {
			time.Sleep(time.Duration(rand.IntN(8)) * time.Millisecond) // 制造响应乱序
			var args struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(req.Params.Arguments, &args); err != nil {
				return nil, err
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: args.ID}}}, nil
		})
	go func() { _ = srv.Run(ctx, serverTransport) }()

	client := mcp.NewClient(&mcp.Implementation{Name: "stub-cli", Version: "test"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = session.Close() }()

	const workers = 32
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("worker-%d", i)
			res, err := session.CallTool(ctx, &mcp.CallToolParams{
				Name:      "echo",
				Arguments: map[string]any{"id": id},
			})
			if err != nil {
				errs <- fmt.Errorf("call %s: %w", id, err)
				return
			}
			if res == nil || len(res.Content) == 0 {
				errs <- fmt.Errorf("call %s: empty result", id)
				return
			}
			txt, ok := res.Content[0].(*mcp.TextContent)
			if !ok || txt.Text != id {
				errs <- fmt.Errorf("cross-talk: %s got %#v", id, res.Content)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// 外部杀死恢复：池内会话（refcnt>0，主 Runtime 锚定）的底层进程被外部杀死后，
// 死会话必须被驱逐出池，下次 acquire 重建新连接——否则后续 spawn 永远命中
// 死会话，无限重试、永不重连。
func TestMCPPoolEvictsDeadSessionAndReconnects(t *testing.T) {
	server := &stubMCPServer{tools: []*mcp.Tool{{Name: "echo", InputSchema: map[string]any{"type": "object"}}}}
	tr := &killableTransport{server: server}
	restore := withStubMCPTransport(t, func(context.Context, string) (mcp.Transport, error) {
		return tr, nil
	})
	defer restore()

	ctx := context.Background()
	s1, key, err := acquireMCPSession(ctx, "pool-spec-kill", MCPServerOptions{}, nil)
	if err != nil || s1 == nil {
		t.Fatalf("first acquire: %v", err)
	}
	if _, _, err := acquireMCPSession(ctx, "pool-spec-kill", MCPServerOptions{}, nil); err != nil {
		t.Fatalf("second acquire: %v", err)
	}

	// 模拟外部杀死：底层连接断裂（stdio 进程死亡 → 管道 EOF），不经 Close。
	tr.killAll()
	waitForPoolEviction(t, key, s1)

	s3, _, err := acquireMCPSession(ctx, "pool-spec-kill", MCPServerOptions{}, nil)
	if err != nil || s3 == nil {
		t.Fatalf("acquire after external kill: %v", err)
	}
	if s3 == s1 {
		t.Fatalf("expected fresh session after external kill, got the dead one")
	}
	_ = releaseMCPSession(key, s3)
}
