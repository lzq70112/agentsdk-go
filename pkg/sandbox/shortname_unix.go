//go:build !windows

package sandbox

// expandShortNamesWindows 非 Windows 无 8.3 短名形态，原样返回（票 14 stub，
// 与 guard 侧 ErrShortPathUnsupported 语义一致——sandbox 侧 normalize 对
// 不支持的短名折叠静默跳过，由后续 allowlist 判定兜底）。
func expandShortNamesWindows(path string) string {
	return path
}
