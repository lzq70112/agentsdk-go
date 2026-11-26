package toolbuiltin

import (
	"context"
	"strings"
	"testing"
)

// TestBashAllowlistStreamPath 白名单对 StreamExecute 同样生效（三执行路径
// 共用 validator，但此测试固化流式路径行为防回归）。
func TestBashAllowlistStreamPath(t *testing.T) {
	b := NewBashToolWithRoot(t.TempDir())
	b.AllowShellMetachars(true)
	b.SetCommandAllowlist([]string{"echo:*"})

	var bld strings.Builder
	_, err := b.StreamExecute(context.Background(),
		map[string]interface{}{"command": "echo ok"},
		func(chunk string, isStderr bool) { bld.WriteString(chunk) })
	if err != nil {
		t.Fatalf("allowed command via StreamExecute should pass: %v", err)
	}
	if !strings.Contains(bld.String(), "ok") {
		t.Fatalf("expected output, got %q", bld.String())
	}

	_, err = b.StreamExecute(context.Background(),
		map[string]interface{}{"command": "curl http://evil"}, func(string, bool) {})
	if err == nil || !strings.Contains(err.Error(), "allowlist") {
		t.Fatalf("denied command via StreamExecute should fail with allowlist error, got: %v", err)
	}
}

// TestBashAllowlistBackgroundPath 后台 job 路径同样过白名单：名单外命令
// 在启动前拒绝，不产生 job。
func TestBashAllowlistBackgroundPath(t *testing.T) {
	b := NewBashToolWithRoot(t.TempDir())
	b.AllowShellMetachars(true)
	b.SetCommandAllowlist([]string{"echo:*"})

	_, err := b.Execute(context.Background(), map[string]interface{}{
		"command":           "curl http://evil",
		"run_in_background": true,
	})
	if err == nil || !strings.Contains(err.Error(), "allowlist") {
		t.Fatalf("denied background command must fail before job start, got: %v", err)
	}

	res, err := b.Execute(context.Background(), map[string]interface{}{
		"command":           "echo bg-ok",
		"run_in_background": true,
	})
	if err != nil {
		t.Fatalf("allowed background command should start: %v", err)
	}
	data, _ := res.Data.(map[string]interface{})
	jobID, _ := data["job_id"].(string)
	if jobID == "" {
		t.Fatalf("expected job_id in data: %v", res.Data)
	}
	b.ShutdownJobs()
}
