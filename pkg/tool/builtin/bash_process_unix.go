//go:build !windows

package toolbuiltin

import (
	"os"
	"os/exec"
	"syscall"
	"time"
)

// bashKillGracePeriod 软杀（SIGTERM）后等待进程组自行退出的宽限时间，
// 超过即升级 SIGKILL（对齐 comate tree_kill 两阶段）。
const bashKillGracePeriod = 800 * time.Millisecond

// bashConfigureProcessGroup 让 bash 以新进程组首进程身份运行（Setpgid）：
// 终止时可对整组发信号，后台派生的后代与 bash 同组，一并被清理。
func bashConfigureProcessGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// bashKillProcessTree 两阶段终止整组：SIGTERM → 宽限轮询 → SIGKILL。
// 负 pid 表示向 bash 的进程组发信号；组内最后一个成员退出后 kill 返回
// ESRCH，轮询提前结束。错误吞掉由调用方决定（Cancel 语境下无更好的补救）。
func bashKillProcessTree(p *os.Process) error {
	if p == nil {
		return nil
	}
	signalGroup := func(sig syscall.Signal) error {
		return syscall.Kill(-p.Pid, sig)
	}
	_ = signalGroup(syscall.SIGTERM)
	deadline := time.Now().Add(bashKillGracePeriod)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(-p.Pid, syscall.Signal(0)); err != nil {
			return nil
		}
		time.Sleep(25 * time.Millisecond)
	}
	_ = signalGroup(syscall.SIGKILL)
	return nil
}
