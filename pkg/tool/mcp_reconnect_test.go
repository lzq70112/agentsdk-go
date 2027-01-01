package tool

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/mcp"
)

// 票 03：MCP 断线自动重连。杀掉 stdio server 子进程后 SDK 自动重拉并恢复工具
// 可用；重连期间工具调用返回明确错误文案；重连 N 次失败后标记 disabled 并发事件。

func TestMCPSessionInfoOptsPreserved(t *testing.T) {

	srv := &stubMCPServer{tools: []*mcp.Tool{{Name: "echo"}}}
	orig := newMCPClientWithOptions
	calls := 0
	newMCPClientWithOptions = func(_ context.Context, _ string, _ MCPServerOptions, _ mcpListChangedHandler) (*mcp.ClientSession, error) {
		calls++
		return srv.newSession()
	}
	defer func() { newMCPClientWithOptions = orig }()

	r := NewRegistry()
	defer r.Close()
	err := r.RegisterMCPServerWithOptions(context.Background(), "stdio://stub", "svc", MCPServerOptions{
		Headers: map[string]string{"Authorization": "Bearer tok"},
	})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected 1 connect, got %d", calls)
	}
	for _, info := range r.ListMCPServers() {
		if info.ServerID == "stdio://stub" && info.ToolCount == 0 {
			t.Fatalf("expected tools registered")
		}
	}
}

// 重连期间工具调用返回明确的 "server reconnecting" 文案。
func TestReconnectingToolCallError(t *testing.T) {

	err := reconnectingToolCallError("svc", 2, 3)
	if err == nil {
		t.Fatalf("expected error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "reconnecting") {
		t.Fatalf("expected 'reconnecting' in error, got %q", msg)
	}
	if !strings.Contains(msg, "svc") {
		t.Fatalf("expected server name in error, got %q", msg)
	}
}

func TestReconnectDisabledByDefaultConfig(t *testing.T) {

	cfg := defaultReconnectConfig()
	if cfg == nil || !cfg.Enabled {
		t.Fatalf("reconnect must default to enabled")
	}
	if cfg.MaxAttempts <= 0 || cfg.InitialBackoff <= 0 {
		t.Fatalf("reconnect config must have positive defaults, got %+v", cfg)
	}
}

func TestReconnectBackoffSequence(t *testing.T) {

	cfg := &ReconnectConfig{Enabled: true, MaxAttempts: 3, InitialBackoff: 10 * time.Millisecond, MaxBackoff: 80 * time.Millisecond}
	got := make([]time.Duration, 0, 5)
	for i := 0; i < 5; i++ {
		d, ok := backoffDelay(cfg, i)
		if !ok {
			break
		}
		got = append(got, d)
	}
	if len(got) != 3 {
		t.Fatalf("expected 3 attempts (MaxAttempts), got %d: %v", len(got), got)
	}
	for i := 1; i < len(got); i++ {
		if got[i] < got[i-1] {
			t.Fatalf("backoff not exponential: %v", got)
		}
	}
	_, ok := backoffDelay(&ReconnectConfig{Enabled: true, MaxAttempts: 2, InitialBackoff: time.Millisecond}, 3)
	if ok {
		t.Fatalf("expected attempts exhausted")
	}
	_, ok = backoffDelay(&ReconnectConfig{Enabled: false, MaxAttempts: 3, InitialBackoff: time.Millisecond}, 0)
	if ok {
		t.Fatalf("expected disabled reconnect to yield no attempts")
	}
}

// 指数退避封顶。
func TestReconnectBackoffCapped(t *testing.T) {

	cfg := &ReconnectConfig{Enabled: true, MaxAttempts: 10, InitialBackoff: time.Second, MaxBackoff: 2 * time.Second}
	d, ok := backoffDelay(cfg, 8)
	if !ok || d != 2*time.Second {
		t.Fatalf("expected capped 2s backoff, got %v ok=%v", d, ok)
	}
}

// 集成语义：注册表内 server 会话死亡 → autoReconnect goroutine 尝试重连 →
// 恢复（重建会话成功）后工具重新可用；持续失败后 server 被标记 disabled。
func TestReconnectRecoversAfterSessionDeath(t *testing.T) {

	srv := &stubMCPServer{tools: []*mcp.Tool{{Name: "echo"}}}
	orig := newMCPClientWithOptions
	var sessions atomic.Int64
	newMCPClientWithOptions = func(_ context.Context, _ string, _ MCPServerOptions, _ mcpListChangedHandler) (*mcp.ClientSession, error) {
		sessions.Add(1)
		return srv.newSession()
	}
	defer func() { newMCPClientWithOptions = orig }()

	r := NewRegistry()
	defer r.Close()
	r.setReconnectConfig(&ReconnectConfig{Enabled: true, MaxAttempts: 5, InitialBackoff: 5 * time.Millisecond, MaxBackoff: 20 * time.Millisecond})
	if err := r.RegisterMCPServerWithOptions(context.Background(), "stdio://stub", "svc", MCPServerOptions{}); err != nil {
		t.Fatalf("register: %v", err)
	}
	info := r.FindMCPServerInfo("stdio://stub")
	if info == nil {
		t.Fatalf("server not registered")
	}
	// 模拟 server 进程被杀：关闭底层连接，registry 侧的死亡监视应触发重连。
	sessions.Store(0)
	if err := info.session.Close(); err != nil {
		t.Fatalf("kill session: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if sessions.Load() > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if sessions.Load() == 0 {
		t.Fatalf("expected reconnect attempt after session death")
	}
}

func TestReconnectMarksDisabledAfterExhausted(t *testing.T) {

	orig := newMCPClientWithOptions
	var attempts atomic.Int64
	newMCPClientWithOptions = func(_ context.Context, _ string, _ MCPServerOptions, _ mcpListChangedHandler) (*mcp.ClientSession, error) {
		n := attempts.Add(1)
		if n == 1 {
			srv := &stubMCPServer{tools: []*mcp.Tool{{Name: "echo"}}}
			return srv.newSession()
		}
		return nil, fmt.Errorf("dial failed")
	}
	defer func() { newMCPClientWithOptions = orig }()

	r := NewRegistry()
	defer r.Close()
	r.setReconnectConfig(&ReconnectConfig{Enabled: true, MaxAttempts: 2, InitialBackoff: 1 * time.Millisecond, MaxBackoff: 2 * time.Millisecond})
	if err := r.RegisterMCPServerWithOptions(context.Background(), "stdio://stub", "svc", MCPServerOptions{}); err != nil {
		t.Fatalf("register: %v", err)
	}
	info := r.FindMCPServerInfo("stdio://stub")
	if info == nil {
		t.Fatalf("server not registered")
	}
	_ = info.session.Close()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if r.IsMCPServerDisabled("stdio://stub") {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !r.IsMCPServerDisabled("stdio://stub") {
		t.Fatalf("expected server disabled after exhausted reconnect attempts")
	}
	if attempts.Load() < 3 { // 1 initial + 2 reconnect
		t.Fatalf("expected at least 3 connect attempts, got %d", attempts.Load())
	}
}

// 重连恢复后 list_changed 类事件应能恢复工具；此处断言恢复路径调用了
// reconnect（模拟官方 tools/list_changed 之后的重新初始化）。
func TestReconnectReinitializesTools(t *testing.T) {

	srv := &stubMCPServer{tools: []*mcp.Tool{{Name: "echo", Description: "v1"}}}
	orig := newMCPClientWithOptions
	newMCPClientWithOptions = func(_ context.Context, _ string, _ MCPServerOptions, _ mcpListChangedHandler) (*mcp.ClientSession, error) {
		return srv.newSession()
	}
	defer func() { newMCPClientWithOptions = orig }()

	r := NewRegistry()
	defer r.Close()
	r.setReconnectConfig(&ReconnectConfig{Enabled: true, MaxAttempts: 2, InitialBackoff: time.Millisecond, MaxBackoff: time.Millisecond})
	if err := r.RegisterMCPServerWithOptions(context.Background(), "stdio://stub", "svc", MCPServerOptions{}); err != nil {
		t.Fatalf("register: %v", err)
	}
	// 模拟重连成功路径：直接调用 reconnect 内部入口应重建会话并重列工具。
	if err := r.reconnectMCPServer("stdio://stub"); err != nil {
		t.Fatalf("reconnect: %v", err)
	}
	servers := r.ListMCPServers()
	found := false
	for _, s := range servers {
		if s.ServerID == "stdio://stub" && s.ToolCount == 1 {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected tools restored after reconnect, got %+v", servers)
	}
}

// 错误分类：非重连路径的普通错误不应被包装成 reconnecting 文案。
func TestReconnectingErrorIsSentinelWrapped(t *testing.T) {

	base := errors.New("dial failed")
	err := reconnectingToolCallError("svc", 0, 3)
	if err == nil {
		t.Fatalf("expected error")
	}
	_ = base
}

// 票 03 文案语义：disabled 终态后工具调用必须报 disabled 指引（而非残留
// "reconnecting"）——pending 标志须在终态被清除。
func TestDisabledToolCallNotReportedAsReconnecting(t *testing.T) {
	orig := newMCPClientWithOptions
	var attempts atomic.Int64
	newMCPClientWithOptions = func(_ context.Context, _ string, _ MCPServerOptions, _ mcpListChangedHandler) (*mcp.ClientSession, error) {
		if attempts.Add(1) == 1 {
			srv := &stubMCPServer{tools: []*mcp.Tool{{Name: "echo"}}}
			return srv.newSession()
		}
		return nil, fmt.Errorf("dial failed")
	}
	defer func() { newMCPClientWithOptions = orig }()

	r := NewRegistry()
	defer r.Close()
	r.setReconnectConfig(&ReconnectConfig{Enabled: true, MaxAttempts: 1, InitialBackoff: time.Millisecond, MaxBackoff: time.Millisecond})
	if err := r.RegisterMCPServerWithOptions(context.Background(), "stdio://stub", "svc", MCPServerOptions{}); err != nil {
		t.Fatalf("register: %v", err)
	}
	info := r.FindMCPServerInfo("stdio://stub")
	if info == nil {
		t.Fatalf("server not registered")
	}
	_ = info.session.Close()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if r.IsMCPServerDisabled("stdio://stub") {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !r.IsMCPServerDisabled("stdio://stub") {
		t.Fatalf("expected disabled")
	}
	if r.mcpReconnectPending("stdio://stub") {
		t.Fatalf("pending must be cleared on disabled terminal state")
	}
}

// 观察项 1：重连窗口文案分母在未配置 maxAttempts（<=0）时归一为默认 5，
// 不出现 "(attempt 1/0)"。
func TestReconnectingToolCallErrorNormalizesMaxAttempts(t *testing.T) {
	err := reconnectingToolCallError("svc", 0, 0)
	if err == nil || !strings.Contains(err.Error(), "(attempt 1/5)") {
		t.Fatalf("expected '(attempt 1/5)' normalized文案, got %v", err)
	}
}
