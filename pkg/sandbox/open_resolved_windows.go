//go:build windows

package sandbox

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// openResolved 分派到 Windows 逐段 CreateFile/reparse 拒绝实现。
func openResolved(clean string, dir bool) (*os.File, error) {
	return openResolveWindows(clean, dir)
}

// openNoFollow 保留旧「检查即关」语义供 Resolve 兼容路径使用。
func openNoFollow(path string) error {
	attrs, err := windows.GetFileAttributes(windows.StringToUTF16Ptr(path))
	if err != nil {
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
			return nil
		}
		return fmt.Errorf("sandbox: win32 attributes failed for %s: %w", path, err)
	}
	if attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return fmt.Errorf("sandbox: symlink rejected %s (reparse point): %w", path, ErrSymlinkDetected)
	}
	return nil
}

// openResolvedCreate 分派到 Windows 写侧实现（票 02-b）。
func openResolvedCreate(clean string, create bool) (*os.File, error) {
	return openResolvedCreateWindows(clean, create)
}
