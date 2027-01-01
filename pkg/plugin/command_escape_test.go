package plugin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ---- 票 15 ⑦（B-DEF-16）：projectRoot 为空时相对 @file 引用必须拒绝 ----

// 回落进程 CWD 会让校验基准随启动目录漂移：同一模板在宿主进程不同启动目录
// 下时而放行时而拒绝。根为空时 fail-closed，逼调用方显式传稳定根。
func TestReadCommandFileRefRejectsRelativeWhenRootEmpty(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "rel.md"), []byte("body"), 0o644); err != nil {
		t.Fatal(err)
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(wd) })

	cmd := Command{Template: "docs: @rel.md"}
	got := cmd.RenderContext("x", "", "")
	if strings.Contains(got, "body") {
		t.Fatalf("relative @file with empty root must be refused even under CWD, got %q", got)
	}
	if !strings.Contains(got, "读取失败") {
		t.Fatalf("refusal must carry inline marker, got %q", got)
	}
}

// 根非空时相对引用照常读取（不误伤正常路径）。
func TestReadCommandFileRefStillWorksWithRoot(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "rel.md"), []byte("body2"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := Command{Template: "docs: @rel.md"}
	got := cmd.RenderContext("x", root, "")
	if !strings.Contains(got, "body2") {
		t.Fatalf("relative @file with explicit root must work, got %q", got)
	}
}

// ---- 票 15 ⑧（B-DEF-17）：\!{...} 转义形态不执行 ----

// 正文写「注意 \!{xxx} 格式」类讲解文本时，反斜杠转义保护不触发命令执行，
// 渲染输出保留字面 !{xxx}（剥掉转义反斜杠）。
func TestExpandBashRefsEscapedBraceFormLiteral(t *testing.T) {
	cmd := Command{Template: `note: \!{echo should-not-run}`}
	got := cmd.RenderContext("", "", "")
	if strings.Contains(got, "should-not-run-executed") && !strings.Contains(got, "!{echo should-not-run}") {
		t.Fatalf("escaped form must not execute: %q", got)
	}
	if !strings.Contains(got, "!{echo should-not-run}") {
		t.Fatalf("escaped form must render literal !{...}, got %q", got)
	}
	if strings.Contains(got, `\!{`) {
		t.Fatalf("escape backslash must be stripped, got %q", got)
	}
}

// 未转义的 !{...} 照常执行（不误伤正常能力）。
func TestExpandBashRefsUnescapedStillExecutes(t *testing.T) {
	cmd := Command{Template: "now: !{echo exec-ok42}"}
	got := cmd.RenderContext("", "", "")
	if !strings.Contains(got, "exec-ok42") {
		t.Fatalf("unescaped form must still execute, got %q", got)
	}
}
