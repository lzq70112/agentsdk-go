package shellmatch

import (
	"runtime"
	"strings"
)

// windowsGOOS 由测试注入覆盖（生产恒 runtime.GOOS）。
var windowsGOOS = func() string { return runtime.GOOS }

// foldingEnabled 报告当前平台是否需要折叠（Windows 下 / 与 \ 等价、
// 路径大小写不敏感）。按运行平台判定，进程内一致。
func foldingEnabled() bool {
	return windowsGOOS() == "windows"
}

// Fold 折叠命令文本用于匹配：仅 Windows 生效（斜杠等价 + 小写），
// 其他平台恒等返回。
func Fold(s string) string {
	if !foldingEnabled() {
		return s
	}
	s = strings.ReplaceAll(s, "\\", "/")
	return strings.ToLower(s)
}

// WindowsFold 无条件折叠（显式场景与测试用）。
func WindowsFold(s string) string {
	s = strings.ReplaceAll(s, "\\", "/")
	return strings.ToLower(s)
}
