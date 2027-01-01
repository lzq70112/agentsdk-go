package toolbuiltin

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// 票 08 / GA-S4-15：powershell 子进程环境仅含白名单——宿主凭据（如
// SECRET_TOKEN）不得经 Get-ChildItem Env: 直读；PATH 等系统必需变量保留。
func TestPowerShellChildEnvAllowlistTicket08(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("windows-only tool")
	}
	t.Setenv("SECRET_TOKEN_TICKET08", "leak-me")
	p := NewPowerShellToolWithRoot(t.TempDir())
	p.SetChildEnvAllowlist([]string{"PATH", "TEMP", "SYSTEMROOT", "COMSPEC", "USERPROFILE"})
	p.AllowShellMetachars(true)
	res, err := p.Execute(context.Background(), map[string]interface{}{
		"command": "[Environment]::GetEnvironmentVariable('SECRET_TOKEN_TICKET08') + '|done'",
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if strings.Contains(res.Output, "leak-me") {
		t.Fatalf("secret leaked into powershell child env: %q", res.Output)
	}
	if !strings.Contains(res.Output, "|done") {
		t.Fatalf("expected script to run, got %q", res.Output)
	}
}

// 票 08 / GA-S4-16：pwsh 解析绝不走 PATH 搜索——PATH 下被投放的同名
// pwsh.exe 不得命中；候选为已知安装位置（本机解析结果须真实存在）。
func TestPowerShellResolverNoPATHSearchTicket08(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("windows-only resolver semantics")
	}
	// PATH 优先命中假 exe：临时目录塞一个 pwsh.exe 并置于 PATH 首位。
	fakeDir := t.TempDir()
	fake := filepath.Join(fakeDir, "pwsh.exe")
	if err := os.WriteFile(fake, []byte("not a real exe"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	path, err := resolvePowerShellExecutable()
	if err != nil {
		t.Fatalf("resolver should find installed powershell without PATH search: %v", err)
	}
	if strings.EqualFold(path, fake) {
		t.Fatalf("resolver must not pick planted PATH exe: %s", path)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("resolved path should exist: %s", path)
	}
}

// 票 08：AGENTSDK_PWSH_EXECUTABLE 覆盖优先于固定候选。
func TestPowerShellResolverEnvOverrideTicket08(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("windows-only resolver semantics")
	}
	custom := filepath.Join(t.TempDir(), "custom-pwsh.exe")
	t.Setenv("AGENTSDK_PWSH_EXECUTABLE", custom)
	path, err := resolvePowerShellExecutable()
	if err != nil || path != custom {
		t.Fatalf("env override must win, got %q err=%v", path, err)
	}
}
