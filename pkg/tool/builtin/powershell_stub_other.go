//go:build !windows

package toolbuiltin

// fileIsExecutablePlaceholder 非 Windows 恒为 false（票 16：reparse point
// 是 Windows 概念，非 Windows 候选校验行为不变）。
func fileIsExecutablePlaceholder(path string, size int64) bool {
	return false
}
