package api

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	toolbuiltin "github.com/lzq70112/agentsdk-go/pkg/tool/builtin"
)

// TestSystemPromptIncludesClaudeMdFamily 守住票 08 验收①②在 Runtime 接线层
// 的行为：New() 时 ProjectRoot 的 CLAUDE.md 家族（父目录 + 根 + local）并入
// system prompt Memory 段，与 AGENTS.md 共存互不覆盖。
func TestSystemPromptIncludesClaudeMdFamily(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Join(root, "parent")
	workdir := filepath.Join(parent, "work")
	if err := os.MkdirAll(workdir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile := func(p, c string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(c), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(filepath.Join(parent, "CLAUDE.md"), "parent-claude-rules")
	writeFile(filepath.Join(workdir, "CLAUDE.md"), "root-claude-rules")
	writeFile(filepath.Join(workdir, "AGENTS.md"), "agents-rules")

	// 宿主以 ProjectRoot=workdir 建会话，会话 workdir 同为 workdir；父目录层
	// 由 workdir 的祖先（parent）提供——家族上界取项目根的上一级不越界。
	rt, err := New(context.Background(), Options{
		ProjectRoot:         workdir,
		Model:               staticModel{content: "ok"},
		EnabledBuiltinTools: []string{},
		RulesEnabled:        boolPtr(false),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	prompt := rt.GetSystemPrompt()
	for _, want := range []string{"parent-claude-rules", "root-claude-rules", "agents-rules"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("system prompt missing %q", want)
		}
	}
	// 顺序：父目录先拼、项目根后拼（近者优先，官方语义）。
	if strings.Index(prompt, "parent-claude-rules") > strings.Index(prompt, "root-claude-rules") {
		t.Fatal("parent CLAUDE.md must precede project-root CLAUDE.md in the memory section")
	}
}

// TestSystemPromptIncludesProjectRootClaudeLayers 守住票 08 缺陷修复（TC-0805
// 确证）：Runtime 口径 root=ProjectRoot、stop=父目录下，项目根的
// .claude/CLAUDE.md 与 CLAUDE.local.md 必须进入 system prompt；父目录的
// .claude/CLAUDE.md 不并入（官方语义祖先层只拼 CLAUDE.md）。缺陷期落点被
// stop 带偏到父目录，这两层静默丢失。
func TestSystemPromptIncludesProjectRootClaudeLayers(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Dir(root)
	if err := os.MkdirAll(filepath.Join(root, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(parent, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile := func(p, c string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(c), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(filepath.Join(root, ".claude", "CLAUDE.md"), "dot-claude-rules")
	writeFile(filepath.Join(root, "CLAUDE.local.md"), "local-rules")
	writeFile(filepath.Join(parent, ".claude", "CLAUDE.md"), "parent-dot-claude-rules")

	rt, err := New(context.Background(), Options{
		ProjectRoot:         root,
		Model:               staticModel{content: "ok"},
		EnabledBuiltinTools: []string{},
		RulesEnabled:        boolPtr(false),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	prompt := rt.GetSystemPrompt()
	for _, want := range []string{"dot-claude-rules", "local-rules"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("system prompt missing %q", want)
		}
	}
	if strings.Contains(prompt, "parent-dot-claude-rules") {
		t.Fatal("parent .claude/CLAUDE.md must not be merged (ancestor dirs only contribute CLAUDE.md)")
	}
}

// TestReloadAgentsMDRefreshesClaudeMdFamily 守住重载链路：ReloadAgentsMD 后
// 家族内容变更反映到 system prompt。
func TestReloadAgentsMDRefreshesClaudeMdFamily(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "CLAUDE.md")
	if err := os.WriteFile(path, []byte("claude-v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	rt, err := New(context.Background(), Options{
		ProjectRoot:         root,
		Model:               staticModel{content: "ok"},
		EnabledBuiltinTools: []string{},
		RulesEnabled:        boolPtr(false),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	if !strings.Contains(rt.GetSystemPrompt(), "claude-v1") {
		t.Fatal("initial prompt missing claude-v1")
	}
	if err := os.WriteFile(path, []byte("claude-v2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := rt.ReloadAgentsMD(); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if !strings.Contains(rt.GetSystemPrompt(), "claude-v2") {
		t.Fatal("reloaded prompt missing claude-v2")
	}
}

// TestReadToolLazyLoadsSubdirectoryClaudeMd 守住验收②的子目录懒加载半边：
// read 工具读子目录文件时，若该子目录（到项目根之间）存在启动期未注入的
// CLAUDE.md，输出尾部附带其内容。
func TestReadToolLazyLoadsSubdirectoryClaudeMd(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "CLAUDE.md"), []byte("sub-lazy-rules"), 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(sub, "code.txt")
	if err := os.WriteFile(target, []byte("line1\nline2"), 0o600); err != nil {
		t.Fatal(err)
	}

	read := toolbuiltin.NewReadToolWithRoot(root)
	read.SetLazyClaudeMD(lazyClaudeMDResolver(root))
	res, err := read.Execute(context.Background(), map[string]interface{}{"file_path": target})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(res.Output, "line1") || !strings.Contains(res.Output, "sub-lazy-rules") {
		t.Fatalf("lazy CLAUDE.md not appended: %q", res.Output)
	}

	// 同目录无 CLAUDE.md 时不附加。
	plain := filepath.Join(root, "plain.txt")
	if err := os.WriteFile(plain, []byte("plain"), 0o600); err != nil {
		t.Fatal(err)
	}
	res2, err := read.Execute(context.Background(), map[string]interface{}{"file_path": plain})
	if err != nil {
		t.Fatalf("execute plain: %v", err)
	}
	if strings.Contains(res2.Output, "sub-lazy-rules") {
		t.Fatalf("lazy CLAUDE.md leaked into unrelated read: %q", res2.Output)
	}

	// 子目录链上最近的 CLAUDE.md 是项目根自身时（子目录无文件）：根级内容已
	// 由启动期家族注入 system prompt，懒加载不得重复注入（审查问题1回归）。
	res3, err := read.Execute(context.Background(), map[string]interface{}{"file_path": plain})
	if err != nil {
		t.Fatalf("execute plain with root md: %v", err)
	}
	if strings.Contains(res3.Output, "system-reminder") {
		t.Fatalf("root-level CLAUDE.md re-injected via lazy hook: %q", res3.Output)
	}
}
