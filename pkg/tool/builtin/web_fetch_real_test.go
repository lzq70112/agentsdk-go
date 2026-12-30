package toolbuiltin

import (
	"context"
	"strings"
	"testing"
	"time"
)

// TestWebFetchRealURL 是 Runtime 级真实抓取冒烟：抓取稳定公共 URL 验证
// HTTPS 升级 + HTML→文本链路。无外网环境时跳过（CI/离线不失败）。
func TestWebFetchRealURL(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode")
	}
	impl := NewWebFetchTool()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := impl.Execute(ctx, map[string]interface{}{
		"url":    "https://example.com",
		"prompt": "page title",
	})
	if err != nil {
		t.Skipf("network unavailable: %v", err)
	}
	// 网络失败落在 Success=false 的 ToolResult（TLS/DNS 超时等），离线环境跳过。
	if !res.Success {
		if strings.Contains(res.Output, "request failed") {
			t.Skipf("network unavailable: %s", res.Output)
		}
		t.Fatalf("fetch failed: %+v", res)
	}
	if !strings.Contains(res.Output, "Example") {
		t.Fatalf("unexpected body:\n%s", res.Output)
	}
}
