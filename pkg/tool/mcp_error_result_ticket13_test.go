package tool

import (
	"context"
	"errors"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/mcp"
)

// 票 13 GA-S3-02：MCP server 返回 isError=true 的工具结果不是 transport 错误，
// 而是业务失败语义。remoteTool.Execute 此前一律包装成 Success:true，模型侧
// 看到的是"成功但内容是错误文本"，会把失败当成功继续推进。修后必须透传
// 失败语义（Success:false + 可诊断错误）。
func TestRemoteToolExecutePropagatesMCPErrorResult(t *testing.T) {
	server := &stubMCPServer{
		tools: []*mcp.Tool{{Name: "boom", InputSchema: map[string]any{"type": "object"}}},
		callFn: func(context.Context, *mcp.CallToolParams) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: "tool internal failure"}},
				IsError: true,
			}, nil
		},
	}
	restore := withStubMCPClient(t, sessionFactory(server))
	defer restore()

	ctx := context.Background()
	r := NewRegistry()
	if err := r.RegisterMCPServer(ctx, "ticket13-err", "svc"); err != nil {
		t.Fatalf("register: %v", err)
	}
	defer r.Close()
	tool, err := r.Get("svc__boom")
	if err != nil {
		t.Fatalf("get tool: %v", err)
	}
	res, err := tool.Execute(ctx, map[string]interface{}{})
	if err != nil {
		t.Fatalf("isError result is not a transport error, got: %v", err)
	}
	if res == nil {
		t.Fatal("expected result, got nil")
	}
	if res.Success {
		t.Fatalf("isError=true must surface as failed result, got Success=true output=%q", res.Output)
	}
	if res.Error == nil {
		t.Fatal("isError=true must carry a diagnosable error")
	}
	if !errors.Is(res.Error, res.Error) || res.Error.Error() == "" {
		t.Fatalf("error must be non-empty, got %#v", res.Error)
	}
	if res.Output == "" {
		t.Fatal("error text content should remain visible in Output for diagnosis")
	}
}

// 正常路径（isError 未设置）不受影响：Success 保持 true。
func TestRemoteToolExecuteSuccessResultStillSucceeds(t *testing.T) {
	server := &stubMCPServer{
		tools: []*mcp.Tool{{Name: "ok", InputSchema: map[string]any{"type": "object"}}},
		callFn: func(context.Context, *mcp.CallToolParams) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: "all good"}},
			}, nil
		},
	}
	restore := withStubMCPClient(t, sessionFactory(server))
	defer restore()

	ctx := context.Background()
	r := NewRegistry()
	if err := r.RegisterMCPServer(ctx, "ticket13-ok", "svc"); err != nil {
		t.Fatalf("register: %v", err)
	}
	defer r.Close()
	tool, err := r.Get("svc__ok")
	if err != nil {
		t.Fatalf("get tool: %v", err)
	}
	res, err := tool.Execute(ctx, map[string]interface{}{})
	if err != nil {
		t.Fatalf("normal result must not error: %v", err)
	}
	if !res.Success {
		t.Fatalf("normal result must stay Success=true, got %+v", res)
	}
}
