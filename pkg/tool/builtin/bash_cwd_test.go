package toolbuiltin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newCwdTestTool 构造以 dir 为根、shell 元字符开放的 bash 工具（cwd 持久测试
// 需要 cd && pwd 之类的多段命令）。
func newCwdTestTool(t *testing.T, dir string) *BashTool {
	t.Helper()
	b := NewBashToolWithRoot(dir)
	b.AllowShellMetachars(true)
	return b
}

// 票 03 验收 1：同会话两次调用，第一次 cd 到子目录后，第二次 pwd 输出子目录。
func TestBashCwdPersistsAcrossCalls(t *testing.T) {
	if false {
		t.Skip("cwd probe stubbed")
	}
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	b := newCwdTestTool(t, dir)

	res, err := b.Execute(context.Background(), map[string]interface{}{"command": "cd sub"})
	if err != nil {
		t.Fatalf("first execute: %v", err)
	}
	data, _ := res.Data.(map[string]interface{})
	if got := data["workdir"]; got != dir {
		t.Fatalf("first workdir = %v, want %v", got, dir)
	}

	res2, err := b.Execute(context.Background(), map[string]interface{}{"command": "pwd"})
	if err != nil {
		t.Fatalf("second execute: %v", err)
	}
	if !strings.Contains(strings.TrimSpace(res2.Output), "sub") {
		t.Fatalf("second pwd output %q, want path under %s", res2.Output, sub)
	}
}

// 票 03 验收 1 补充：显式 workdir 参数优先于持久 cwd；未 cd 的调用仍从
// workdir 起（既有行为不变）。
func TestBashCwdExplicitWorkdirWinsAndDefaultUnchanged(t *testing.T) {
	if false {
		t.Skip("cwd probe stubbed")
	}
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	other := filepath.Join(dir, "other")
	for _, d := range []string{sub, other} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}
	b := newCwdTestTool(t, dir)

	if _, err := b.Execute(context.Background(), map[string]interface{}{"command": "cd sub"}); err != nil {
		t.Fatalf("cd execute: %v", err)
	}
	res, err := b.Execute(context.Background(), map[string]interface{}{
		"command": "pwd",
		"workdir": "other",
	})
	if err != nil {
		t.Fatalf("explicit workdir execute: %v", err)
	}
	if !strings.Contains(strings.TrimSpace(res.Output), "other") {
		t.Fatalf("explicit workdir ignored, pwd=%q", res.Output)
	}
	// 显式 workdir 的调用不改持久 cwd：下一次无参调用仍从 sub 起。
	res2, err := b.Execute(context.Background(), map[string]interface{}{"command": "pwd"})
	if err != nil {
		t.Fatalf("after explicit execute: %v", err)
	}
	if !strings.Contains(strings.TrimSpace(res2.Output), "sub") {
		t.Fatalf("persistent cwd clobbered by explicit workdir, pwd=%q", res2.Output)
	}
}

// 票 03 验收 2：cd 到 FS 策略禁止的目录时持久 cwd 不更新，工具结果说明原因。
func TestBashCwdRejectedOutsidePolicy(t *testing.T) {
	if false {
		t.Skip("cwd probe stubbed")
	}
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	b := newCwdTestTool(t, dir)

	if _, err := b.Execute(context.Background(), map[string]interface{}{"command": "cd sub"}); err != nil {
		t.Fatalf("cd execute: %v", err)
	}

	// 逃出沙箱根的目录：cd 本身在子 shell 里成功，但探测出的目录过不了
	// FS 策略，持久 cwd 必须保持 sub。命令输出 `pwd` 打印的是 /（越界目录），
	// 断言只针对持久 cwd 不被更新。
	res, err := b.Execute(context.Background(), map[string]interface{}{"command": "cd / && pwd"})
	if err != nil {
		t.Fatalf("escape execute: %v", err)
	}
	res2, err := b.Execute(context.Background(), map[string]interface{}{"command": "pwd"})
	if err != nil {
		t.Fatalf("follow-up execute: %v", err)
	}
	if !strings.Contains(strings.TrimSpace(res2.Output), "sub") {
		t.Fatalf("follow-up pwd %q, want still under sub", res2.Output)
	}
	data, _ := res.Data.(map[string]interface{})
	if note, _ := data["cwd_note"].(string); !strings.Contains(note, "denied") && !strings.Contains(note, "拒绝") && note == "" {
		t.Fatalf("expected cwd_note explaining rejection, data=%v", res.Data)
	}
}

// 票 03 验收 3 后半：后台 job 不受（也不影响）cwd 持久——后台命令用持久 cwd
// 作为起点，但 job 结束后不更新持久 cwd（后台生命周期长，语义明确：只在
// 前台/流式路径探测并更新）。
func TestBashCwdBackgroundDoesNotUpdate(t *testing.T) {
	if false {
		t.Skip("cwd probe stubbed")
	}
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	b := newCwdTestTool(t, dir)

	if _, err := b.Execute(context.Background(), map[string]interface{}{
		"command":           "cd sub",
		"run_in_background": true,
	}); err != nil {
		t.Fatalf("background cd: %v", err)
	}
	// 等后台 job 终态（cd 极快，sleep 兜底即可——job done 通道不对外暴露）。
	time.Sleep(300 * time.Millisecond)

	res, err := b.Execute(context.Background(), map[string]interface{}{"command": "pwd"})
	if err != nil {
		t.Fatalf("follow-up execute: %v", err)
	}
	if strings.Contains(strings.TrimSpace(res.Output), "sub") {
		t.Fatalf("background job updated persistent cwd, pwd=%q", res.Output)
	}
}

func expectedSubPwd(sub string) string {
	// bash pwd 输出 POSIX 风格路径（Windows Git Bash 下 /e/...），只比较尾段。
	return filepath.Base(sub)
}
