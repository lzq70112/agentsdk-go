//go:build windows

package toolbuiltin

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
)

// mklinkJunctionForCwdTest 用 cmd mklink /J 建目录联接（无需特权）。
func mklinkJunctionForCwdTest(link, target string) (string, error) {
	out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// TestBashEnsureDirectoryRejectsJunction 票 02-c：cwd 段是目录 junction
// （Windows 免特权，Lstat ModeSymlink 盲区面）时句柄面拒绝——旧 Validate+
// Stat 两段式在此窗口可穿透。
func TestBashEnsureDirectoryRejectsJunction(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	junction := filepath.Join(root, "jump")
	if out, err := mklinkJunctionForCwdTest(junction, outside); err != nil {
		t.Skipf("junction unavailable: %v: %s", err, out)
	}
	defer os.Remove(junction)
	bt := NewBashToolWithRoot(root)
	bt.SetWriteGuard(sandbox.NewFileSystemAllowList(root))
	bt.policy = sandbox.NewFileSystemAllowList(root)
	_, err := bt.resolveWorkdir(map[string]interface{}{"workdir": "jump"})
	if err == nil {
		t.Fatal("junction cwd must be rejected")
	}
	if !errors.Is(err, sandbox.ErrSymlinkDetected) {
		t.Fatalf("want ErrSymlinkDetected, got %v", err)
	}
}

// TestPowerShellResolveWorkdirHandleBased 票 02-c：powershell cwd 段同口径
// 句柄化——allowlist 内放行、junction 拒绝。
func TestPowerShellResolveWorkdirHandleBased(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	pt := NewPowerShellToolWithSandbox(root, sandbox.NewFileSystemAllowList(root))
	dir, err := pt.resolveWorkdir(map[string]interface{}{"workdir": "sub"})
	if err != nil {
		t.Fatalf("resolveWorkdir: %v", err)
	}
	if dir != sub {
		t.Fatalf("want %q got %q", sub, dir)
	}

	outside := t.TempDir()
	junction := filepath.Join(root, "jump")
	if out, err := mklinkJunctionForCwdTest(junction, outside); err != nil {
		t.Skipf("junction unavailable: %v: %s", err, out)
	}
	defer os.Remove(junction)
	if _, err := pt.resolveWorkdir(map[string]interface{}{"workdir": "jump"}); err == nil {
		t.Fatal("junction cwd must be rejected")
	} else if !errors.Is(err, sandbox.ErrSymlinkDetected) {
		t.Fatalf("want ErrSymlinkDetected, got %v", err)
	}
}

// TestBashWriteGuardHandlePolicyPath 票 02-c：write guard 的路径校验经
// OpenValidated(dir) 目录句柄逐段复检——junction 中段的写目标被拒（旧
// Validate 在 Lstat ModeSymlink 盲区可放行 junction 段）。
func TestBashWriteGuardHandlePolicyPath(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	junction := filepath.Join(root, "jump")
	if out, err := mklinkJunctionForCwdTest(junction, outside); err != nil {
		t.Skipf("junction unavailable: %v: %s", err, out)
	}
	defer os.Remove(junction)
	g := newBashWriteGuard(sandbox.NewFileSystemAllowList(root))
	target := filepath.Join(junction, "out.txt")
	if err := g.checkPath(target, root); err == nil {
		t.Fatal("write target under junction must be rejected")
	} else if !errors.Is(err, sandbox.ErrSymlinkDetected) {
		t.Fatalf("want ErrSymlinkDetected, got %v", err)
	}
	// 正常路径不受影响。
	if err := g.checkPath(filepath.Join(root, "ok.txt"), root); err != nil {
		t.Fatalf("normal write target rejected: %v", err)
	}
}

// TestBashCwdProbeHandlePolicyPath 票 02-c：cwd 探测回写判定经句柄面——
// 探测到 junction 路径时拒绝记入持久 cwd（cwd 不再切到 reparse 面）。
func TestBashCwdProbeHandlePolicyPath(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	junction := filepath.Join(root, "jump")
	if out, err := mklinkJunctionForCwdTest(junction, outside); err != nil {
		t.Skipf("junction unavailable: %v: %s", err, out)
	}
	defer os.Remove(junction)
	bt := NewBashToolWithRoot(root)
	bt.SetWriteGuard(sandbox.NewFileSystemAllowList(root))
	bt.policy = sandbox.NewFileSystemAllowList(root)
	cleaned, note := bt.updateSessionCwd(context.Background(), false,
		"out\n"+bashCwdProbeMarker+junction+"\n")
	if !strings.Contains(note, "denied by sandbox policy") {
		t.Fatalf("junction cwd must be denied, note=%q cleaned=%q", note, cleaned)
	}
	if _, ok := bt.cwdStore.get(""); ok {
		t.Fatal("denied cwd must not be recorded")
	}
}
