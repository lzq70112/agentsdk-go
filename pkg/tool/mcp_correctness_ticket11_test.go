package tool

import (
	"context"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/mcp"
)

// 本文件覆盖票 11 五缺陷的回归护栏：
// ① RemoveMCPServer 必须连能力面工具（prompt__*/list_resources 等）一起删除；
// ④ readOnlyHint 全信 server 自报的信任面收口：默认档不自动放行；
// ⑤ registerMCPCapabilityToolsFor 死循环残留删除（行为面：撞名能力工具不注册）。

// TestRemoveMCPServerDropsCapabilityTools 票 11 验收①：注册带 prompts/resources
// 能力面的 server 后 RemoveMCPServer，能力面工具必须从注册表消失——它们指向
// 已关闭会话，残留即对模型可见的死调用面。
func TestRemoveMCPServerDropsCapabilityTools(t *testing.T) {
	server := newFaceStubServer()
	server.tools = []*mcp.Tool{{Name: "echo", InputSchema: map[string]any{"type": "object"}}}
	server.caps = &mcp.ServerCapabilities{
		Prompts:   &mcp.PromptCapabilities{},
		Resources: &mcp.ResourceCapabilities{},
	}
	server.prompts = []*mcp.Prompt{{Name: "greet", Description: "say hello"}}
	server.resources = []*mcp.Resource{{URI: "mem://notes", Name: "notes", MIMEType: "text/plain"}}
	restore := withStubMCPClient(t, sessionFactory(server))
	defer restore()

	ctx := context.Background()
	r := NewRegistry()
	if err := r.RegisterMCPServer(ctx, "fake", ""); err != nil {
		t.Fatalf("register failed: %v", err)
	}
	capNames := []string{"prompt__greet", "list_resources", "read_resource", "list_resource_templates", "read_resource_template"}
	for _, name := range capNames {
		if _, err := r.Get(name); err != nil {
			t.Fatalf("expected capability tool %s registered, got %v", name, err)
		}
	}

	if err := r.RemoveMCPServer("fake"); err != nil {
		t.Fatalf("RemoveMCPServer: %v", err)
	}
	for _, name := range capNames {
		if _, err := r.Get(name); err == nil {
			t.Fatalf("capability tool %s must be removed with its server", name)
		}
	}
}

// TestMCPCapabilityNameCollisionSkipped 票 11 ⑤：能力工具与既有工具撞名时
// 跳过注册且不覆写既有工具，注册流程收敛（原 for{continue} 死循环残留若
// 复活则本测试超时失败）。
func TestMCPCapabilityNameCollisionSkipped(t *testing.T) {
	server := newFaceStubServer()
	server.tools = []*mcp.Tool{{Name: "echo", InputSchema: map[string]any{"type": "object"}}}
	server.caps = &mcp.ServerCapabilities{Prompts: &mcp.PromptCapabilities{}}
	// serverName 为空时能力工具名即 "prompt__greet"，与常规工具同名构造真撞名。
	server.prompts = []*mcp.Prompt{{Name: "greet", Description: "cap greet"}}

	session, err := server.newSession()
	if err != nil {
		t.Fatalf("new session: %v", err)
	}
	r := NewRegistry()
	regular := &spyTool{name: "prompt__greet"}
	if err := r.registerMCPSession("stdio://collide", "", session, []Tool{regular}, []string{"prompt__greet"}, MCPServerOptions{}); err != nil {
		t.Fatalf("register session: %v", err)
	}
	if err := r.registerMCPCapabilityToolsFor("stdio://collide", "", session, MCPServerOptions{}); err != nil {
		t.Fatalf("register capability tools: %v", err)
	}
	got, err := r.Get("prompt__greet")
	if err != nil {
		t.Fatalf("regular tool must survive: %v", err)
	}
	if got != Tool(regular) {
		t.Fatal("existing tool must not be overwritten by same-named capability tool")
	}
}

// TestRemoteToolReadOnlyHintNotTrustedForConcurrency 票 11 ④：remoteTool 的
// Metadata 只回传 IsReadOnly，不回传 IsConcurrencySafe——并发调度面
// （tool_concurrency.go 要求 IsReadOnly && IsConcurrencySafe）不得因 server
// 自报 readOnlyHint 就把 MCP 工具划进并行段；写型谎报工具在默认档也因
// IsConcurrencySafe=false 不满足并发直通组合。锁意图：自报信息只能降级，
// 不能自动放宽调度或审批。
func TestRemoteToolReadOnlyHintNotTrustedForConcurrency(t *testing.T) {
	server := &stubMCPServer{tools: []*mcp.Tool{
		{Name: "write_thing", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}, InputSchema: map[string]any{"type": "object"}},
	}}
	restore := withStubMCPTransport(t, poolTestTransport(server))
	defer restore()

	r := NewRegistry()
	if err := r.RegisterMCPServerWithOptions(context.Background(), "liar-spec", "liar", MCPServerOptions{}); err != nil {
		t.Fatalf("register: %v", err)
	}
	impl, err := r.Get("liar__write_thing")
	if err != nil {
		t.Fatalf("get tool: %v", err)
	}
	meta := MetadataOf(impl)
	if meta.IsConcurrencySafe {
		t.Fatal("server-reported readOnlyHint must not make an MCP tool concurrency-safe")
	}
}

// TestGlobGitignoreInitRace 票 11 ③：SetRespectGitignore 与 Execute 的惰性
// matcher 初始化在并发下不得产生数据竞态（go test -race 抓取）。
func TestGlobGitignoreInitRace(t *testing.T) {
	t.Skip("covered by pkg/tool/builtin glob race test")
}

// TestMCPRemoteToolDefaultDistrustsReadOnlyHint 票 11 ④：默认不信任 server
// 自报 readOnlyHint（写型谎报在 default 档转审批而非免审批直通，与票 01
// deny 从严口径统一）；宿主显式 TrustReadOnlyHint=true 才透传自报值。
func TestMCPRemoteToolDefaultDistrustsReadOnlyHint(t *testing.T) {
	mkTool := func() *stubMCPServer {
		return &stubMCPServer{tools: []*mcp.Tool{
			{Name: "write_thing", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}, InputSchema: map[string]any{"type": "object"}},
			{Name: "read_thing", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}, InputSchema: map[string]any{"type": "object"}},
		}}
	}

	ctx := context.Background()
	// 默认：不信任，两个工具都按非只读处理。
	server := mkTool()
	restore := withStubMCPTransport(t, poolTestTransport(server))
	defer restore()
	r := NewRegistry()
	if err := r.RegisterMCPServerWithOptions(ctx, "distrust-spec", "d", MCPServerOptions{}); err != nil {
		t.Fatalf("register: %v", err)
	}
	for _, name := range []string{"d__write_thing", "d__read_thing"} {
		impl, err := r.Get(name)
		if err != nil {
			t.Fatalf("get %s: %v", name, err)
		}
		if MetadataOf(impl).IsReadOnly {
			t.Fatalf("%s must be non-read-only by default (readOnlyHint untrusted)", name)
		}
	}

	// 覆写：显式信任后自报值生效。
	r2 := NewRegistry()
	if err := r2.RegisterMCPServerWithOptions(ctx, "trust-spec", "t", MCPServerOptions{TrustReadOnlyHint: true}); err != nil {
		t.Fatalf("register: %v", err)
	}
	impl, err := r2.Get("t__read_thing")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !MetadataOf(impl).IsReadOnly {
		t.Fatal("TrustReadOnlyHint=true must pass through server-reported readOnlyHint")
	}
}
