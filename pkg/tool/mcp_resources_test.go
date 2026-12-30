package tool

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/mcp"
)

// 本文件覆盖票11 验收①：MCP resources/prompts 能力协商、工具面注册与
// 未支持 server 上的优雅降级（现状行为不回退），以及通知先于响应到达时
// 请求不串响应（gocode 健壮性语义在官方 go-sdk 客户端上的等价验证）。

func TestRegisterMCPServerRegistersPromptTools(t *testing.T) {
	server := newFaceStubServer()
	server.tools = []*mcp.Tool{{Name: "echo", InputSchema: map[string]any{"type": "object"}}}
	server.caps = &mcp.ServerCapabilities{Prompts: &mcp.PromptCapabilities{}}
	server.prompts = []*mcp.Prompt{{
		Name:        "greet",
		Description: "say hello",
		Arguments:   []*mcp.PromptArgument{{Name: "who", Required: true}},
	}}
	server.promptGetFn = func(_ context.Context, params *mcp.GetPromptParams) (*mcp.GetPromptResult, error) {
		if params.Name != "greet" {
			return nil, fmt.Errorf("unexpected prompt %s", params.Name)
		}
		return &mcp.GetPromptResult{Messages: []*mcp.PromptMessage{{
			Role: "user", Content: &mcp.TextContent{Text: "hello " + params.Arguments["who"]},
		}}}, nil
	}
	restore := withStubMCPClient(t, sessionFactory(server))
	defer restore()

	r := NewRegistry()
	if err := r.RegisterMCPServer(context.Background(), "fake", ""); err != nil {
		t.Fatalf("register failed: %v", err)
	}
	promptTool, err := r.Get("prompt__greet")
	if err != nil {
		t.Fatalf("expected prompt tool registered: %v", err)
	}
	if promptTool.Description() != "say hello" {
		t.Fatalf("unexpected description %q", promptTool.Description())
	}
	res, err := promptTool.Execute(context.Background(), map[string]any{"who": "mcp"})
	if err != nil {
		t.Fatalf("prompt execute failed: %v", err)
	}
	if !strings.Contains(res.Output, "hello mcp") {
		t.Fatalf("unexpected prompt output %q", res.Output)
	}
	r.Close()
}

func TestRegisterMCPServerRegistersResourceTools(t *testing.T) {
	server := newFaceStubServer()
	server.tools = []*mcp.Tool{{Name: "echo", InputSchema: map[string]any{"type": "object"}}}
	server.caps = &mcp.ServerCapabilities{Resources: &mcp.ResourceCapabilities{}}
	server.resources = []*mcp.Resource{{
		URI: "mem://notes", Name: "notes", MIMEType: "text/plain", Description: "team notes",
	}}
	server.resourceReadFn = func(_ context.Context, params *mcp.ReadResourceParams) (*mcp.ReadResourceResult, error) {
		if params.URI != "mem://notes" {
			return nil, fmt.Errorf("unexpected uri %s", params.URI)
		}
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{
			URI: params.URI, MIMEType: "text/plain", Text: "note body",
		}}}, nil
	}
	restore := withStubMCPClient(t, sessionFactory(server))
	defer restore()

	r := NewRegistry()
	if err := r.RegisterMCPServer(context.Background(), "fake", ""); err != nil {
		t.Fatalf("register failed: %v", err)
	}
	listTool, err := r.Get("list_resources")
	if err != nil {
		t.Fatalf("expected list_resources tool: %v", err)
	}
	res, err := listTool.Execute(context.Background(), nil)
	if err != nil {
		t.Fatalf("list_resources failed: %v", err)
	}
	if !strings.Contains(res.Output, "mem://notes") {
		t.Fatalf("unexpected listing %q", res.Output)
	}

	readTool, err := r.Get("read_resource")
	if err != nil {
		t.Fatalf("expected read_resource tool: %v", err)
	}
	res, err = readTool.Execute(context.Background(), map[string]any{"uri": "mem://notes"})
	if err != nil {
		t.Fatalf("read_resource failed: %v", err)
	}
	if !strings.Contains(res.Output, "note body") {
		t.Fatalf("unexpected content %q", res.Output)
	}
	r.Close()
}

func TestRegisterMCPServerDegradesWithoutPromptsResourcesCapability(t *testing.T) {
	// 现状行为不回退：server 不声明 prompts/resources 能力时，不注册任何
	// prompt/resource 工具，tools 面照常工作（优雅降级）。
	server := newFaceStubServer()
	server.tools = []*mcp.Tool{{Name: "echo", InputSchema: map[string]any{"type": "object"}}}
	restore := withStubMCPClient(t, sessionFactory(server))
	defer restore()

	r := NewRegistry()
	if err := r.RegisterMCPServer(context.Background(), "fake", ""); err != nil {
		t.Fatalf("register failed: %v", err)
	}
	if _, err := r.Get("prompt__greet"); err == nil {
		t.Fatal("prompt tool must not register without prompts capability")
	}
	if _, err := r.Get("list_resources"); err == nil {
		t.Fatal("resource tools must not register without resources capability")
	}
	if _, err := r.Get("echo"); err != nil {
		t.Fatalf("tools face must stay intact: %v", err)
	}
	r.Close()
}

func TestMCPToolListChangedRefreshesPromptFace(t *testing.T) {
	// prompts/list_changed 通知同样触发工具面刷新：新增 prompt 后可达。
	server := newFaceStubServer()
	server.tools = []*mcp.Tool{{Name: "echo", InputSchema: map[string]any{"type": "object"}}}
	server.caps = &mcp.ServerCapabilities{Prompts: &mcp.PromptCapabilities{}}
	server.promptGetFn = func(_ context.Context, params *mcp.GetPromptParams) (*mcp.GetPromptResult, error) {
		return &mcp.GetPromptResult{Messages: []*mcp.PromptMessage{{
			Role: "user", Content: &mcp.TextContent{Text: "hi " + params.Name},
		}}}, nil
	}
	restore := withStubMCPClient(t, sessionFactory(server))
	defer restore()

	r := NewRegistry()
	if err := r.RegisterMCPServer(context.Background(), "fake", ""); err != nil {
		t.Fatalf("register failed: %v", err)
	}
	server.mu.Lock()
	server.prompts = []*mcp.Prompt{{Name: "late", Description: "added later"}}
	server.mu.Unlock()

	handler := r.mcpToolsChangedHandler("fake")
	info := r.mcpSessions[0]
	handler(context.Background(), info.session)

	found := false
	for i := 0; i < 50; i++ {
		if _, err := r.Get("prompt__late"); err == nil {
			found = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !found {
		t.Fatalf("expected prompt face refresh to register prompt__late")
	}
	r.Close()
}

func TestMCPNotificationDoesNotDesynchronizeResponses(t *testing.T) {
	// 通知先于响应到达（server 在 tools/list 响应前推 list_changed 通知）时，
	// 请求-响应配对不被破坏（gocode mcpclient.go:468 语义等价验证）。
	server := newFaceStubServer()
	server.tools = []*mcp.Tool{{Name: "echo", InputSchema: map[string]any{"type": "object"}}}
	server.notifyBeforeList = true
	restore := withStubMCPClient(t, sessionFactory(server))
	defer restore()

	r := NewRegistry()
	if err := r.RegisterMCPServer(context.Background(), "fake", ""); err != nil {
		t.Fatalf("register failed with notification-before-response: %v", err)
	}
	if _, err := r.Get("echo"); err != nil {
		t.Fatalf("tools face broken by notification: %v", err)
	}
	r.Close()
}

func TestDefaultMCPServerTimeoutIs30s(t *testing.T) {
	// gocode handshakeTimeout 语义：初始化握手超时 30s（覆盖 npx 冷启动），
	// 防止 server 永不应答时调用方无限阻塞。
	if defaultMCPServerConnectTimeout != 30*time.Second {
		t.Fatalf("expected 30s default connect timeout, got %v", defaultMCPServerConnectTimeout)
	}
}

func TestRegisterMCPServerAppliesDefaultConnectTimeout(t *testing.T) {
	// 未显式配置 Timeout 时，拨号上下文必须带 30s 缺省 deadline。
	server := newFaceStubServer()
	server.tools = []*mcp.Tool{{Name: "echo", InputSchema: map[string]any{"type": "object"}}}
	var gotDeadline bool
	origClient := newMCPClient
	newMCPClient = func(ctx context.Context, _ string, _ mcpListChangedHandler) (*mcp.ClientSession, error) {
		deadline, ok := ctx.Deadline()
		gotDeadline = ok && time.Until(deadline) > 25*time.Second && time.Until(deadline) <= 30*time.Second
		return server.newSession()
	}
	defer func() { newMCPClient = origClient }()

	r := NewRegistry()
	if err := r.RegisterMCPServer(context.Background(), "fake", ""); err != nil {
		t.Fatalf("register failed: %v", err)
	}
	if !gotDeadline {
		t.Fatal("expected ~30s deadline on default connect context")
	}
	r.Close()
}

// newFaceStubServer 构造带 prompts/resources 面的 stub（能力协商由 caps 控制）。
func newFaceStubServer() *stubMCPServer {
	return &stubMCPServer{}
}
