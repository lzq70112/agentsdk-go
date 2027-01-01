package api

import (
	"context"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// 票 04 验收②端到端：readOnlyHint=true 的 MCP 工具经注册表元数据在默认审批档
//（askBeforeRunningTools）免审批直读；false/未设置仍需审批。
func TestModeDecisionMCPReadOnlyHint(t *testing.T) {
	reg := tool.NewRegistry()
	ro := &fakeMCPTool{name: "mcp__srv__ro", readOnly: true}
	rw := &fakeMCPTool{name: "mcp__srv__rw"}
	reg.Register(ro)
	reg.Register(rw)

	if d := modeDecisionForCommand(reg, "askBeforeRunningTools", "mcp__srv__ro", ""); d != permissionPass {
		t.Fatalf("readOnlyHint=true tool should pass in default mode, got %v", d)
	}
	if d := modeDecisionForCommand(reg, "askBeforeRunningTools", "mcp__srv__rw", ""); d != permissionNeedApproval {
		t.Fatalf("non-read-only MCP tool should need approval, got %v", d)
	}
}

// fakeMCPTool 模拟带只读元数据的 MCP 工具（MetadataProvider 经 MetadataOf 消费）。
type fakeMCPTool struct {
	name     string
	readOnly bool
}

func (f *fakeMCPTool) Name() string                    { return f.name }
func (f *fakeMCPTool) Description() string             { return "fake" }
func (f *fakeMCPTool) Schema() *tool.JSONSchema        { return nil }
func (f *fakeMCPTool) Metadata() tool.Metadata         { return tool.Metadata{IsReadOnly: f.readOnly} }
func (f *fakeMCPTool) Execute(ctx context.Context, params map[string]any) (*tool.ToolResult, error) {
	return &tool.ToolResult{Success: true}, nil
}
