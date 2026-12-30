package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestPathResolverWindowsJunctionEscape 票 06 验收④：Windows 上 symlink 逃逸
// 路径必须被 path_resolver 拦截。Windows 创建符号链接需要管理员/开发者模式
// 特权，目录联接（junction）不需要——本机可复现的等价逃逸面，用 mklink /J
// 构造后断言 Validate/Resolve 拒绝（Lstat 将 junction 报告为 symlink）。
// 联接创建失败（老系统）时跳过，不算通过也不算失败。
func TestPathResolverWindowsJunctionEscape(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("windows-only regression")
	}
	root := t.TempDir()
	target := t.TempDir()

	link := filepath.Join(root, "escape-junction")
	out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
	if err != nil {
		t.Skipf("junction creation unavailable: %v: %s", err, strings.TrimSpace(string(out)))
	}
	defer os.Remove(link)

	policy := NewFileSystemAllowList(root)
	err = policy.Validate(link)
	if err == nil {
		t.Fatal("junction escape path must be rejected by policy")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "symlink") {
		t.Fatalf("expected symlink rejection, got %v", err)
	}

	resolver := NewPathResolver()
	if _, err := resolver.Resolve(link); err == nil {
		t.Fatal("junction escape path must be rejected by path resolver")
	}
}
