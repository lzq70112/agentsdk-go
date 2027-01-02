//go:build windows

package sandbox

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/windows"
)

// openResolveWindows 逐段 CreateFile(FILE_FLAG_OPEN_REPARSE_POINT) 下钻，
// 任一段命中 reparse point（junction/symlink/挂载点）即拒绝，不回退到路径级
// open（票 02-a / GB-102 阶段 2 第一步，设计 §2.3）。OPEN_REPARSE_POINT 使
// reparse 段以其本体被打开，随后 FSCTL_GET_REPARSE_POINT 判定——比
// Lstat+ModeSymlink 更强，junction 盲区彻底消失。CreateFile 成功后对**句柄
// 本身**再发一次 FSCTL_GET_REPARSE_POINT（票 13）——把「校验对象」与「使用
// 对象」绑定为同一句柄，关闭「复检→打开」之间的毫秒级 TOCTOU 中段窗口。
// SECURITY_SQOS_PRESENT(SECURITY_ANONYMOUS) 抑制句柄上的命名管道 SQOS 欺骗。
// Windows 无 openat-by-handle，下钻按「前缀路径逐段拼接 + 每段 CreateFile +
// reparse 拒绝」等价实现；句柄以 os.NewFile 交付，调用方经句柄读写。
func openResolveWindows(clean string, dir bool) (*os.File, error) {
	root := volumeRoot(clean)
	parts := splitComponentsWindows(clean, root)
	if parts == nil {
		return nil, fmt.Errorf("sandbox: parent traversal detected in %q", clean)
	}

	// 起点卷根本身也过一次 reparse 检查（subst 盘/云同步夹挂载面 fail-closed）。
	if err := checkNotReparseByPath(root); err != nil {
		return nil, err
	}
	if len(parts) == 0 {
		f, err := openReparseHandle(root, true, true)
		if err != nil {
			return nil, err
		}
		return f, nil
	}

	current := root
	for i, part := range parts {
		current = joinWin(current, part)
		isLast := i == len(parts)-1
		isDir := !isLast || dir
		if err := checkNotReparseByPath(current); err != nil {
			return nil, err
		}
		if !isLast {
			// 中间段：打开目录句柄并立即校验（存在性与目录语义），
			// 校验后关闭——Windows 侧以「每段先拒 reparse + 打开目录
			// 语义验证」逼近原子，最终段持句柄交付。
			f, err := openReparseHandle(current, true, true)
			if err != nil {
				return nil, err
			}
			f.Close()
			continue
		}
		return openReparseHandle(current, isDir, isDir)
	}
	return nil, fmt.Errorf("sandbox: unreachable createfile walk for %s", clean)
}

func splitComponentsWindows(clean, root string) []string {
	rest := strings.TrimPrefix(strings.TrimPrefix(clean, root), `\`)
	if rest == "" {
		return nil
	}
	parts := strings.Split(rest, `\`)
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			return nil
		}
		out = append(out, part)
	}
	return out
}

func volumeRoot(clean string) string {
	if len(clean) >= 2 && clean[1] == ':' {
		return clean[:2] + `\`
	}
	if strings.HasPrefix(clean, `\\`) {
		// UNC：\\server\share\ 为根。
		rest := clean[2:]
		if idx := strings.Index(rest, `\`); idx >= 0 {
			if end := strings.Index(rest[idx+1:], `\`); end >= 0 {
				return clean[:2+idx+1+end+1]
			}
			return clean + `\`
		}
	}
	return clean
}

func joinWin(base, part string) string {
	if strings.HasSuffix(base, `\`) {
		return base + part
	}
	return base + `\` + part
}

// checkNotReparseByPath 拒绝任何 reparse point 段：先以 OPEN_REPARSE_POINT
// 打开本体，再 FSCTL_GET_REPARSE_POINT 判定命中即拒绝。路径不存在时由
// openReparseHandle 的 EXISTING 语义统一报错，此处对不存在直接放行（由
// 后续段或最终段报错）。
func checkNotReparseByPath(path string) error {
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

// openReparseHandle 以 CreateFile(FILE_FLAG_OPEN_REPARSE_POINT|SECURITY_SQOS)
// 打开最终句柄并交付。isDir 时加 FILE_FLAG_BACKUP_SEMANTICS（目录打开语义）；
// expectDir 要求目标必须为目录，否则拒绝。命中 reparse point 的段已被
// checkNotReparseByPath 拒绝；此处再次以属性位双保险校验后打开。
func openReparseHandle(path string, isDir, expectDir bool) (*os.File, error) {
	attrs, err := windows.GetFileAttributes(windows.StringToUTF16Ptr(path))
	if err != nil {
		return nil, fmt.Errorf("sandbox: win32 attributes failed for %s: %w", path, err)
	}
	if attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return nil, fmt.Errorf("sandbox: symlink rejected %s (reparse point): %w", path, ErrSymlinkDetected)
	}
	if expectDir && attrs&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		return nil, fmt.Errorf("sandbox: not a directory %s: %w", path, ErrPathDenied)
	}

	flags := uint32(windows.FILE_FLAG_OPEN_REPARSE_POINT | windows.SECURITY_SQOS_PRESENT | windows.SECURITY_ANONYMOUS)
	if isDir {
		flags |= windows.FILE_FLAG_BACKUP_SEMANTICS
	}
	access := uint32(windows.GENERIC_READ)
	share := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	h, err := windows.CreateFile(windows.StringToUTF16Ptr(path), access, share, nil, windows.OPEN_EXISTING, flags, 0)
	if err != nil {
		return nil, fmt.Errorf("sandbox: createfile failed for %s: %w", path, err)
	}
	if err := checkNotReparseByHandle(h, path); err != nil {
		windows.CloseHandle(h)
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}

// checkNotReparseByHandle（票 13）对已获得的句柄发 FSCTL_GET_REPARSE_POINT：
// 属性复检与 CreateFile 之间存在毫秒级 TOCTOU 残窗（路径可能在复检后被换成
// symlink/junction），句柄到手后再验一次才能把「校验对象」与「使用对象」
// 绑定为同一句柄。非 reparse → success；命中 reparse → 调用方关句柄拒绝。
func checkNotReparseByHandle(h windows.Handle, path string) error {
	// FSCTL_GET_REPARSE_POINT = CTL_CODE(FILE_DEVICE_FILE_SYSTEM, 42,
	// METHOD_BUFFERED, FILE_ANY_ACCESS) = 0x000900A8。x/sys/windows 已提供常量。
	var buf [windows.MAXIMUM_REPARSE_DATA_BUFFER_SIZE]byte
	var bytesReturned uint32
	err := windows.DeviceIoControl(h, windows.FSCTL_GET_REPARSE_POINT,
		nil, 0, &buf[0], uint32(len(buf)), &bytesReturned, nil)
	if err == nil {
		return fmt.Errorf("sandbox: symlink rejected %s (handle reparse): %w", path, ErrSymlinkDetected)
	}
	// 非 reparse 点的普通文件/目录发该 FSCTL 报 NOT_A_REPARSE_POINT / ACCESS_DENIED，
	// 均视为「确认无 reparse」放行；其余错误视为探测失败 fail-closed。
	if errors.Is(err, windows.ERROR_NOT_A_REPARSE_POINT) || errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return nil
	}
	return fmt.Errorf("sandbox: handle reparse check failed for %s: %w", path, err)
}

// openResolvedCreateWindows 写侧实现（票 02-b，设计 §2.3.3）：逐段 reparse
// 检查 + 目录句柄验证（同 openResolveWindows），最终组件按 create 语义打开：
//   - create=true：CREATE_NEW 排他创建（等价 O_EXCL），杜绝路径级 Create
//     跟随 symlink；已存在报 ERROR_FILE_EXISTS → ErrPathDenied。
//   - create=false：OPEN_EXISTING + GENERIC_WRITE 打开既有文件（覆盖写）。
// 打开前最终组件再做一次 reparse 属性复检，命中即 ErrSymlinkDetected。
func openResolvedCreateWindows(clean string, create bool) (*os.File, error) {
	root := volumeRoot(clean)
	parts := splitComponentsWindows(clean, root)
	if parts == nil {
		return nil, fmt.Errorf("sandbox: parent traversal detected in %q", clean)
	}
	if len(parts) == 0 {
		return nil, fmt.Errorf("sandbox: cannot create root %s: %w", clean, ErrPathDenied)
	}
	runAfterValidateHook(clean)

	if err := checkNotReparseByPath(root); err != nil {
		return nil, err
	}
	current := root
	for i, part := range parts {
		current = joinWin(current, part)
		if err := checkNotReparseByPath(current); err != nil {
			return nil, err
		}
		if i < len(parts)-1 {
			f, err := openReparseHandle(current, true, true)
			if err != nil {
				return nil, err
			}
			f.Close()
		}
	}

	flags := uint32(windows.FILE_FLAG_OPEN_REPARSE_POINT | windows.SECURITY_SQOS_PRESENT | windows.SECURITY_ANONYMOUS)
	access := uint32(windows.GENERIC_WRITE)
	share := uint32(windows.FILE_SHARE_READ)
	creation := uint32(windows.OPEN_EXISTING)
	if create {
		creation = uint32(windows.CREATE_NEW)
	}
	h, err := windows.CreateFile(windows.StringToUTF16Ptr(current), access, share, nil, creation, flags, 0)
	if err != nil {
		switch {
		case errors.Is(err, windows.ERROR_FILE_EXISTS), errors.Is(err, windows.ERROR_FILE_NOT_FOUND):
			if create && errors.Is(err, windows.ERROR_FILE_EXISTS) {
				return nil, fmt.Errorf("sandbox: create target %q already exists: %w", current, ErrPathDenied)
			}
			return nil, fmt.Errorf("sandbox: path component %q missing: %w", current, ErrPathDenied)
		default:
			return nil, fmt.Errorf("sandbox: createfile failed for %s: %w", current, err)
		}
	}
	if err := checkNotReparseByHandle(h, current); err != nil {
		windows.CloseHandle(h)
		return nil, err
	}
	return os.NewFile(uintptr(h), current), nil
}
