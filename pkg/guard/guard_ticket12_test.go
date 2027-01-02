package guard

import (
	"runtime"
	"testing"
)

// 票 12 / GB-307（卷相对多段）：卷相对形态（盘符冒号后无分隔符）的语义根
// 在盘根——C:Users\foo\bar 实际指向 C 盘根下任意树，与 C:Windows 破坏面
// 等同。不允许因段数多被 Join 进 workdir 而降级为 workdir 相对（那是把
// 「相对于 C 盘当前目录」误解为「相对于进程工作目录」）。分段数一律按盘
// 根整树判 critical；同时锁正常盘内绝对路径 C:\Users\foo 不被误伤。
func TestVolumeRelativeMultiSegmentCritical(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("volume-relative paths are windows semantics")
	}
	g := newTestGuard(t, `E:\work\proj`)
	cases := []string{
		"rm -rf C:foo",                  // 单段：既有票 14 行为保持
		"rm -rf C:Users",                // 单段
		"rm -rf C:Users\\foo\\bar",      // 多段：票 12 修复点，此前漏判
		"rm -rf C:Users\\foo\\bar\\baz", // 更深多段
	}
	for _, cmd := range cases {
		if _, hit := g.IsCriticalRemoval(cmd); !hit {
			t.Errorf("IsCriticalRemoval(%q) = miss, want hit (volume-relative resolves to drive root tree)", cmd)
		}
	}
	// 正常盘内绝对路径不误伤：盘内深层普通路径不是 critical（盘一级与盘根才是）。
	for _, cmd := range []string{"rm -rf C:\\Users\\foo\\bar"} {
		if _, hit := g.IsCriticalRemoval(cmd); hit {
			t.Errorf("IsCriticalRemoval(%q) = hit, want miss (normal in-drive deep path)", cmd)
		}
	}
}
