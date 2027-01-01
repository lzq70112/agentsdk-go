//go:build !windows

package sandbox

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// openResolveUnix 逐组件 openat(O_NOFOLLOW|O_DIRECTORY) 下钻，最终在原子
// 打开语义下返回绑定真实 inode 的句柄（票 02-a / GB-102 阶段 2 第一步）。
// 任一段是 symlink（ELOOP）或缺失/非目录即拒绝，不回退。openat2 不可移植，
// openat + O_NOFOLLOW 逐段挡死 symlink 穿透即为最终防线（设计 §2.2）。
func openResolveUnix(clean string, dir bool) (*os.File, error) {
	parts := splitComponentsUnix(clean)
	if len(parts) == 0 {
		// clean 本身是根 "/"：直接打开根目录句柄。
		fd, err := unix.Openat(unix.AT_FDCWD, "/", syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_DIRECTORY, 0)
		if err != nil {
			return nil, fmt.Errorf("sandbox: open root failed: %w", err)
		}
		return os.NewFile(uintptr(fd), "/"), nil
	}

	parentFd := -1
	defer func() {
		if parentFd != -1 {
			syscall.Close(parentFd)
		}
	}()

	// 下钻起点：根目录句柄（AT_FDCWD 打开 "/"，进程 cwd 不参与）。
	fd, err := unix.Openat(unix.AT_FDCWD, "/", syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, fmt.Errorf("sandbox: open root failed: %w", err)
	}
	parentFd = fd

	last := len(parts) - 1
	for i, part := range parts {
		isLast := i == last
		childFd, err := unixOpenat(parentFd, part, isLast, dir)
		if err != nil {
			return nil, err
		}
		syscall.Close(parentFd)
		parentFd = -1
		if isLast {
			name := "/" + strings.Join(parts, "/")
			return os.NewFile(uintptr(childFd), name), nil
		}
		parentFd = childFd
	}
	// 不可达：parts 非空时循环必然 return。
	return nil, fmt.Errorf("sandbox: unreachable openat walk for %s", clean)
}

func splitComponentsUnix(clean string) []string {
	trimmed := strings.TrimPrefix(clean, "/")
	if trimmed == "" {
		return nil
	}
	parts := strings.Split(trimmed, "/")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			// "." 与 ".." 理论上已被 normalize/快筛清理；".." 兜底拒绝。
			if part == ".." {
				return nil
			}
			continue
		}
		out = append(out, part)
	}
	return out
}

// unixOpenat 在父目录句柄上打开下一个组件；非最终段或 dir=true 要求目录
// （O_DIRECTORY），最终文件组件加 O_NOFOLLOW（O_DIRECTORY 本身不跟随
// symlink，显式声明语义）。
func unixOpenat(parentFd int, name string, isLast, dir bool) (int, error) {
	flags := syscall.O_RDONLY | syscall.O_CLOEXEC | syscall.O_NOFOLLOW | syscall.O_DIRECTORY
	if isLast && !dir {
		flags &^= syscall.O_DIRECTORY
	}
	fd, err := unix.Openat(parentFd, name, flags, 0)
	if err != nil {
		switch {
		case errors.Is(err, syscall.ELOOP):
			return -1, fmt.Errorf("sandbox: symlink rejected at component %q: %w", name, ErrSymlinkDetected)
		case errors.Is(err, syscall.ENOTDIR), errors.Is(err, syscall.ENOENT):
			return -1, fmt.Errorf("sandbox: path component %q missing or not a directory: %w", name, ErrPathDenied)
		default:
			return -1, fmt.Errorf("sandbox: openat failed for %q: %w", name, err)
		}
	}
	return fd, nil
}

// openResolvedCreateUnix 写侧实现（票 02-b）：父目录逐段 openat 下钻（同
// openResolveUnix 的中段语义），最终组件按 create 语义打开：
//   - create=true：openat(O_WRONLY|O_CREAT|O_EXCL|O_NOFOLLOW) 排他创建，
//     杜绝路径级 Create 跟随 symlink（设计 §2.2.4）；已存在报 EEXIST。
//   - create=false：openat(O_WRONLY|O_NOFOLLOW) 打开既有文件（覆盖写）。
func openResolvedCreateUnix(clean string, create bool) (*os.File, error) {
	parts := splitComponentsUnix(clean)
	if len(parts) == 0 {
		return nil, fmt.Errorf("sandbox: cannot create root %s: %w", clean, ErrPathDenied)
	}
	runAfterValidateHook(clean)

	fd, err := unix.Openat(unix.AT_FDCWD, "/", syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, fmt.Errorf("sandbox: open root failed: %w", err)
	}
	parentFd := fd
	defer func() {
		if parentFd != -1 {
			syscall.Close(parentFd)
		}
	}()

	last := len(parts) - 1
	for i, part := range parts {
		isLast := i == last
		if !isLast {
			childFd, err := unixOpenat(parentFd, part, false, true)
			if err != nil {
				return nil, err
			}
			syscall.Close(parentFd)
			parentFd = childFd
			continue
		}
		flags := syscall.O_WRONLY | syscall.O_CLOEXEC | syscall.O_NOFOLLOW
		if create {
			flags |= syscall.O_CREAT | syscall.O_EXCL
		}
		childFd, err := unix.Openat(parentFd, part, flags, 0o666)
		if err != nil {
			switch {
			case errors.Is(err, syscall.ELOOP):
				return nil, fmt.Errorf("sandbox: symlink rejected at component %q: %w", part, ErrSymlinkDetected)
			case errors.Is(err, syscall.ENOENT):
				return nil, fmt.Errorf("sandbox: path component %q missing: %w", part, ErrPathDenied)
			case errors.Is(err, syscall.EEXIST):
				return nil, fmt.Errorf("sandbox: create target %q already exists: %w", part, ErrPathDenied)
			default:
				return nil, fmt.Errorf("sandbox: openat create failed for %q: %w", part, err)
			}
		}
		name := "/" + strings.Join(parts, "/")
		return os.NewFile(uintptr(childFd), name), nil
	}
	return nil, fmt.Errorf("sandbox: unreachable create walk for %s", clean)
}
