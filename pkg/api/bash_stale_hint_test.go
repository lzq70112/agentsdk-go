package api

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
	toolbuiltin "github.com/lzq70112/agentsdk-go/pkg/tool/builtin"
)

// newStaleHintExecutor 注册真实 read+bash 的 runtime 工具执行器（会话文件
// 状态表已挂），bash 用 workdir 承载根目录、命令内只写相对文件名（Windows
// 绝对路径的反斜杠经 bash 会损坏）。
func newStaleHintExecutor(t *testing.T, root string) *runtimeToolExecutor {
	t.Helper()
	reg := tool.NewRegistry()
	if err := reg.Register(toolbuiltin.NewReadToolWithRoot(root)); err != nil {
		t.Fatalf("register read: %v", err)
	}
	bash := toolbuiltin.NewBashToolWithRoot(root)
	bash.AllowShellMetachars(true)
	if err := reg.Register(bash); err != nil {
		t.Fatalf("register bash: %v", err)
	}
	return &runtimeToolExecutor{
		executor:  tool.NewExecutor(reg, nil),
		hooks:     &runtimeHookAdapter{},
		history:   message.NewHistory(),
		host:      "localhost",
		sessionID: "sess-stale-hint",
		fileState: tool.NewFileState(),
	}
}

func readViaTool(t *testing.T, rtExec *runtimeToolExecutor, id, path string) {
	t.Helper()
	if _, err := rtExec.Execute(context.Background(), model.ToolCall{
		ID:        id,
		Name:      "read",
		Arguments: map[string]any{"file_path": path},
	}); err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
}

func runBash(t *testing.T, rtExec *runtimeToolExecutor, id, workdir, command string) *tool.CallResult {
	t.Helper()
	res, err := rtExec.Execute(context.Background(), model.ToolCall{
		ID:   id,
		Name: "bash",
		Arguments: map[string]any{
			"command": command,
			"workdir": workdir,
		},
	})
	if err != nil {
		t.Fatalf("bash %q: %v", command, err)
	}
	return res
}

// TestRuntimeBashAppendsStaleFileHint read → bash 改该文件 → 结果附带一行
// 重读注记；后续 bash 不再改它时不重复提示（before 集合排除旧账）。
func TestRuntimeBashAppendsStaleFileHint(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(target, []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rtExec := newStaleHintExecutor(t, dir)
	readViaTool(t, rtExec, "r1", target)

	res := runBash(t, rtExec, "b1", dir, "echo two >> a.txt")
	if !strings.Contains(res.Result.Output, "Note: files read earlier were modified by this command") {
		t.Fatalf("expected stale hint in output: %q", res.Result.Output)
	}
	if !strings.Contains(res.Result.Output, "a.txt") {
		t.Fatalf("expected modified file listed in hint: %q", res.Result.Output)
	}

	// 下一条 bash 不再改它：不重复提示。
	res = runBash(t, rtExec, "b2", dir, "echo unrelated")
	if strings.Contains(res.Result.Output, "Note: files read earlier") {
		t.Fatalf("expected no repeated hint: %q", res.Result.Output)
	}
}

// TestRuntimeBashNoHintWhenFilesUnchanged bash 未改动已读文件：结果不附加
// 任何提示（无命中不注记）。
func TestRuntimeBashNoHintWhenFilesUnchanged(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(target, []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rtExec := newStaleHintExecutor(t, dir)
	readViaTool(t, rtExec, "r1", target)

	res := runBash(t, rtExec, "b1", dir, "echo hello")
	if strings.Contains(res.Result.Output, "Note: files read earlier") {
		t.Fatalf("expected no hint when files unchanged: %q", res.Result.Output)
	}
}

// TestRuntimeBashNoHintForUnreadFiles 未 read 过的文件被 bash 改动：不触发
// 提示（状态表只对已观察文件做 stale 对比）。
func TestRuntimeBashNoHintForUnreadFiles(t *testing.T) {
	dir := t.TempDir()
	rtExec := newStaleHintExecutor(t, dir)

	res := runBash(t, rtExec, "b1", dir, "echo x > fresh.txt")
	if strings.Contains(res.Result.Output, "Note: files read earlier") {
		t.Fatalf("expected no hint for unread files: %q", res.Result.Output)
	}
}
