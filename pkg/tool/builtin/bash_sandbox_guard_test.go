package toolbuiltin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
)

// TestBashSandboxRestrictsWrites 票 06 验收①：受限 bash（SetWriteGuard 注入
// FS 策略）里，命令对工作目录外的写必须被拒且错误可诊断（含 denied 路径）；
// 目录内的写照常。这是「沙箱是接线状态而非摆设」的意图测试：策略库注入后
// bash 写面必须真实收窄。
func TestBashSandboxRestrictsWrites(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()

	b := NewBashToolWithRoot(root)
	b.AllowShellMetachars(true)
	policy := sandbox.NewFileSystemAllowList(root)
	b.SetWriteGuard(policy)

	res, err := b.Execute(context.Background(), map[string]interface{}{
		"command": "echo pwned > " + filepath.ToSlash(filepath.Join(outside, "escape.txt")),
	})
	if err == nil {
		t.Fatalf("write outside sandbox must be rejected, got result %+v", res)
	}
	if !strings.Contains(err.Error(), "denied") && !strings.Contains(err.Error(), "sandbox") {
		t.Fatalf("error should be diagnosable (mention sandbox/denied), got: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(outside, "escape.txt")); statErr == nil {
		t.Fatal("outside file must not be created")
	}

	// 目录内写不受影响（隔离面：守卫只收窄出界路径）。
	res, err = b.Execute(context.Background(), map[string]interface{}{
		"command": "echo ok > inside.txt",
	})
	if err != nil {
		t.Fatalf("write inside sandbox should pass, got: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(root, "inside.txt")); statErr != nil {
		t.Fatalf("inside file should exist: %v", statErr)
	}
}

// TestBashSandboxGuardFailureDoesNotAffectUnsandboxed 票 06 验收③：守卫注入
// 后沙箱内失败不得波及普通（未注入守卫）会话——普通 BashTool 无守卫，同一
// 出界写照常执行；且注入 nil 守卫等价于未注入。
func TestBashSandboxGuardFailureDoesNotAffectUnsandboxed(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()

	plain := NewBashToolWithRoot(root)
	plain.AllowShellMetachars(true)
	if _, err := plain.Execute(context.Background(), map[string]interface{}{
		"command": "echo legacy > " + filepath.ToSlash(filepath.Join(outside, "legacy.txt")),
	}); err != nil {
		t.Fatalf("unsandboxed bash must keep legacy behaviour: %v", err)
	}

	nilGuard := NewBashToolWithRoot(root)
	nilGuard.AllowShellMetachars(true)
	nilGuard.SetWriteGuard(nil)
	if _, err := nilGuard.Execute(context.Background(), map[string]interface{}{
		"command": "echo nil > " + filepath.ToSlash(filepath.Join(outside, "nil.txt")),
	}); err != nil {
		t.Fatalf("nil guard must behave as unsandboxed: %v", err)
	}
}

// TestBashSandboxGuardBlocksBackgroundAndStream 票 06 验收①的覆盖面补钉：
// 三条执行路径（前台/后台 job/流式）共用同一守卫，出界写在启动前拒绝
//（后台路径不得产生 job）。
func TestBashSandboxGuardBlocksBackgroundAndStream(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	escape := "echo x > " + filepath.ToSlash(filepath.Join(outside, "bg.txt"))

	bg := NewBashToolWithRoot(root)
	bg.AllowShellMetachars(true)
	bg.SetWriteGuard(sandbox.NewFileSystemAllowList(root))
	if _, err := bg.Execute(context.Background(), map[string]interface{}{
		"command":           escape,
		"run_in_background": true,
	}); err == nil {
		t.Fatal("background write outside sandbox must be rejected before job start")
	}
	bg.ShutdownJobs()

	stream := NewBashToolWithRoot(root)
	stream.AllowShellMetachars(true)
	stream.SetWriteGuard(sandbox.NewFileSystemAllowList(root))
	_, err := stream.StreamExecute(context.Background(), map[string]interface{}{"command": escape}, func(string, bool) {})
	if err == nil {
		t.Fatal("streamed write outside sandbox must be rejected")
	}
}

// TestBashSandboxProcessLimit 票 06 验收②：资源限流在生产路径生效——受限
// bash 的并发命令数超过 MaxProcesses 即拒绝启动新命令（前台与后台 job 同一
// 口径），错误可诊断（resource limit）。
func TestBashSandboxProcessLimit(t *testing.T) {
	root := t.TempDir()
	b := NewBashToolWithRoot(root)
	b.AllowShellMetachars(true)
	b.SetProcessLimit(1)

	// 长命令占住唯一名额（后台 job 形态，避免前台串行阻塞测试）。
	res, err := b.Execute(context.Background(), map[string]interface{}{
		"command":           "sleep 5",
		"run_in_background": true,
	})
	if err != nil {
		t.Fatalf("first command should start: %v", err)
	}
	data, _ := res.Data.(map[string]interface{})
	jobID, _ := data["job_id"].(string)
	if jobID == "" {
		t.Fatalf("expected job_id: %v", res.Data)
	}
	defer b.ShutdownJobs()

	// 名额已占满：前台新命令与后台新 job 都拒绝。
	_, err = b.Execute(context.Background(), map[string]interface{}{"command": "echo second"})
	if err == nil || !strings.Contains(err.Error(), "resource limit") {
		t.Fatalf("second foreground command must be rejected by process limit, got: %v", err)
	}
	_, err = b.Execute(context.Background(), map[string]interface{}{
		"command":           "sleep 5",
		"run_in_background": true,
	})
	if err == nil || !strings.Contains(err.Error(), "resource limit") {
		t.Fatalf("second background job must be rejected by process limit, got: %v", err)
	}

	// 未配置（0）不约束。
	unlimited := NewBashToolWithRoot(root)
	unlimited.AllowShellMetachars(true)
	if _, err := unlimited.Execute(context.Background(), map[string]interface{}{"command": "echo free"}); err != nil {
		t.Fatalf("unconfigured process limit must not constrain: %v", err)
	}
}
