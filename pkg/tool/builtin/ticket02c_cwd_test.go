package toolbuiltin

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
)

// TestBashEnsureDirectoryHandleBased 票 02-c：cwd 段经 OpenValidated(dir=true)
// 原子打开——allowlist 内正常目录放行（行为不变），句柄面生效。
func TestBashEnsureDirectoryHandleBased(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	bt := NewBashToolWithRoot(root)
	bt.SetWriteGuard(sandbox.NewFileSystemAllowList(root))
	bt.policy = sandbox.NewFileSystemAllowList(root)
	dir, err := bt.resolveWorkdir(map[string]interface{}{"workdir": "sub"})
	if err != nil {
		t.Fatalf("resolveWorkdir: %v", err)
	}
	if dir != sub {
		t.Fatalf("want %q got %q", sub, dir)
	}
}

// TestBashEnsureDirectoryRejectsOutside 票 02-c：allowlist 外 cwd 拒绝（回归）。
func TestBashEnsureDirectoryRejectsOutside(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	bt := NewBashToolWithRoot(root)
	bt.SetWriteGuard(sandbox.NewFileSystemAllowList(root))
	bt.policy = sandbox.NewFileSystemAllowList(root)
	_, err := bt.resolveWorkdir(map[string]interface{}{"workdir": outside})
	if !errors.Is(err, sandbox.ErrPathDenied) {
		t.Fatalf("want ErrPathDenied, got %v", err)
	}
}

// TestBashClaudeEnvFileHandleBased 票 02-c：env file 读取经 OpenValidated
// 句柄——allowlist 内正常注入；allowlist 外按既有口径静默跳过（尽力而为）。
func TestBashClaudeEnvFileHandleBased(t *testing.T) {
	root := t.TempDir()
	envFile := filepath.Join(root, "claude.env")
	if err := os.WriteFile(envFile, []byte("# c\nKEY=v\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	policy := sandbox.NewFileSystemAllowList(root)
	env := []string{"CLAUDE_ENV_FILE=" + envFile}
	entries := bashClaudeEnvFileEntries(env, policy)
	if len(entries) != 1 || entries[0] != "KEY=v" {
		t.Fatalf("entries mismatch: %v", entries)
	}

	// allowlist 外 env file：句柄面拒绝 → 静默跳过（不注入、不报错）。
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "evil.env")
	if err := os.WriteFile(outsideFile, []byte("EVIL=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	entries = bashClaudeEnvFileEntries([]string{"CLAUDE_ENV_FILE=" + outsideFile}, policy)
	if len(entries) != 0 {
		t.Fatalf("outside env file must be silently skipped, got %v", entries)
	}
}
