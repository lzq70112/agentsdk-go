package toolbuiltin

import (
	"context"
	"testing"
)

// 票 05 子项 3：bash 可选 description 参数——透传到 ToolResult.Data（审批卡
// 与日志经 data 渲染即自动可见），不参与校验与执行。
func TestBashDescriptionParamCarriedToResultData(t *testing.T) {
	skipIfNoBash(t)
	dir := cleanTempDir(t)
	b := NewBashToolWithRoot(dir)
	b.AllowShellMetachars(true)

	res, err := b.Execute(context.Background(), map[string]any{
		"command":     "echo desc-ok",
		"description": "验证 description 透传",
	})
	if err != nil || res == nil {
		t.Fatalf("execute: res=%v err=%v", res, err)
	}
	data, ok := res.Data.(map[string]interface{})
	if !ok || data["description"] != "验证 description 透传" {
		t.Fatalf("description not carried: %v", res.Data)
	}

	// 未传时不出现（旧行为不变）。
	res, err = b.Execute(context.Background(), map[string]any{"command": "echo plain"})
	if err != nil || res == nil {
		t.Fatalf("execute plain: res=%v err=%v", res, err)
	}
	data = res.Data.(map[string]interface{})
	if _, present := data["description"]; present {
		t.Fatalf("description should be absent when not provided: %v", data)
	}
}
