// 票 25（2027-01-02 gap-fix wave2）：#102 dialCtx 语义、#114 引号路径解析。
package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// #102（降级 S3）：Connect 成功后 dialCtx 不 cancel（SSE 挂起 GET 绑定
// dialCtx，cancel 会断开活连接）；语义以注释固化——调用方 ctx 取消不终止
// 已建立 session，session 由 Close() 管理。本测试验证成功路径 session 可用。
func TestConnectSessionDialCtxDecoupled(t *testing.T) {
	t.Parallel()

	server := newEchoServer(t)
	handler := mcpsdk.NewSSEHandler(func(*http.Request) *mcpsdk.Server { return server }, nil)
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)

	session, err := ConnectSession(context.Background(), ts.URL)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer session.Close()

	// 连接建立后立刻发起一次调用：证明 dialCtx 未被 cancel、session 活着。
	ctx, cancel := context.WithTimeout(context.Background(), 5_000_000_000)
	defer cancel()
	for _, err := range session.Tools(ctx, nil) {
		if err != nil {
			t.Fatalf("tools/list after connect: %v", err)
		}
		break
	}
}

// #114：含空格路径（未加引号）给出明确错误；引号路径正常解析；未终止引号报错。
func TestSplitStdioCommandQuoting(t *testing.T) {
	t.Parallel()

	// 引号包裹：路径含空格正确解析。
	parts, err := splitStdioCommand(`"C:\Program Files\tool\server.exe" --flag`)
	if err != nil {
		t.Fatalf("quoted path: %v", err)
	}
	if len(parts) != 2 || parts[0] != `C:\Program Files\tool\server.exe` || parts[1] != "--flag" {
		t.Fatalf("unexpected parts %q", parts)
	}

	// 未加引号：Fields 式切分后首段+次段均像路径——buildStdioTransport 层
	// 报错提示引号（splitStdioCommand 只做引号切分）。
	if _, err := BuildStdioTransport(context.Background(), `C:\Program Files\tool\server.exe --flag`); err == nil {
		t.Fatalf("expected error for unquoted path with spaces")
	} else if !strings.Contains(err.Error(), "quoted") {
		t.Fatalf("expected quoting guidance, got %v", err)
	}

	// 未终止引号：明确报错。
	if _, err := splitStdioCommand(`"C:\broken\path --flag`); err == nil {
		t.Fatalf("expected error for unterminated quote")
	}

	// 普通无空格命令不受影响。
	parts, err = splitStdioCommand("server --flag value")
	if err != nil {
		t.Fatalf("plain command: %v", err)
	}
	if len(parts) != 3 {
		t.Fatalf("unexpected parts %q", parts)
	}
}
