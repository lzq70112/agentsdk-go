package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// setHome 把 HOME/USERPROFILE 指向 dir（Windows 下 os.UserHomeDir 读
// USERPROFILE），返回恢复函数。
func setHome(t *testing.T, dir string) {
	t.Helper()
	oldHome, hadHome := os.LookupEnv("HOME")
	oldProfile, hadProfile := os.LookupEnv("USERPROFILE")
	os.Setenv("HOME", dir)
	os.Setenv("USERPROFILE", dir)
	t.Cleanup(func() {
		if hadHome {
			os.Setenv("HOME", oldHome)
		} else {
			os.Unsetenv("HOME")
		}
		if hadProfile {
			os.Setenv("USERPROFILE", oldProfile)
		} else {
			os.Unsetenv("USERPROFILE")
		}
	})
}

// TestDiscoverClaudeMdFamily 守住票 08 验收①：四层（managed/用户/项目/local）
// 与父目录逐级向上全部被发现，顺序符合官方语义——远者先拼（managed → 用户 →
// 最远祖先 → … → 项目根），local 最后（优先级最高）。层缺失时静默跳过。
func TestDiscoverClaudeMdFamily(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".claude", "CLAUDE.md"), []byte("user-level"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 父孙两级目录：父、孙各一份 CLAUDE.md，孙目录另有 CLAUDE.local.md。
	parent := t.TempDir()
	child := filepath.Join(parent, "sub", "deep")
	if err := os.MkdirAll(child, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, "CLAUDE.md"), []byte("parent"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(child, "CLAUDE.md"), []byte("child"), 0o600); err != nil {
		t.Fatal(err)
	}
	// local 层按官方语义落项目根。
	if err := os.WriteFile(filepath.Join(parent, "CLAUDE.local.md"), []byte("local"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Runtime 同口径：root=项目根（.claude/local 落点）、stop=父目录（祖先链
	// 上界，只并入父目录的 CLAUDE.md）。票 08 缺陷修复回归：root 与 stop 曾
	// 混用同一参数，落点被带偏到父目录，项目根两层静默丢失。
	files := DiscoverClaudeMdFamily(child, parent, filepath.Dir(parent))
	var paths []string
	for _, f := range files {
		paths = append(paths, filepath.ToSlash(f.Path))
	}
	joined := strings.Join(paths, "|")

	if !strings.Contains(joined, filepath.ToSlash(filepath.Join(home, ".claude", "CLAUDE.md"))) {
		t.Fatalf("user-level CLAUDE.md missing: %v", paths)
	}
	if !strings.Contains(joined, filepath.ToSlash(filepath.Join(parent, "CLAUDE.md"))) {
		t.Fatalf("parent CLAUDE.md missing: %v", paths)
	}
	if !strings.Contains(joined, filepath.ToSlash(filepath.Join(child, "CLAUDE.md"))) {
		t.Fatalf("child CLAUDE.md missing: %v", paths)
	}
	if !strings.Contains(joined, filepath.ToSlash(filepath.Join(parent, "CLAUDE.local.md"))) {
		t.Fatalf("CLAUDE.local.md missing: %v", paths)
	}

	// 顺序：用户级 < 父 < 子 < local（远者先拼）。
	idx := func(needle string) int {
		for i, p := range paths {
			if p == filepath.ToSlash(needle) {
				return i
			}
		}
		return -1
	}
	iUser := idx(filepath.Join(home, ".claude", "CLAUDE.md"))
	iParent := idx(filepath.Join(parent, "CLAUDE.md"))
	iChild := idx(filepath.Join(child, "CLAUDE.md"))
	iLocal := idx(filepath.Join(parent, "CLAUDE.local.md"))
	if !(iUser < iParent && iParent < iLocal && iChild < iLocal) {
		t.Fatalf("order mismatch user=%d parent=%d child=%d local=%d: %v", iUser, iParent, iChild, iLocal, paths)
	}
}

// TestLoadClaudeMdFamily 守住验收②③：家族拼接 + @import 展开 + 环检测 +
// 与既有 AGENTS.md 加载共存互不干扰。
func TestLoadClaudeMdFamily(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".claude", "CLAUDE.md"), []byte("user-rules"), 0o600); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	sub := filepath.Join(root, "pkg", "inner")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	// 根 CLAUDE.md 带 @import（复用 @include 语法）；子目录一份；根一份 local。
	if err := os.WriteFile(filepath.Join(root, "CLAUDE.md"), []byte("root-rules\n@docs/extra.md"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "docs", "extra.md"), []byte("imported-extra"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "CLAUDE.md"), []byte("sub-rules"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "CLAUDE.local.md"), []byte("local-rules"), 0o600); err != nil {
		t.Fatal(err)
	}

	content, err := LoadClaudeMdFamilyRooted(sub, root, filepath.Dir(root))
	if err != nil {
		t.Fatalf("load failed: %v", err)
	}
	for _, want := range []string{"user-rules", "root-rules", "imported-extra", "sub-rules", "local-rules"} {
		if !strings.Contains(content, want) {
			t.Fatalf("content missing %q:\n%s", want, content)
		}
	}
	if strings.Contains(content, "@docs/extra.md") {
		t.Fatalf("import directive not expanded:\n%s", content)
	}

	// 既有 AGENTS.md 加载不受影响：同目录放 AGENTS.md 仍可独立加载。
	if err := os.WriteFile(filepath.Join(sub, "AGENTS.md"), []byte("agents-side"), 0o600); err != nil {
		t.Fatal(err)
	}
	agents, err := LoadAgentsMD(sub, nil)
	if err != nil || agents != "agents-side" {
		t.Fatalf("LoadAgentsMD regression: %q err=%v", agents, err)
	}
}

// TestLoadClaudeMdFamilyImportCycle 守住验收③的环检测：自引用 import 沿用
// 既有 loader 的 visited 去重语义——环不重复展开、不无限递归（对齐
// agents_md.go 的 AGENTS.md 自引用测试口径）。
func TestLoadClaudeMdFamilyImportCycle(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)

	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "CLAUDE.md"), []byte("root\n@CLAUDE.md"), 0o600); err != nil {
		t.Fatal(err)
	}
	content, err := LoadClaudeMdFamily(root)
	if err != nil {
		t.Fatalf("cycle must not error: %v", err)
	}
	if got := strings.Count(content, "root"); got != 1 {
		t.Fatalf("cycle expanded recursively, count=%d: %q", got, content)
	}
}

// TestLoadClaudeMdFamilyEmpty 守住零开销路径：家族文件全缺失返回空串 nil。
func TestLoadClaudeMdFamilyEmpty(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	content, err := LoadClaudeMdFamily(t.TempDir())
	if err != nil || content != "" {
		t.Fatalf("expected empty nil, got %q err=%v", content, err)
	}
}
