// 票 25（2027-01-02 gap-fix wave2）：#71 多段 Content 拼接 + stdio headers
// 告警；#102 dialCtx 成功后释放；#114 含空格/引号 command 明确报错。
package tool

import (
	"context"
	"os/exec"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/mcp"
)

// #71：多段 TextContent 必须全部拼接（换行连接），不能只取首段。
func TestMCPTextContentJoinsAllSegments(t *testing.T) {
	t.Parallel()

	content := []mcp.Content{
		&mcp.TextContent{Text: "alpha"},
		&mcp.TextContent{Text: "beta"},
		&mcp.TextContent{Text: "gamma"},
	}
	got := firstTextContent(content)
	want := "alpha\nbeta\ngamma"
	if got != want {
		t.Fatalf("expected %q, got %q", want, got)
	}
}

// #71：非文本段之间要被跳过，不产出空行。
func TestMCPTextContentSkipsNonText(t *testing.T) {
	t.Parallel()

	content := []mcp.Content{
		&mcp.TextContent{Text: "a"},
		&mcp.ImageContent{},
		&mcp.TextContent{Text: "b"},
	}
	got := firstTextContent(content)
	if got != "a\nb" {
		t.Fatalf("expected %q, got %q", "a\nb", got)
	}
}

// #71：stdio（CommandTransport）配置 headers 时必须报错/告警，而非静默忽略。
func TestApplyMCPTransportOptionsStdioHeadersWarns(t *testing.T) {
	t.Parallel()

	transport := &mcp.CommandTransport{}
	opts := MCPServerOptions{Headers: map[string]string{"Authorization": "Bearer x"}}
	err := applyMCPTransportOptions(transport, opts)
	if err == nil {
		t.Fatalf("expected error/warning for stdio headers")
	}
	if !strings.Contains(err.Error(), "headers") {
		t.Fatalf("expected headers mention, got %v", err)
	}
}

// #114：含空格（且非引号包裹）的 stdio command 必须给出明确错误。
func TestBuildStdioTransportSpaceInPath(t *testing.T) {
	t.Parallel()

	_, err := buildStdioTransportForTest(context.Background(), `C:\Program Files\tool\server.exe --flag`)
	if err == nil {
		t.Fatalf("expected explicit error for command with spaces")
	}
	if !strings.Contains(err.Error(), "空格") && !strings.Contains(err.Error(), "space") {
		t.Fatalf("expected error to mention spaces, got %v", err)
	}
}

// #114：正常路径与引号包裹路径不受影响。
func TestBuildStdioTransportQuotedPathOK(t *testing.T) {
	t.Parallel()

	tr, err := buildStdioTransportForTest(context.Background(), `"C:\Program Files\tool\server.exe" --flag`)
	if err != nil {
		t.Fatalf("unexpected error for quoted path: %v", err)
	}
	cmd, ok := mcpCommandOf(tr)
	if !ok {
		t.Fatalf("expected CommandTransport")
	}
	if cmd.Path == "" || !strings.HasSuffix(cmd.Path, "server.exe") {
		t.Fatalf("unexpected command path %q", cmd.Path)
	}
	if len(cmd.Args) != 2 || cmd.Args[1] != "--flag" {
		t.Fatalf("unexpected args %v", cmd.Args)
	}
}

// 测试入口：直接经导出面 buildSessionTransport 之外还有 registry 侧包装，
// 这里经 mcp 包的 spec 解析路径验证（registry 的 stdio 构建最终走到这里）。
func buildStdioTransportForTest(ctx context.Context, spec string) (mcp.Transport, error) {
	return mcp.BuildStdioTransport(ctx, spec)
}

func mcpCommandOf(tr mcp.Transport) (*exec.Cmd, bool) {
	ct, ok := tr.(*mcp.CommandTransport)
	if !ok || ct == nil {
		return nil, false
	}
	return ct.Command, true
}
