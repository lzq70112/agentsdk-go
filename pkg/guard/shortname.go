package guard

import (
	"path/filepath"
	"strings"
)

// ErrShortPathUnsupported 非 Windows 平台的短名占位错误。
var ErrShortPathUnsupported = errStatic("short path unsupported on this platform")

type errStatic string

func (e errStatic) Error() string { return string(e) }

// shortPath 返回 path 的 Windows 8.3 短名形态（C:\USERS\FOO~1 之类），用于
// 比对 rm 目标里的短名拼写。非 Windows、路径不存在或卷未启用 8.3 短名时
// 返回空串（调用方跳过短名判定）。
func shortPath(path string) string {
	p := strings.TrimSpace(path)
	if p == "" {
		return ""
	}
	if runtime_windows() {
		if resolved, err := shortPathWindows(p); err == nil && strings.TrimSpace(resolved) != "" {
			return filepath.Clean(resolved)
		}
	}
	return ""
}
