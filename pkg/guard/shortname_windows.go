package guard

import (
	"os"
	"syscall"
	"unsafe"
)

func runtime_windows() bool { return true }

// shortPathWindows 经 GetShortPathNameW 取 8.3 短名。文件不存在时返回原样
//（GetShortPathName 对不存在路径报错——短名判定只对已存在的家目录做，失败
// 即空串，调用方跳过）。
func shortPathWindows(path string) (string, error) {
	if _, err := os.Stat(path); err != nil {
		return "", err
	}
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	proc := kernel32.NewProc("GetShortPathNameW")
	ptr, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	n, _, _ := proc.Call(uintptr(unsafe.Pointer(ptr)), 0, 0)
	if n == 0 {
		return "", syscall.ENOENT
	}
	buf := make([]uint16, n)
	ptr, err = syscall.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	proc.Call(uintptr(unsafe.Pointer(ptr)), uintptr(unsafe.Pointer(&buf[0])), n)
	return syscall.UTF16ToString(buf), nil
}
