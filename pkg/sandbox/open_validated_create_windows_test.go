//go:build windows

package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// TestOpenValidatedCreateSymlinkParent 票 02-b：父段是 junction（Windows 免
// 特权）时创建拒绝——路径级 Create 跟随 junction 的逃逸面被封死。junction
// helper 在 open_validated_helpers_windows_test.go（windows 构建专属）。
func TestOpenValidatedCreateSymlinkParent(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("junction only on windows")
	}
	root := t.TempDir()
	outside := t.TempDir()
	junction := filepath.Join(root, "jump")
	if out, err := mklinkJunction(junction, outside); err != nil {
		t.Skipf("junction unavailable: %v: %s", err, out)
	}
	defer os.Remove(junction)
	policy := NewFileSystemAllowList(root)
	_, err := policy.OpenValidatedCreate(filepath.Join(junction, "esc.txt"), true)
	if err == nil {
		t.Fatal("create under junction parent must be rejected")
	}
	if !errors.Is(err, ErrSymlinkDetected) {
		t.Fatalf("want ErrSymlinkDetected, got %v", err)
	}
}

// TestOpenValidatedJunctionParentWindows 票 02-a：目录 junction 中段（Windows

// TestOpenValidatedJunctionParentWindows 票 02-a：目录 junction 中段（Windows
// Lstat ModeSymlink 盲区面）必须拒绝。junction 无需特权（Windows 构建专属）。
func TestOpenValidatedJunctionParentWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("windows-only")
	}
	root := t.TempDir()
	outside := t.TempDir()
	junction := filepath.Join(root, "jump")
	if out, err := mklinkJunction(junction, outside); err != nil {
		t.Skipf("junction creation unavailable: %v: %s", err, out)
	}
	defer os.Remove(junction)
	deep := filepath.Join(junction, "inner.txt")
	if err := os.WriteFile(deep, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	policy := NewFileSystemAllowList(root)
	_, err := policy.OpenValidated(deep, false)
	if err == nil {
		t.Fatal("junction parent must be rejected")
	}
	if !errors.Is(err, ErrSymlinkDetected) {
		t.Fatalf("want ErrSymlinkDetected, got %v", err)
	}
}
