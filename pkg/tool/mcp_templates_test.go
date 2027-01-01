package tool

import (
	"context"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/mcp"
)

// 票 04 验收③：resource templates 经延迟加载暴露为可读资源清单（最小面：
// list_resource_templates 列出 + 按 template 读资源——uri 参数即 template
// 渲染后的具体 URI，转发 resources/read）。

func TestRegisterMCPServerRegistersResourceTemplateTools(t *testing.T) {
	server := newFaceStubServer()
	server.tools = []*mcp.Tool{{Name: "echo", InputSchema: map[string]any{"type": "object"}}}
	server.caps = &mcp.ServerCapabilities{Resources: &mcp.ResourceCapabilities{}}
	server.templates = []*mcp.ResourceTemplate{{
		URITemplate: "mem://users/{id}", Name: "user", Description: "user by id",
	}}
	server.resourceReadFn = func(_ context.Context, params *mcp.ReadResourceParams) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{
			URI: params.URI, MIMEType: "text/plain", Text: "body of " + params.URI,
		}}}, nil
	}
	restore := withStubMCPClient(t, sessionFactory(server))
	defer restore()

	r := NewRegistry()
	if err := r.RegisterMCPServer(context.Background(), "fake", ""); err != nil {
		t.Fatalf("register failed: %v", err)
	}
	listTool, err := r.Get("list_resource_templates")
	if err != nil {
		t.Fatalf("expected list_resource_templates registered: %v", err)
	}
	res, err := listTool.Execute(context.Background(), nil)
	if err != nil {
		t.Fatalf("list templates failed: %v", err)
	}
	if !strings.Contains(res.Output, "mem://users/{id}") || !strings.Contains(res.Output, "user by id") {
		t.Fatalf("unexpected templates output %q", res.Output)
	}

	readTool, err := r.Get("read_resource_template")
	if err != nil {
		t.Fatalf("expected read_resource_template registered: %v", err)
	}
	res, err = readTool.Execute(context.Background(), map[string]any{"uri": "mem://users/42"})
	if err != nil {
		t.Fatalf("read via template failed: %v", err)
	}
	if !strings.Contains(res.Output, "body of mem://users/42") {
		t.Fatalf("unexpected read output %q", res.Output)
	}
	r.Close()
}

func TestResourceTemplateToolsAbsentWithoutCapability(t *testing.T) {
	server := newFaceStubServer()
	server.tools = []*mcp.Tool{{Name: "echo", InputSchema: map[string]any{"type": "object"}}}
	restore := withStubMCPClient(t, sessionFactory(server))
	defer restore()

	r := NewRegistry()
	if err := r.RegisterMCPServer(context.Background(), "fake", ""); err != nil {
		t.Fatalf("register failed: %v", err)
	}
	if _, err := r.Get("list_resource_templates"); err == nil {
		t.Fatal("expected no template face without resources capability")
	}
	r.Close()
}
