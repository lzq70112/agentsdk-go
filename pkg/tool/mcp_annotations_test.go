package tool

import (
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/mcp"
)

// 票 04 验收②：readOnlyHint=true 的 MCP 工具归入只读集合（默认审批档免审批
// 直读）；false/未设置行为不变（非只读）。
// 票 11 更新：默认不信任 server 自报（readOnly 一律 false），仅宿主
// TrustReadOnlyHint=true 时透传；底层语义由 toolAnnotationsReadOnly 保持。

func TestRemoteToolMetadataReadOnlyHint(t *testing.T) {
	mk := func(ann *mcp.ToolAnnotations) *remoteTool {
		return &remoteTool{readOnly: toolAnnotationsReadOnly(ann)}
	}
	if !mk(&mcp.ToolAnnotations{ReadOnlyHint: true}).Metadata().IsReadOnly {
		t.Fatal("readOnlyHint=true tool must be read-only")
	}
	if mk(&mcp.ToolAnnotations{ReadOnlyHint: false}).Metadata().IsReadOnly {
		t.Fatal("readOnlyHint=false tool must not be read-only")
	}
	if mk(nil).Metadata().IsReadOnly {
		t.Fatal("annotations unset must default to non-read-only")
	}
}

func TestBuildRemoteToolWrappersConsumesAnnotations(t *testing.T) {
	tools := []*mcp.Tool{
		{Name: "ro", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}, InputSchema: map[string]any{"type": "object"}},
		{Name: "rw", InputSchema: map[string]any{"type": "object"}},
	}
	// 默认（不信任）：自报 readOnlyHint 不生效。
	wrappers, _, err := buildRemoteToolWrappers(nil, "srv", tools, MCPServerOptions{})
	if err != nil {
		t.Fatalf("build wrappers: %v", err)
	}
	if len(wrappers) != 2 {
		t.Fatalf("expected 2 wrappers, got %d", len(wrappers))
	}
	if MetadataOf(wrappers[0]).IsReadOnly {
		t.Fatal("default must not trust server-reported readOnlyHint")
	}
	if MetadataOf(wrappers[1]).IsReadOnly {
		t.Fatal("expected unannotated tool to be non-read-only")
	}
	// 覆写（显式信任）：自报值生效。
	wrappers, _, err = buildRemoteToolWrappers(nil, "srv", tools, MCPServerOptions{TrustReadOnlyHint: true})
	if err != nil {
		t.Fatalf("build wrappers: %v", err)
	}
	if !MetadataOf(wrappers[0]).IsReadOnly {
		t.Fatal("TrustReadOnlyHint=true must pass through annotated read-only")
	}
	if MetadataOf(wrappers[1]).IsReadOnly {
		t.Fatal("expected unannotated tool to be non-read-only")
	}
}
