//go:build !windows

package sandbox

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// openResolved 分派到 Unix 逐段 openat 下钻实现。
func openResolved(clean string, dir bool) (*os.File, error) {
	return openResolveUnix(clean, dir)
}

// openNoFollow 保留旧「检查即关」语义供 Resolve 兼容路径使用。
func openNoFollow(path string) error {
	fd, err := unix.Openat(unix.AT_FDCWD, path, syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return fmt.Errorf("sandbox: symlink loop detected %s", path)
		}
		if errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.EISDIR) {
			return nil
		}
		return fmt.Errorf("sandbox: O_NOFOLLOW open failed for %s: %w", path, err)
	}
	syscall.Close(fd)
	return nil
}

// openResolvedCreate 分派到 Unix 写侧实现（票 02-b）。
func openResolvedCreate(clean string, create bool) (*os.File, error) {
	return openResolvedCreateUnix(clean, create)
}
