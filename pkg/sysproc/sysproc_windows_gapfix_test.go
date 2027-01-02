//go:build windows

package sysproc

import (
	"os/exec"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

// 票 40 #115：HideConsole 与其它 SysProcAttr 标志叠加不丢失（填充式而非覆盖）。
func TestHideConsolePreservesExistingSysProcAttr(t *testing.T) {
	cmd := exec.Cmd{Path: "go"}
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_SUSPENDED}
	HideConsole(&cmd)
	got := cmd.SysProcAttr
	if !got.HideWindow {
		t.Fatal("HideWindow not set")
	}
	if got.CreationFlags&windows.CREATE_NO_WINDOW == 0 {
		t.Fatal("CREATE_NO_WINDOW not added")
	}
	if got.CreationFlags&windows.CREATE_SUSPENDED == 0 {
		t.Fatal("existing CreationFlags lost (overwrite instead of merge)")
	}
}

// nil SysProcAttr 时初始化并叠加。
func TestHideConsoleNilSysProcAttr(t *testing.T) {
	cmd := exec.Cmd{Path: "go"}
	HideConsole(&cmd)
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.HideWindow {
		t.Fatal("SysProcAttr not initialized with HideWindow")
	}
}
