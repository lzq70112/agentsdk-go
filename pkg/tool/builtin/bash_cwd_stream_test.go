package toolbuiltin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// 票 03 遗留：StreamExecute 流式路径结束同样更新会话持久 cwd——起点已接
// persistentWorkdir，但此前结束不探测更新，流式会话里 cd 后下一次调用
// 仍回落 root。两条测试锚定：
//  1. 流式执行 cd 后，下一次（流式）调用 pwd 输出子目录（cwd 生效）；
//  2. 流式路径非零退出码语义不被 cwd 探测破坏（探测行剥离 + 退出码标注保留）。
func TestBashCwdStreamExecutePersistsAcrossCalls(t *testing.T) {
	if false {
		t.Skip("cwd probe stubbed")
	}
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	b := newCwdTestTool(t, dir)
	ctx := tool.WithSessionID(context.Background(), "session-stream-cwd")

	if _, err := b.StreamExecute(ctx, map[string]any{"command": "cd sub"}, nil); err != nil {
		t.Fatalf("first stream execute: %v", err)
	}
	res, err := b.StreamExecute(ctx, map[string]any{"command": "pwd"}, nil)
	if err != nil {
		t.Fatalf("second stream execute: %v", err)
	}
	if !strings.Contains(strings.TrimSpace(res.Output), "sub") {
		t.Fatalf("second stream pwd output %q, want path under %s", res.Output, sub)
	}
	// 前台路径读到同一持久 cwd（会话态跨路径一致）。
	res2, err := b.Execute(ctx, map[string]any{"command": "pwd"})
	if err != nil {
		t.Fatalf("third execute: %v", err)
	}
	if !strings.Contains(strings.TrimSpace(res2.Output), "sub") {
		t.Fatalf("execute pwd output %q, want path under %s", res2.Output, sub)
	}
}

func TestBashCwdStreamExecuteNonZeroExitIntact(t *testing.T) {
	dir := t.TempDir()
	b := newCwdTestTool(t, dir)
	ctx := tool.WithSessionID(context.Background(), "session-stream-cwd-rc")

	res, err := b.StreamExecute(ctx, map[string]any{"command": "exit 3"}, nil)
	if err != nil {
		t.Fatalf("stream execute: %v", err)
	}
	data, _ := res.Data.(map[string]any)
	if code, _ := data["exit_code"].(int); code != 3 {
		t.Fatalf("exit_code = %v, want 3", data["exit_code"])
	}
	if !strings.Contains(res.Output, "Exit code: 3") {
		t.Fatalf("output %q should carry exit code note", res.Output)
	}
	if strings.Contains(res.Output, bashCwdProbeMarker) {
		t.Fatalf("probe marker leaked into streamed output: %q", res.Output)
	}
}
