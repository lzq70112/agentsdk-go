package api

import (
	"fmt"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// TestAnnotateSymlinkDenialCode 票 02-b：ErrSymlinkDetected 统一拒绝码——
// 带 Result 的失败调用补 Data["error"]="symlink_detected"；无 Result 的裸
// err 调用补失败 Result；成功路径不受影响。
func TestAnnotateSymlinkDenialCode(t *testing.T) {
	wrapped := fmt.Errorf("tool failed: %w", sandbox.ErrSymlinkDetected)
	cr := &tool.CallResult{Result: &tool.ToolResult{
		Success: false,
		Data:    map[string]any{},
	}}
	annotateSymlinkDenial(cr, wrapped)
	if got, _ := cr.Result.Data.(map[string]any)["error"]; got != "symlink_detected" {
		t.Fatalf("want symlink_detected, got %v", got)
	}

	bare := &tool.CallResult{}
	annotateSymlinkDenial(bare, wrapped)
	if bare.Result == nil {
		t.Fatal("bare err must produce failure Result")
	}
	if got, _ := bare.Result.Data.(map[string]any)["error"]; got != "symlink_detected" {
		t.Fatalf("bare: want symlink_detected, got %v", got)
	}

	ok := &tool.CallResult{Result: &tool.ToolResult{Success: true, Data: map[string]any{}}}
	annotateSymlinkDenial(ok, nil)
	if _, exists := ok.Result.Data.(map[string]any)["error"]; exists {
		t.Fatal("success path must not be annotated")
	}
}
