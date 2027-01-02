//go:build windows

package tool

import (
	"os"
	"path/filepath"
)

// toolOutputBaseDir 返回工具输出落盘根目录：Windows 上 os.TempDir() 即
// %TEMP%（GetTempPath），不存在 /tmp 布局（票 26 / GAP #72 注释更正）。
// createToolOutputFileWithTimestamp 的 0o600 权限位在 Windows 无 ACL 对应：
// 仅映射到只读语义，不做 ACL 收紧；敏感目录保护由 %TEMP% 的用户目录隔离
// （%TEMP% 位于 %LOCALAPPDATA% 下，仅本用户可列）承担。
func toolOutputBaseDir() string {
	return filepath.Join(os.TempDir(), "agentsdk", "tool-output")
}
