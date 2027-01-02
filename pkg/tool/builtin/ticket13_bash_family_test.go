package toolbuiltin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// #32：文件指纹 FAT 粒度漏检——同 size 同 mtime 不同 fileid/creation time
// 时指纹判异（stale write 警告触发）。Windows-only（指纹实现按 GOOS 分文件）。
func TestFileFingerprintDetectsSameSizeMtimeDifferentFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "fp.txt")
	if err := os.WriteFile(path, []byte("AAAA"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	info1, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	fp1 := tool.FingerprintFromFileInfo(info1)

	// 用「写临时文件再 rename 覆盖」模拟真实原子替换（构建工具的常见行为）：
	// 新文件是不同文件身份；随后把 mtime 拨回与首次一致（FAT 2s 粒度模拟）。
	// 同路径删除后立即重建会被 Windows 文件隧道复用 fileid/ctime，测不出
	// 差异，故不用 remove+recreate。创建 tmp 前等待 20ms：指纹新增的
	// creation time 粒度 100ns，间隔足够保证两文件 ctime 必异。
	tmp := path + ".tmp"
	time.Sleep(20 * time.Millisecond)
	if err := os.WriteFile(tmp, []byte("BBBB"), 0o600); err != nil {
		t.Fatalf("write tmp: %v", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatalf("rename: %v", err)
	}
	// 把 mtime 拨回与首次一致（FAT 2s 粒度模拟）。
	if err := os.Chtimes(path, info1.ModTime(), info1.ModTime()); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	info2, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat2: %v", err)
	}
	if !info2.ModTime().Equal(info1.ModTime()) || info2.Size() != info1.Size() {
		t.Skip("mtime granularity differs; old logic would already detect this")
	}
	// 前提成立：mtime 与 size 完全相同——旧指纹必然判同，新指纹必须判异
	//（覆盖写在 NTFS 上产生新的 file ID / creation time）。
	fp2 := tool.FingerprintFromFileInfo(info2)
	if fp1 == fp2 {
		t.Fatalf("fingerprint identical for same size+same mtime but different content/file identity; stale write detection would be missed")
	}
}

// #33：bash job 终态后注册表有界——大量终态 job 不使 map 无限增长。
func TestBashJobRegistryBoundedAfterTerminalJobs(t *testing.T) {
	dir := cleanTempDir(t)
	bashTool := NewBashToolWithRoot(dir)
	bashTool.AllowShellMetachars(true)
	defer bashTool.ShutdownJobs()

	const n = 12
	for i := 0; i < n; i++ {
		job, err := bashTool.startBackgroundJob(context.Background(), "echo tick"+string(rune('a'+i%26)), dir, 0, true)
		if err != nil {
			t.Fatalf("start job %d: %v", i, err)
		}
		select {
		case <-job.done:
		case <-time.After(10 * time.Second):
			t.Fatalf("job %d did not finish", i)
		}
	}
	// 终态 job 经延迟清理后 map 必须有界（远小于 n）。
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		bashTool.jobs.mu.Lock()
		size := len(bashTool.jobs.jobs)
		bashTool.jobs.mu.Unlock()
		if size <= bashJobRegistryMaxSize {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	bashTool.jobs.mu.Lock()
	defer bashTool.jobs.mu.Unlock()
	t.Fatalf("job registry grew unbounded: %d terminal jobs retained (max %d)", len(bashTool.jobs.jobs), bashJobRegistryMaxSize)
}

// #34：SetChildEnvAllowlist 与 childEnv 并发无 data race（-race 验证）。
func TestSetChildEnvAllowlistConcurrentWithExecute(t *testing.T) {
	dir := cleanTempDir(t)
	bashTool := NewBashToolWithRoot(dir)
	bashTool.AllowShellMetachars(true)
	defer bashTool.ShutdownJobs()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		i := 0
		for {
			select {
			case <-stop:
				return
			default:
			}
			bashTool.SetChildEnvAllowlist([]string{"PATH", "HOME", "VAR_" + string(rune('A'+i%26))})
			i++
			time.Sleep(time.Millisecond)
		}
	}()

	for i := 0; i < 5; i++ {
		if _, err := bashTool.Execute(context.Background(), map[string]interface{}{"command": "echo ok"}); err != nil {
			t.Fatalf("execute under concurrent allowlist updates: %v", err)
		}
	}
	close(stop)
	wg.Wait()
}

// #35：StreamExecute 超时 + promoteOnTimeout 开启 → 命令转后台而非直接失败。
func TestStreamExecutePromotesOnTimeout(t *testing.T) {
	dir := cleanTempDir(t)
	bashTool := NewBashToolWithRoot(dir)
	bashTool.AllowShellMetachars(true)
	bashTool.SetPromoteOnTimeout(true)
	defer bashTool.ShutdownJobs()

	res, err := bashTool.StreamExecute(context.Background(), map[string]interface{}{
		"command": "echo started; sleep 4; echo finished",
		"timeout": 2,
	}, nil)
	if err != nil {
		t.Fatalf("stream execute should promote instead of failing: %v", err)
	}
	if !res.Success {
		t.Fatalf("expected success on promotion")
	}
	data, ok := res.Data.(map[string]interface{})
	if !ok {
		t.Fatalf("data=%T", res.Data)
	}
	jobID, _ := data["job_id"].(string)
	if jobID == "" {
		t.Fatalf("expected job_id in data: %v", data)
	}
	if promoted, _ := data["promoted_to_background"].(bool); !promoted {
		t.Fatalf("expected promoted_to_background=true in data: %v", data)
	}
	if !strings.Contains(res.Output, "job_id="+jobID) {
		t.Fatalf("expected job_id in output: %q", res.Output)
	}

	// job_output 能拿到最终输出与完成状态。
	outTool := NewBashJobOutputTool(bashTool)
	final := pollJobStatus(t, outTool, jobID)
	if status, _ := final.Data.(map[string]interface{})["status"].(string); status != bashJobCompleted {
		t.Fatalf("expected completed, got %v", final.Data)
	}
	if !strings.Contains(final.Output, "finished") {
		t.Fatalf("expected final output 'finished': %q", final.Output)
	}
}

// #36：写守卫覆盖 dd of= / sudo tee / here-doc 目标 / >&file；只读命令不拦。
// deny 用例写沙箱外路径（AllowList 拒绝）；只读用例读沙箱内路径放行。
func TestBashWriteGuardCoversMoreWriteForms(t *testing.T) {
	dir := cleanTempDir(t)
	policy := sandbox.NewFileSystemAllowList(dir)
	guard := &bashWriteGuard{policy: policy}
	outside := filepath.ToSlash(filepath.Join(cleanTempDir(t), "protected.txt"))
	readonly := filepath.Join(dir, "ro.txt")
	if err := os.WriteFile(readonly, []byte("keep"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	cases := []struct {
		name    string
		command string
		deny    bool
	}{
		{"dd of=", "dd if=/dev/zero of=" + outside + " bs=1 count=1", true},
		{"sudo tee", "sudo tee " + outside + " </dev/null", true},
		{"xargs", "echo x | xargs -I{} touch " + outside, true},
		{"env prefix", "env dd if=/dev/zero of=" + outside + " bs=1 count=1", true},
		{"heredoc", "cat > " + outside + " <<'EOF'\nhi\nEOF", true},
		{"amp-redirect", "echo hi >&" + outside, true},
		{"readonly grep", "grep x " + readonly, false},
		{"readonly cat", "cat " + readonly, false},
	}
	for _, tc := range cases {
		err := guard.Check(tc.command, dir)
		if tc.deny && err == nil {
			t.Errorf("%s: expected write guard denial, got nil", tc.name)
		}
		if !tc.deny && err != nil {
			t.Errorf("%s: readonly command should pass, got: %v", tc.name, err)
		}
	}
}
