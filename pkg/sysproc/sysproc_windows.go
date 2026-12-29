//go:build windows

// Package sysproc 统一收口工具型子进程的 Windows spawn 配置。SDK 宿主可能
// 是 windowsgui 子系统（如 charger 桌面壳，-H windowsgui 构建后自身无控制台），
// 其下启动的 console 子进程（bash/powershell/cmd/git/taskkill/MCP stdio
// server 等）无法继承控制台，Windows 会为每个子进程新分配并显示一个控制台
// 窗口（黑色弹窗）。CREATE_NO_WINDOW 让子进程拿到不可见控制台，stdio 管道
// 与退出码不受影响；HideWindow 叠加 STARTF_USESHOWWINDOW(SW_HIDE)，对子进程
// 自身创建的初始窗口同样起隐藏作用，两者并设是稳妥做法。
package sysproc

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// HideConsole 标记子进程不创建可见控制台窗口。仅 Windows 生效（其他平台空
// 实现）；不适用于需要向用户展示窗口的子进程（如 explorer.exe /select）。
// 直接整体赋值 SysProcAttr：SDK 内各调用点此前均未设置该字段，若有调用点
// 需要叠加其他标志，须改为填充式而不是覆盖。
func HideConsole(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: windows.CREATE_NO_WINDOW,
	}
}
