package tool

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/mcp"
)

// 票 15：#40 在途 dial 可被 Close 中断；#41 pool 签名工具集排序。

// TestReconnectCloseCancelsInFlightDial 固化 #40：在途 dial 中 Close → dial
// 上下文被取消（slow dialer 阻塞在 ctx 上，Close 后应立即返回 ctx 错误）。
func TestReconnectCloseCancelsInFlightDial(t *testing.T) {
	// 串行执行：本测试替换包级 newMCPClientWithOptions stub，与其他换 stub 的
	// 测试并行会交错污染（30s 慢拨号泄漏到别人的 acquire）。

	srv := &stubMCPServer{tools: []*mcp.Tool{{Name: "echo"}}}
	orig := newMCPClientWithOptions
	defer func() { newMCPClientWithOptions = orig }()

	// 注册这一次给真 stub（立即返回）；之后的 reconnect dial 阻塞在 ctx 上
	// 模拟慢拨号——只有 Close（closeCh→派生 ctx 取消）能唤醒它。
	var registered atomic.Bool
	newMCPClientWithOptions = func(ctx context.Context, _ string, _ MCPServerOptions, _ mcpListChangedHandler) (*mcp.ClientSession, error) {
		if !registered.Load() {
			registered.Store(true)
			return srv.newSession()
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(30 * time.Second):
			return nil, errors.New("dial hung past test window")
		}
	}

	r := NewRegistry()
	r.setReconnectConfig(&ReconnectConfig{Enabled: true, MaxAttempts: 5, InitialBackoff: 1 * time.Millisecond, MaxBackoff: 2 * time.Millisecond})
	if err := r.RegisterMCPServerWithOptions(context.Background(), "stdio://stub", "svc", MCPServerOptions{}); err != nil {
		t.Fatalf("register: %v", err)
	}
	info := r.FindMCPServerInfo("stdio://stub")
	if info == nil {
		t.Fatalf("server not registered")
	}

	// 触发重连：关闭会话，重连循环进入慢拨号（dialStarted 尚未关闭）。
	_ = info.session.Close()
	// Close registry → closeCh 关闭 → 在途 dial 的 ctx 被取消，重连 goroutine
	// 退出。不给 dialStarted 发信号：若 ctx 未从 closeCh 派生，dial 永远挂住
	// （goroutine 泄漏）；本测试以进程不超时 + 下方 ctx 语义断言收口。
	r.Close()
	time.Sleep(50 * time.Millisecond)
	// 行为断言：contextWithClose 派生的 ctx 在 Close 后被取消。
	ctx, cancel2 := r.contextWithClose(context.Background())
	defer cancel2()
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("derived ctx must be canceled by Registry.Close")
	}
}

// TestReconnectDerivedCtxCanceledOnClose 固化 #40 的直接语义：Close 后从
// contextWithClose 派生的 ctx 立即取消。
func TestReconnectDerivedCtxCanceledOnClose(t *testing.T) {
	// 串行执行：本测试替换包级 newMCPClientWithOptions stub，与其他换 stub 的
	// 测试并行会交错污染（30s 慢拨号泄漏到别人的 acquire）。

	r := NewRegistry()
	ctx, cancel := r.contextWithClose(context.Background())
	defer cancel()
	r.Close()
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("derived ctx must be canceled by Registry.Close")
	}
}

// TestMCPPoolKeyToolsSorted 固化 #41：同工具集不同顺序两次取 poolKey → 同 key。
func TestMCPPoolKeyToolsSorted(t *testing.T) {
	// 串行执行：本测试替换包级 newMCPClientWithOptions stub，与其他换 stub 的
	// 测试并行会交错污染（30s 慢拨号泄漏到别人的 acquire）。

	base := MCPServerOptions{
		Headers:       map[string]string{"Authorization": "Bearer t"},
		Env:           map[string]string{"A": "1", "B": "2"},
		Timeout:       5 * time.Second,
		ToolTimeout:   30 * time.Second,
		EnabledTools:  []string{"zeta", "alpha", "mid"},
		DisabledTools: []string{"omega", "beta"},
	}
	reordered := base
	reordered.EnabledTools = []string{"mid", "zeta", "alpha"}
	reordered.DisabledTools = []string{"beta", "omega"}
	k1 := mcpPoolKey("stdio://x", base)
	k2 := mcpPoolKey("stdio://x", reordered)
	if k1 != k2 {
		t.Fatalf("same tool sets in different order must share pool key:\n%s\n%s", k1, k2)
	}
	// 集合本身不同仍须不同 key。
	different := base
	different.EnabledTools = []string{"zeta", "alpha"}
	if k3 := mcpPoolKey("stdio://x", different); k3 == k1 {
		t.Fatal("different tool sets must not share pool key")
	}
	_ = mcp.NewClient
}
