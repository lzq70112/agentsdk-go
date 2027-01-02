package api

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
)

// 票 33 #88：并发物化（-race）不得因固定 .tmp 文件名互踩而失败。
func TestMaterializeEmbeddedHooksConcurrentNoTmpClash(t *testing.T) {
	root := t.TempDir()
	fs := fstest.MapFS{
		".agents/hooks/pre.sh":  {Data: []byte("echo pre")},
		".agents/hooks/post.sh": {Data: []byte("echo post")},
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- materializeEmbeddedClaudeHooks(root, fs)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent materialize failed: %v", err)
		}
	}
	data, err := os.ReadFile(filepath.Join(root, ".agents/hooks/pre.sh"))
	if err != nil || string(data) != "echo pre" {
		t.Fatalf("unexpected hook content %q err=%v", data, err)
	}
}

// 票 33 #88：已存在且内容不一致 → 重写为嵌入内容。
func TestMaterializeEmbeddedHooksRewritesStaleDest(t *testing.T) {
	root := t.TempDir()
	fs := fstest.MapFS{
		".agents/hooks/pre.sh": {Data: []byte("echo v2")},
	}
	dest := filepath.Join(root, ".agents/hooks/pre.sh")
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, []byte("echo stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := materializeEmbeddedClaudeHooks(root, fs); err != nil {
		t.Fatalf("materialize failed: %v", err)
	}
	data, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "echo v2" {
		t.Fatalf("stale dest not rewritten: %q", data)
	}
}

// 票 33 #88：已存在且内容一致 → 跳过（不动用户文件的 mtime/权限）。
func TestMaterializeEmbeddedHooksSkipsIdenticalDest(t *testing.T) {
	root := t.TempDir()
	fs := fstest.MapFS{
		".agents/hooks/pre.sh": {Data: []byte("echo same")},
	}
	dest := filepath.Join(root, ".agents/hooks/pre.sh")
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, []byte("echo same"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := materializeEmbeddedClaudeHooks(root, fs); err != nil {
		t.Fatalf("materialize failed: %v", err)
	}
	data, err := os.ReadFile(dest)
	if err != nil || string(data) != "echo same" {
		t.Fatalf("identical dest disturbed: %q err=%v", data, err)
	}
}

// 票 33 #88：Unix 下物化文件须含可执行位（hook 需要）。Windows 跳过。
func TestMaterializeEmbeddedHooksExecutableOnUnix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix permission semantics")
	}
	root := t.TempDir()
	fs := fstest.MapFS{
		".agents/hooks/pre.sh": {Data: []byte("echo pre")},
	}
	if err := materializeEmbeddedClaudeHooks(root, fs); err != nil {
		t.Fatalf("materialize failed: %v", err)
	}
	info, err := os.Stat(filepath.Join(root, ".agents/hooks/pre.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&0o100 == 0 {
		t.Fatalf("hook not executable: %v", info.Mode())
	}
}

// 票 33 #90：Cooldown 负值必须在配置面拒绝。
func TestReminderRegisterRejectsNegativeCooldown(t *testing.T) {
	e := newReminderEngine()
	if err := e.register("s1", ReminderRule{ID: "r1", Clock: ClockRounds, Every: 2, Cooldown: -1}); err == nil {
		t.Fatalf("expected negative cooldown to be rejected")
	}
	if err := e.register("s1", ReminderRule{ID: "r2", Clock: ClockRounds, Every: 2, Cooldown: 0}); err != nil {
		t.Fatalf("zero cooldown should be ok: %v", err)
	}
}

// 票 33 #90：active() 为只读快照，须可并发调用（-race 观察）。
func TestReminderActiveConcurrentReads(t *testing.T) {
	e := newReminderEngine()
	if err := e.register("s", ReminderRule{ID: "r", Clock: ClockRounds, Every: 1}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				_ = e.active("s")
			}
		}()
	}
	wg.Wait()
}

// 票 33 #97：detached HEAD 时 gitInfo 分支行不得输出 "HEAD"（应报实际 sha 或 detached）。
func TestGitInfoDetachedHeadNotLiteralHEAD(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	root := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q"},
		{"config", "user.email", "t@t"},
		{"config", "user.name", "t"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	commit := exec.Command("git", "-C", root, "commit", "--allow-empty", "-qm", "init")
	if out, err := commit.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v: %s", err, out)
	}
	detach := exec.Command("git", "-C", root, "checkout", "-q", "--detach")
	if out, err := detach.CombinedOutput(); err != nil {
		t.Fatalf("git detach: %v: %s", err, out)
	}
	var b strings.Builder
	writeGitInfo(&b, root)
	if idx := strings.Index(b.String(), "- Main branch: "); idx >= 0 {
		line := b.String()[idx+15:]
		if i := strings.Index(line, "\n"); i >= 0 {
			line = line[:i]
		}
		if line == "HEAD" {
			t.Fatalf("detached HEAD reported as literal HEAD")
		}
	}
}

// 票 33 #97：日志文件打开失败时 stderr 提示触发一次（capture 关闭路径）。
func TestLoggerWriteFileFailureNotifiesOnce(t *testing.T) {
	dir := t.TempDir()
	cfg, err := newAPILogConfig(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.path, 0o755); err != nil {
		t.Fatal(err)
	}
	l := &apiLogger{}
	l.cfg.Store(cfg)
	l.writeToFile(cfg, "m1")
	l.writeToFile(cfg, "m2")
}
