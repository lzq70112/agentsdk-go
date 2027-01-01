package toolbuiltin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 票 05 子项 5：CLAUDE_ENV_FILE 机制——bash 工具自身进程环境里设置该变量时，
// 指向的 env 文件（KEY=VALUE 行，# 注释与空行忽略）在构造子进程环境时注入，
// bash 会话内可见；未设置/文件缺失时静默跳过（对齐官方 hooks 写 env 文件
// 注入 bash 的机制，主仓 hooks 侧负责写该文件）。
func TestBashClaudeEnvFile(t *testing.T) {
	skipIfNoBash(t)
	dir := cleanTempDir(t)
	envFile := filepath.Join(dir, "claude.env")
	if err := os.WriteFile(envFile, []byte("# comment\nCLAUDE_TICK05_VAR=tick05-ok\n\nQUOTED=a b c\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_ENV_FILE", envFile)

	b := NewBashToolWithRoot(dir)
	b.AllowShellMetachars(true)

	// 白名单过滤后仍可见：env 文件注入发生在白名单之后（机制变量不经名单）。
	b.SetChildEnvAllowlist([]string{"UNRELATED_ONLY"})

	res, err := b.Execute(context.Background(), map[string]any{"command": "printenv CLAUDE_TICK05_VAR"})
	if err != nil || res == nil {
		t.Fatalf("execute: res=%v err=%v", res, err)
	}
	if !strings.Contains(res.Output, "tick05-ok") {
		t.Fatalf("env file var not visible in bash session: %q", res.Output)
	}

	// 文件缺失：静默跳过，命令照常执行。
	missing := filepath.Join(dir, "nope.env")
	t.Setenv("CLAUDE_ENV_FILE", missing)
	res, err = b.Execute(context.Background(), map[string]any{"command": "echo still-works"})
	if err != nil || res == nil || !strings.Contains(res.Output, "still-works") {
		t.Fatalf("missing env file should be silently skipped: res=%v err=%v", res, err)
	}
}
