package tool

import (
	"os/exec"
	"runtime"
	"testing"
	"time"
)

// 票 03 验收 1（进程级链路）：真实 stdio 子进程被 kill 后，go-sdk 的
// CommandTransport 会话 Wait 返回——watchPooledSession 驱逐池条目、
// watchRegisteredSessionDeath 触发重连。真实 MCP server 握手细节由
// TestReconnectRecoversAfterSessionDeath（stub 会话）覆盖；本测试只验证
// 「进程被杀 → Wait 确实返回」这一死亡信号在 Windows/POSIX 都成立。
func TestStdioProcessKillEndsSessionWait(t *testing.T) {
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command("ping", "-n", "30", "127.0.0.1")
	} else {
		cmd = exec.Command("sleep", "30")
	}
	if err := cmd.Start(); err != nil {
		t.Skipf("cannot start sleep process: %v", err)
	}
	done := make(chan struct{})
	go func() {
		_, _ = cmd.Process.Wait()
		close(done)
	}()
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("kill failed: %v", err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("Wait did not return after kill")
	}
}
