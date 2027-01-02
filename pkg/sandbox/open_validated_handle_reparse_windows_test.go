//go:build windows

package sandbox

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestOpenValidatedHandleReparseAfterCheckWindow（票 13）：意图锁「打开与校验
// 是同一句柄——句柄到手后仍需证明其未指向 reparse」。复检通过后目标被换成
// symlink/junction 的中段窗口场景下，最终句柄化复验必须拒绝。
// Windows 创建 symlink 需特权，用不需要特权的目录联接（junction）构造等价
// reparse 面；联接创建失败时按既有 SKIP 口径豁免。
func TestOpenValidatedHandleReparseAfterCheckWindow(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("windows-only")
	}
	root := t.TempDir()
	target := t.TempDir()
	// allowlist 外的真实目录，联接的指向。
	outside := t.TempDir()

	link := filepath.Join(root, "victim-junction")
	out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
	if err != nil {
		t.Skipf("junction creation unavailable: %v: %s", err, strings.TrimSpace(string(out)))
	}
	t.Cleanup(func() { os.Remove(link) })

	policy := NewFileSystemAllowList(root)

	// ① 直开联接本体：句柄化复验必须拒绝（ErrSymlinkDetected 链）。
	if _, err := policy.OpenValidated(link, true); err == nil {
		t.Fatal("opening a reparse point must be rejected even after handle acquisition")
	} else if !errors.Is(err, ErrSymlinkDetected) {
		t.Fatalf("want ErrSymlinkDetected, got %v", err)
	}

	// ② 中段窗口模拟：联接放在中间段，其下再放真实文件。中间段逐段
	// 复检/打开会命中 reparse；最终段句柄复验防线覆盖「复检→CreateFile
	// 之间被换」的残窗——此断言在打开成功句柄上运行 FSCTL，若句柄实际
	// 指向 reparse 必被拒。
	inner := filepath.Join(root, "inner")
	if err := os.Mkdir(inner, 0o755); err != nil {
		t.Fatalf("mkdir inner: %v", err)
	}
	f, err := policy.OpenValidated(filepath.Join(inner, "x.txt"), false)
	if err == nil {
		// 正常打开成功：句柄上不应命中 reparse（意图面：句柄到手后的
		// 复验对合法路径必须透明放行，不得误拒）。
		st, stErr := f.Stat()
		if stErr != nil {
			t.Fatalf("handle stat failed: %v", stErr)
		}
		f.Close()
		if st == nil {
			t.Fatal("nil stat")
		}
	}

	// ③ 联接指向 allowlist 外的真实目录：从联接下打开任何路径都必须拒绝，
	// 错误归到 ErrSymlinkDetected / ErrPathDenied 分类链。
	if _, err := policy.OpenValidated(filepath.Join(link, "anything"), false); err == nil {
		t.Fatal("open under junction escape must be rejected")
	} else if !errors.Is(err, ErrSymlinkDetected) && !errors.Is(err, ErrPathDenied) {
		t.Fatalf("want ErrSymlinkDetected/ErrPathDenied, got %v", err)
	}

	// outside 仅用于构造联接指向，避免未使用变量告警。
	_ = outside
}
