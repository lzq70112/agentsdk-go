//go:build windows

package sandbox

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"unsafe"
)

// getShortPath 经 GetShortPathNameW 取 8.3 短名形态；卷未启用 8.3 或路径
// 不存在时返回空串（调用方按既有 SKIP 口径豁免，8.3 真卷补验属「未纳入本批」）。
func getShortPath(t *testing.T, path string) string {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		return ""
	}
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	proc := kernel32.NewProc("GetShortPathNameW")
	ptr, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return ""
	}
	n, _, _ := proc.Call(uintptr(unsafe.Pointer(ptr)), 0, 0)
	if n == 0 {
		return ""
	}
	buf := make([]uint16, n)
	ptr, err = syscall.UTF16PtrFromString(path)
	if err != nil {
		return ""
	}
	proc.Call(uintptr(unsafe.Pointer(ptr)), uintptr(unsafe.Pointer(&buf[0])), n)
	return syscall.UTF16ToString(buf)
}

// TestNormalizeShortNameEquivalence（票 14）：意图锁「allowlist 边界判定对
// 短名/长名等价——短名不得成为绕过或误拒通道」。有 8.3 卷环境则实测
// PROGRA~1 形态；无环境按既有 SKIP 口径豁免。
func TestNormalizeShortNameEquivalence(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("windows-only")
	}
	root := t.TempDir()
	longRoot := filepath.Clean(root)
	shortRoot := getShortPath(t, longRoot)
	if shortRoot == "" || filepath.Clean(shortRoot) == longRoot {
		t.Skip("8.3 short names not enabled on this volume")
	}
	if !strings.Contains(shortRoot, "~") {
		t.Skipf("short path %q has no 8.3 segment", shortRoot)
	}

	// ① normalize 短名折叠为长名：与长名 normalize 结果一致。
	if got := normalize(shortRoot); got != normalize(longRoot) {
		t.Fatalf("normalize(short)=%q want %q", got, normalize(longRoot))
	}

	// ② 边界内短名不得误拒：allowlist 以长名注册，短名路径 Validate 通过。
	policy := NewFileSystemAllowList(longRoot)
	if err := policy.Validate(shortRoot); err != nil {
		t.Fatalf("short-name path inside allowlist must validate, got %v", err)
	}
	sub := filepath.Join(longRoot, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}
	if err := policy.Validate(filepath.Join(shortRoot, "sub")); err != nil {
		t.Fatalf("short-name subpath inside allowlist must validate, got %v", err)
	}

	// ③ 边界外短名不得绕过：allowlist 外目录的短名形态必须被拒。
	outside := t.TempDir()
	shortOutside := getShortPath(t, outside)
	if shortOutside != "" && filepath.Clean(shortOutside) != outside {
		err := policy.Validate(shortOutside)
		if err == nil {
			t.Fatalf("short-name path outside allowlist must be rejected (%q)", shortOutside)
		}
	}
}
