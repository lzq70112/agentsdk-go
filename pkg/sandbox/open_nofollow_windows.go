//go:build windows

package sandbox

import (
	"errors"
	"fmt"

	"golang.org/x/sys/windows"
)

// openNoFollow 是 Windows 侧 O_NOFOLLOW 缺口的补面（票 06 验收④）：目录
// 联接（junction）在 Go 的 os.Lstat 下不带 os.ModeSymlink 位（reparse point
// 以 ModeIrregular 呈现），PathResolver 逐段的 ModeSymlink 检查拦不住它。
// 这里对每个路径段调 CreateFileFILE_FLAG_OPEN_REPARSE_POINT 拿属性，命中
// reparse point（含 junction 与符号链接）即拒绝，语义与 Unix O_NOFOLLOW 对齐。
func openNoFollow(path string) error {
	attrs, err := windows.GetFileAttributes(windows.StringToUTF16Ptr(path))
	if err != nil {
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
			return nil
		}
		return fmt.Errorf("sandbox: win32 attributes failed for %s: %w", path, err)
	}
	if attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return fmt.Errorf("sandbox: symlink rejected %s (reparse point)", path)
	}
	return nil
}
