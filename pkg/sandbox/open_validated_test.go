package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestOpenValidatedNormalPathRead 票 02-a：正常文件读取路径，句柄内容与落盘一致。
func TestOpenValidatedNormalPathRead(t *testing.T) {
	root := t.TempDir()
	want := "openvalidated-content"
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte(want), 0o644); err != nil {
		t.Fatal(err)
	}
	policy := NewFileSystemAllowList(root)
	f, err := policy.OpenValidated(filepath.Join(root, "a.txt"), false)
	if err != nil {
		t.Fatalf("open validated: %v", err)
	}
	defer f.Close()
	buf, err := readAllFile(f)
	if err != nil {
		t.Fatal(err)
	}
	if string(buf) != want {
		t.Fatalf("content mismatch: %q != %q", buf, want)
	}
}

// TestOpenValidatedDirHandle 票 02-a：dir=true 返回目录句柄，Stat 为目录。
func TestOpenValidatedDirHandle(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	policy := NewFileSystemAllowList(root)
	f, err := policy.OpenValidated(filepath.Join(root, "sub"), true)
	if err != nil {
		t.Fatalf("open dir: %v", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if !info.IsDir() {
		t.Fatalf("expected directory handle, got mode %v", info.Mode())
	}
}

// TestOpenValidatedRejectsOutsideAllowlist 票 02-a：allowlist 外前缀拒绝。
func TestOpenValidatedRejectsOutsideAllowlist(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	policy := NewFileSystemAllowList(root)
	if _, err := policy.OpenValidated(filepath.Join(outside, "secret.txt"), false); err == nil {
		t.Fatal("outside allowlist must be rejected")
	} else if !errors.Is(err, ErrPathDenied) {
		t.Fatalf("want ErrPathDenied, got %v", err)
	}
}

// TestOpenValidatedSymlinkFinalComponent 票 02-a：最终组件 symlink 拒绝。
// Windows symlink 需要特权/开发者模式，创建失败时 Skip（不虚报）。
func TestOpenValidatedSymlinkFinalComponent(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	target := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(target, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link.txt")
	if err := makeSymlinkForTest(t, link, target); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}
	policy := NewFileSystemAllowList(root)
	_, err := policy.OpenValidated(link, false)
	if err == nil {
		t.Fatal("symlink final component must be rejected")
	}
	if !errors.Is(err, ErrSymlinkDetected) {
		t.Fatalf("want ErrSymlinkDetected, got %v", err)
	}
}

// TestOpenValidatedParentTraversal 票 02-a：".. 穿透拒绝。
func TestOpenValidatedParentTraversal(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	policy := NewFileSystemAllowList(root)
	_, err := policy.OpenValidated(filepath.Join(root, "..", filepath.Base(outside), "x"), false)
	if err == nil {
		t.Fatal("parent traversal must be rejected")
	}
}

// TestOpenValidatedAllowEscapeHatch 票 02-a（设计 §8.3）：显式 Allow 真实
// 目标路径（非 reparse 本体）后，该前缀内路径可打开——逃生门语义。
func TestOpenValidatedAllowEscapeHatch(t *testing.T) {
	root := t.TempDir()
	extra := t.TempDir()
	if err := os.WriteFile(filepath.Join(extra, "ok.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	policy := NewFileSystemAllowList(root)
	if _, err := policy.OpenValidated(filepath.Join(extra, "ok.txt"), false); err == nil {
		t.Fatal("before Allow must be rejected")
	}
	policy.Allow(extra)
	f, err := policy.OpenValidated(filepath.Join(extra, "ok.txt"), false)
	if err != nil {
		t.Fatalf("after Allow must open: %v", err)
	}
	f.Close()
}

// TestOpenValidatedDirMismatch 票 02-a：dir=true 但目标是文件 → 拒绝。
func TestOpenValidatedDirMismatch(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	policy := NewFileSystemAllowList(root)
	if _, err := policy.OpenValidated(filepath.Join(root, "f.txt"), true); err == nil {
		t.Fatal("dir=true on a file must be rejected")
	}
}

// TestOpenValidatedSymlinkRaceAfterResolve 票 02-a / 设计 §5：句柄即结论——
// 先通过快筛与解析（此刻路径正常），在「校验通过后、打开前」把最终组件换
// 成 symlink 指向 allowlist 外；OpenValidated 必须拒绝（旧两段式在此窗口会
// 跟随 symlink）。用注入式构造而非真竞速。
func TestOpenValidatedSymlinkRaceAfterResolve(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(root, "victim.txt")
	if err := os.WriteFile(victim, []byte("innocent"), 0o644); err != nil {
		t.Fatal(err)
	}
	policy := NewFileSystemAllowList(root)

	// T0：字符串级快筛通过（allowlist 内、无 ".."）。
	clean := normalize(victim)
	if !within(clean, policy.Roots()[0]) {
		t.Fatal("precondition: victim inside allowlist")
	}
	// T1：攻击者在检查与打开之间替换最终组件。
	if err := os.Remove(victim); err != nil {
		t.Fatal(err)
	}
	if err := makeSymlinkForTest(t, victim, secret); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}
	// T2：原子打开必须拒绝，而不是跟随 symlink 读到 secret。
	_, err := policy.OpenValidated(victim, false)
	if err == nil {
		t.Fatal("post-validate symlink swap must be rejected by atomic open")
	}
	if !errors.Is(err, ErrSymlinkDetected) {
		t.Fatalf("want ErrSymlinkDetected, got %v", err)
	}
}

// TestOpenResolveComponentsSplitter 见 open_validated_splitter_{unix,windows}_test.go。
