package toolbuiltin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// bashTreeKillOutcome 收集 goroutine 中 Execute 的结果，配合 select 上限
// 防御"后代继承管道挂死 cmd.Wait"场景把测试拖到 go test 全局超时。
type bashTreeKillOutcome struct {
	result *tool.ToolResult
	err    error
}

func bashTreeKillExecute(t *testing.T, tool *BashTool, ctx context.Context, params map[string]interface{}, maxWait time.Duration) (*tool.ToolResult, error) {
	t.Helper()
	ch := make(chan bashTreeKillOutcome, 1)
	go func() {
		result, err := tool.Execute(ctx, params)
		ch <- bashTreeKillOutcome{result, err}
	}()
	select {
	case got := <-ch:
		return got.result, got.err
	case <-time.After(maxWait):
		t.Fatalf("bash Execute did not return within %s: descendant processes keep the output pipe alive", maxWait)
		return nil, nil
	}
}

func bashTreeKillMarkerGone(t *testing.T, marker string, wait time.Duration) {
	t.Helper()
	time.Sleep(wait)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("descendant process survived the tree kill: marker %s was created", marker)
	}
}

// TestBashToolTimeoutKillsDescendantProcesses 超时树杀：bash 超时被终止后，
// 后台派生的后代进程必须一并死——后代若存活，会在其 sleep 结束时写出
// marker（孤儿证据），且其继承的管道写端会挂死 cmd.Wait（Execute 不返回）。
func TestBashToolTimeoutKillsDescendantProcesses(t *testing.T) {
	dir := cleanTempDir(t)
	marker := filepath.Join(dir, "done.marker")
	bashTool := NewBashToolWithRoot(dir)
	bashTool.AllowShellMetachars(true)

	_, err := bashTreeKillExecute(t, bashTool, context.Background(), map[string]interface{}{
		"command": "( sleep 3; touch done.marker ) & wait",
		"workdir": dir,
		"timeout": 1,
	}, 45*time.Second)
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "timeout") {
		t.Fatalf("expected timeout error, got %v", err)
	}

	bashTreeKillMarkerGone(t, marker, 5*time.Second)
}

// TestBashToolContextCancelKillsProcessTree 取消树杀：上层取消 context
// 与超时同义，整棵进程树必须一并终止。
func TestBashToolContextCancelKillsProcessTree(t *testing.T) {
	dir := cleanTempDir(t)
	marker := filepath.Join(dir, "done.marker")
	bashTool := NewBashToolWithRoot(dir)
	bashTool.AllowShellMetachars(true)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(time.Second)
		cancel()
	}()

	_, err := bashTreeKillExecute(t, bashTool, ctx, map[string]interface{}{
		"command": "( sleep 10; touch done.marker ) & wait",
		"workdir": dir,
	}, 45*time.Second)
	if err == nil {
		t.Fatalf("expected error after context cancel")
	}

	bashTreeKillMarkerGone(t, marker, 12*time.Second)
}
