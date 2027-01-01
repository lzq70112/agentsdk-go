package toolbuiltin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// 票 13 GA-S3-08：spool 初始化失败（建档失败）时前台命令照跑、输出全
// io.Discard，结果仍 Success:true——模型在拿不到输出的情况下极易误判命令
// 成功。修后：spool 初始化失败时结果必须标失败（模型侧可见），spool_error
// 保留可诊断细节。
func TestBashSpoolInitFailureFailsResult(t *testing.T) {
	dir := t.TempDir()
	b := newCwdTestTool(t, dir)
	b.AllowShellMetachars(true)
	// 会话目录撞上一个同名的普通文件，ensureBashOutputDir(MkdirAll) 必失败。
	sid := "ticket13-spool-broken"
	blocker := filepath.Join(bashOutputBaseDir(), sid)
	if err := os.WriteFile(blocker, []byte("not a dir"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(blocker) })

	ctx := tool.WithSessionID(context.Background(), sid)
	res, err := b.Execute(ctx, map[string]interface{}{"command": "echo hello"})
	// 语义选型：spool init 失败以 (result, err) 组合返回——result.Success=false
	// + Error 承载可诊断细节；err 非 nil 供执行面（executor→runtime）收敛为
	// 模型侧 is_error。二者缺一即失败。
	if err == nil {
		t.Fatalf("spool init failure must return an error (with result), got nil error")
	}
	if res == nil || res.Success {
		t.Fatalf("spool init failure must surface as failed result, got %+v", res)
	}
	if res.Error == nil {
		t.Fatalf("result must carry diagnosable spool error, got %+v", res)
	}
	data, _ := res.Data.(map[string]interface{})
	if data == nil || data["spool_error"] == nil {
		t.Fatalf("expected spool_error in data for diagnosis, got %#v", res.Data)
	}
}

// 票 13 GA-S3-09（安全面，优先）：后台 job 输出此前完全不脱敏——密钥可经
// job_output 读回与 jobForegroundOutput 预览泄漏。修后：读回与预览路径复用
// redactSecrets。盘上文件本身仍保留原样（取回指引依赖完整文件），脱敏发生在
// 呈现面。
func TestBashJobOutputReadbackRedactsSecrets(t *testing.T) {
	secretLine := "Authorization: Bearer abcdefgh12345678\napi_key = ab12cd34ef56gh78\n"

	// jobForegroundOutput 全文读回路径（<= threshold）。
	job := &bashJob{outputPath: filepath.Join(t.TempDir(), "out.log")}
	if err := os.WriteFile(job.outputPath, []byte(secretLine), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	text, _, err := jobForegroundOutput(job, 1<<20)
	if err != nil {
		t.Fatalf("jobForegroundOutput: %v", err)
	}
	if strings.Contains(text, "abcdefgh12345678") || strings.Contains(text, "ab12cd34ef56gh78") {
		t.Fatalf("secrets leaked via job read-back: %q", text)
	}

	// 超阈值预览路径。
	big := strings.Repeat(secretLine, 2000)
	if err := os.WriteFile(job.outputPath, []byte(big), 0o600); err != nil {
		t.Fatalf("write big: %v", err)
	}
	text, _, err = jobForegroundOutput(job, 64)
	if err != nil {
		t.Fatalf("jobForegroundOutput big: %v", err)
	}
	if strings.Contains(text, "abcdefgh12345678") || strings.Contains(text, "ab12cd34ef56gh78") {
		t.Fatalf("secrets leaked via job preview: %q", text[:200])
	}

	// job_output 增量读回路径：readFrom 输出必须经脱敏。
	small := strings.Repeat(secretLine, 3)
	if err := os.WriteFile(job.outputPath, []byte(small), 0o600); err != nil {
		t.Fatalf("write small: %v", err)
	}
	chunk, _, _, err := job.readFrom(0)
	if err != nil {
		t.Fatalf("readFrom: %v", err)
	}
	if strings.Contains(chunk, "abcdefgh12345678") || strings.Contains(chunk, "ab12cd34ef56gh78") {
		t.Fatalf("secrets leaked via job_output chunk: %q", chunk)
	}
}

// 票 13 GA-S3-10：写守卫重定向目标含 $(...) / 反引号（命令替换）时，字面量
// 校验被绕过（如 $(pwd) 解析后的真实路径从未被检查）。fail-closed：含变量或
// 命令替换的重定向目标一律拒绝。
func TestBashWriteGuardRejectsCommandSubstitutionRedirect(t *testing.T) {
	root := t.TempDir()
	policy := sandbox.NewFileSystemAllowList(root)
	g := newBashWriteGuard(policy)

	for _, cmd := range []string{
		"echo pwned > $(pwd)/out.txt",
		"echo pwned > `pwd`/out.txt",
		"echo pwned > $HOME/out.txt",
		"echo pwned >> ${HOME}/out.txt",
	} {
		if err := g.Check(cmd, root); err == nil {
			t.Fatalf("redirect target with substitution must be rejected (fail-closed): %q", cmd)
		}
	}
	// 纯字面量出界写仍按原路径拒绝（回归：不因新增判定漏拦）。
	if err := g.Check("echo x > "+filepath.ToSlash(filepath.Join(t.TempDir(), "o.txt")), root); err == nil {
		t.Fatal("outside-sandbox literal redirect must still be rejected")
	}
	// 纯字面量界内写照常（不误伤）。
	if err := g.Check("echo ok > inside.txt", root); err != nil {
		t.Fatalf("literal in-sandbox redirect must pass: %v", err)
	}
}
