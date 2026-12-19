package api

import (
	"context"
	"errors"
	"testing"
	"time"
	_ "unsafe"

	"github.com/lzq70112/agentsdk-go/pkg/mcp"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

//go:linkname patchedNewMCPClient github.com/lzq70112/agentsdk-go/pkg/tool.newMCPClient
var patchedNewMCPClient func(ctx context.Context, spec string, handler func(context.Context, *mcp.ClientSession)) (*mcp.ClientSession, error)

//go:linkname patchedNewMCPClientWithOptions github.com/lzq70112/agentsdk-go/pkg/tool.newMCPClientWithOptions
var patchedNewMCPClientWithOptions func(ctx context.Context, spec string, opts tool.MCPServerOptions, handler func(context.Context, *mcp.ClientSession)) (*mcp.ClientSession, error)

type mcpCallCounter struct {
	calls int
	err   error
}

func (c *mcpCallCounter) dial(ctx context.Context, spec string, _ func(context.Context, *mcp.ClientSession)) (*mcp.ClientSession, error) {
	c.calls++
	return nil, c.err
}

type mcpCallCounterWithOptions struct {
	calls   int
	err     error
	lastOps tool.MCPServerOptions
}

func (c *mcpCallCounterWithOptions) dial(ctx context.Context, spec string, opts tool.MCPServerOptions, _ func(context.Context, *mcp.ClientSession)) (*mcp.ClientSession, error) {
	c.calls++
	c.lastOps = opts
	return nil, c.err
}

func TestRegisterMCPServersNotBlockedByBuiltinWhitelist(t *testing.T) {
	orig := patchedNewMCPClient
	counter := &mcpCallCounter{err: errors.New("dial error")}
	patchedNewMCPClient = counter.dial
	defer func() { patchedNewMCPClient = orig }()

	reg := tool.NewRegistry()
	// Builtins disabled; MCP should still attempt registration.
	if _, _, err := registerTools(reg, Options{ProjectRoot: t.TempDir(), EnabledBuiltinTools: []string{}}, nil, nil); err != nil {
		t.Fatalf("register tools: %v", err)
	}

	// 连接失败只降级跳过（旧行为是整体报错炸 New）：不返回错误、连通名单为空，
	// 但注册尝试仍发生。
	connected := registerMCPServers(context.Background(), reg, nil, []mcpServer{{Spec: "stdio://dummy"}})
	if len(connected) != 0 {
		t.Fatalf("expected empty connected list on dial failure, got %v", connected)
	}
	if counter.calls != 1 {
		t.Fatalf("expected MCP dial invoked once, got %d", counter.calls)
	}
}

func TestRegisterMCPServersWithToolOptionsUsesOptionsDialer(t *testing.T) {
	origBase := patchedNewMCPClient
	origOpts := patchedNewMCPClientWithOptions
	baseCounter := &mcpCallCounter{err: errors.New("base dial should not be called")}
	optCounter := &mcpCallCounterWithOptions{err: errors.New("dial error")}
	patchedNewMCPClient = baseCounter.dial
	patchedNewMCPClientWithOptions = optCounter.dial
	defer func() {
		patchedNewMCPClient = origBase
		patchedNewMCPClientWithOptions = origOpts
	}()

	reg := tool.NewRegistry()
	connected := registerMCPServers(context.Background(), reg, nil, []mcpServer{{
		Name:               "svc",
		Spec:               "stdio://dummy",
		EnabledTools:       []string{"echo"},
		DisabledTools:      []string{"sum"},
		ToolTimeoutSeconds: 3,
	}})
	// 连接失败降级：不返回错误、连通名单为空，但 options 拨号器仍被调用且参数
	// 完整透传。
	if len(connected) != 0 {
		t.Fatalf("expected empty connected list on dial failure, got %v", connected)
	}
	if baseCounter.calls != 0 {
		t.Fatalf("expected default dialer unused, got %d", baseCounter.calls)
	}
	if optCounter.calls != 1 {
		t.Fatalf("expected options dialer called once, got %d", optCounter.calls)
	}
	if optCounter.lastOps.ToolTimeout != 3*time.Second {
		t.Fatalf("expected tool timeout propagated, got %v", optCounter.lastOps.ToolTimeout)
	}
	if len(optCounter.lastOps.EnabledTools) != 1 || optCounter.lastOps.EnabledTools[0] != "echo" {
		t.Fatalf("expected enabled tools propagated, got %+v", optCounter.lastOps.EnabledTools)
	}
	if len(optCounter.lastOps.DisabledTools) != 1 || optCounter.lastOps.DisabledTools[0] != "sum" {
		t.Fatalf("expected disabled tools propagated, got %+v", optCounter.lastOps.DisabledTools)
	}
}

// 降级语义：多个 server 全部连接失败时逐个尝试、逐个跳过，不返回错误、
// 连通名单为空——宿主进程不再因单个 MCP 故障退出。
func TestRegisterMCPServersSkipsAllFailures(t *testing.T) {
	orig := patchedNewMCPClient
	counter := &mcpCallCounter{err: errors.New("dial error")}
	patchedNewMCPClient = counter.dial
	defer func() { patchedNewMCPClient = orig }()

	reg := tool.NewRegistry()
	connected := registerMCPServers(context.Background(), reg, nil, []mcpServer{
		{Name: "bad1", Spec: "stdio://bad1"},
		{Name: "bad2", Spec: "stdio://bad2"},
	})
	if len(connected) != 0 {
		t.Fatalf("expected empty connected list, got %v", connected)
	}
	if counter.calls != 2 {
		t.Fatalf("expected both dials attempted, got %d", counter.calls)
	}
	if len(reg.ListMCPServers()) != 0 {
		t.Fatalf("expected no MCP sessions registered")
	}
}
