//go:build windows

package toolbuiltin

import "syscall"

// fileIsExecutablePlaceholder 判定候选是否为不可执行的占位文件（票 16）：
// MSIX AppExecutionAlias stub 是 0 字节 reparse 点，Stat 能成功但执行必败
// ——「能 Stat 到」不等于「能执行」。0 字节或带 REPARSE_POINT 属性即占位。
func fileIsExecutablePlaceholder(path string, size int64) bool {
	if size == 0 {
		return true
	}
	attrs, err := syscall.GetFileAttributes(syscall.StringToUTF16Ptr(path))
	if err != nil {
		return true
	}
	return attrs&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0
}
