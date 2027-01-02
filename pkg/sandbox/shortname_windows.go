//go:build windows

package sandbox

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// expandShortNamesWindows（票 14）：allowlist 前缀比对前把路径各段的 8.3 短名
// 形态（PROGRA~1 等）折叠为长名，使短名与长名在 allowlist 判定上等价——短名
// 不得成为绕过（边界外短名误放行）或误拒（边界内短名不匹配前缀）通道。
// 逐段 GetShortPathName 探测：短名只可能出现在末段或整串，这里对整串做
// GetLongPathName 展开（展开后即全长名），展开失败时按原样返回（调用方按
// 原路径继续判定，fail-open 到既有 normalize 语义——不存在的路径本就无法
// 展开，由后续校验报错）。
func expandShortNamesWindows(path string) string {
	p := strings.TrimSpace(path)
	if p == "" {
		return path
	}
	// 先试 GetShortPathName 探测短名形态：短名形态下返回值与输入不同。
	// 更直接的路径：GetLongPathName 对短名输入直接返回长名展开。
	longPtr, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return path
	}
	n, _ := windows.GetLongPathName(longPtr, nil, 0)
	if n == 0 {
		// 路径不存在或无短名需要展开：按原样返回。
		return path
	}
	buf := make([]uint16, n)
	if _, err := windows.GetLongPathName(longPtr, &buf[0], uint32(len(buf))); err != nil {
		return path
	}
	long := windows.UTF16ToString(buf)
	if long == "" {
		return path
	}
	if _, err := os.Stat(long); err != nil {
		return path
	}
	return filepath.Clean(long)
}
