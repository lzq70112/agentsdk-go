//go:build !windows

package sysproc

import "os/exec"

// HideConsole 非 Windows 平台空实现：无控制台分配机制，子进程本就不弹窗。
func HideConsole(_ *exec.Cmd) {}
