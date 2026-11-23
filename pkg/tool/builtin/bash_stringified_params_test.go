package toolbuiltin

import (
	"context"
	"strings"
	"testing"
)

// TestBashToolStringifiedTimeoutCoerced 端到端验证：把数字参数传成字符串的
// 模型（非原生 function-calling 系列常见）不被拒绝、超时真实生效。
// "1"（秒）若被丢弃会走默认 10 分钟超时，sleep 3 将正常完成——以 sleep 3
// 被 1 秒超时杀掉（timeout 错误）证明字符串归一在链路上真实生效。
func TestBashToolStringifiedTimeoutCoerced(t *testing.T) {
	dir := cleanTempDir(t)
	bashTool := NewBashToolWithRoot(dir)

	_, err := bashTool.Execute(context.Background(), map[string]interface{}{
		"command": "sleep 3",
		"timeout": "1",
	})
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "timeout") {
		t.Fatalf("expected stringified timeout \"1\" to be coerced and take effect (sleep 3 killed at 1s), got %v", err)
	}
}

func TestBashToolStringifiedTimeoutClamped(t *testing.T) {
	dir := cleanTempDir(t)
	bashTool := NewBashToolWithRoot(dir)

	result, err := bashTool.Execute(context.Background(), map[string]interface{}{
		"command": "true",
		"timeout": "9999",
	})
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	data := result.Data.(map[string]interface{})
	if got := data["timeout_ms"].(int64); got != maxBashTimeout.Milliseconds() {
		t.Fatalf("expected stringified timeout clamp to %d got %d", maxBashTimeout.Milliseconds(), got)
	}
}

func TestBashToolStringifiedTimeoutInvalidRejected(t *testing.T) {
	dir := cleanTempDir(t)
	bashTool := NewBashToolWithRoot(dir)

	if _, err := bashTool.Execute(context.Background(), map[string]interface{}{
		"command": "true",
		"timeout": "abc",
	}); err == nil || !strings.Contains(err.Error(), "invalid timeout") {
		t.Fatalf("expected invalid stringified timeout to be rejected, got %v", err)
	}
}
