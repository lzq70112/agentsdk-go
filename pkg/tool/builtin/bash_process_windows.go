//go:build windows

package toolbuiltin

import (
	"os"
	"os/exec"
	"strconv"
)

// bashConfigureProcessGroup Windows 无进程组等价物；整树终止由
// taskkill /T 完成，无需额外 spawn 配置。
func bashConfigureProcessGroup(cmd *exec.Cmd) {}

// bashKillProcessTree taskkill /T /F 强杀整棵进程树。控制台进程对软关闭
// （WM_CLOSE）基本无响应，不做两阶段，直接强杀（对齐 zcode 的 Windows 路径）。
// 进程已死时 taskkill 返回错误，调用方吞错（Cancel 语境下无更好的补救）。
func bashKillProcessTree(p *os.Process) error {
	if p == nil {
		return nil
	}
	return exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(p.Pid)).Run()
}
