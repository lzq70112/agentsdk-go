//go:build windows

package toolbuiltin

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/sysproc"
)

// bashKillTreeBudget taskkill 整树终止的执行预算。cmd.Cancel 钩子被 Go
// runtime 的 watchCtx goroutine 同步调用，taskkill 若挂住（目标树含僵死
// 进程等罕见状态），WaitDelay/Kill 兜底全部不会启动，cmd.Wait 连同 Execute
// 永久挂死（生产实证：工具调用 1348s 不返回）。超预算即放弃树杀、回退根
// 进程强杀（TerminateProcess 系统调用不会挂住），保证 Cancel 有界返回。
const bashKillTreeBudget = 2 * time.Second

// bashConfigureProcessGroup Windows spawn 配置：①隐藏控制台——宿主可能是
// windowsgui 子系统（自身无控制台），bash 会各自弹出黑色控制台窗口（生产实证：
// charger 桌面壳化后 agent 每跑一次 bash 弹一个 bash.exe 黑框）；②无进程组
// 等价物，整树终止由 taskkill /T 完成，无需额外 spawn 配置。
func bashConfigureProcessGroup(cmd *exec.Cmd) {
	sysproc.HideConsole(cmd)
}

// bashKillProcessTree taskkill /T /F 强杀整棵进程树。控制台进程对软关闭
// （WM_CLOSE）基本无响应，不做两阶段，直接强杀（对齐 zcode 的 Windows 路径）。
// 进程已死时 taskkill 返回错误，调用方吞错（Cancel 语境下无更好的补救）。
func bashKillProcessTree(p *os.Process) error {
	if p == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), bashKillTreeBudget)
	defer cancel()
	kill := exec.CommandContext(ctx, "taskkill", "/T", "/F", "/PID", strconv.Itoa(p.Pid))
	sysproc.HideConsole(kill)
	err := kill.Run()
	if err == nil {
		return nil
	}
	// taskkill 超时/失败：至少强杀根进程兜底——bash 根一死，watchCtx 即可
	// 继续走 WaitDelay/Kill 收尾，Execute 有界返回；不挂死优先于杀全树。
	_ = p.Kill()
	return err
}
