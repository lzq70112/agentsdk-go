package toolbuiltin

import (
	"context"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestPowerShellNonWindowsUnavailable 锁定非 Windows 的明确不可用语义（票14
// 验收①）：官方 A6 的 PowerShell 工具是 Windows 原生脚本通道，非 Windows
// 必须在校验前短路报不可用，而不是落到解释器缺失的隐晦错误。
func TestPowerShellNonWindowsUnavailable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("non-windows semantics; run on any non-windows GOOS")
	}
	p := NewPowerShellToolWithRoot(t.TempDir())
	_, err := p.Execute(context.Background(), map[string]interface{}{"command": "Write-Output hi"})
	if err == nil || !strings.Contains(err.Error(), "only available on windows") {
		t.Fatalf("expected explicit unavailability on non-windows, got %v", err)
	}
}

// TestPowerShellWindowsExecution 是 Windows 宿主的主链路验收（票14 验收①）：
// PS 脚本经 -ExecutionPolicy Bypass -File 物化执行、输出/退出码语义与 bash
// 对齐（官方 A6 语义对照断言：脚本执行 + Exit code 注记 + 超时报错）。
func TestPowerShellWindowsExecution(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("windows-only tool")
	}
	p := NewPowerShellToolWithRoot(t.TempDir())
	p.AllowShellMetachars(true)

	res, err := p.Execute(context.Background(), map[string]interface{}{
		"command": "Write-Output ('ps-' + 6*7)",
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(res.Output, "ps-42") {
		t.Fatalf("expected script output, got %q", res.Output)
	}
	if code, _ := res.Data.(map[string]interface{})["exit_code"].(int); code != 0 {
		t.Fatalf("expected exit_code 0, got %+v", res.Data)
	}

	// 官方 A6 语义对照：非零退出码正常返回并附 Exit code 注记（判断权交模型）。
	res, err = p.Execute(context.Background(), map[string]interface{}{
		"command": "Write-Error 'boom' -ErrorAction Continue; exit 3",
	})
	if err != nil {
		t.Fatalf("nonzero exit must not error: %v", err)
	}
	if !strings.Contains(res.Output, "Exit code: 3") {
		t.Fatalf("expected exit code note, got %q", res.Output)
	}

	// 官方 A6 语义对照：超时按错误处理并整树终止。
	_, err = p.Execute(context.Background(), map[string]interface{}{
		"command": "Start-Sleep -Seconds 30",
		"timeout": 1,
	})
	if err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("expected timeout error, got %v", err)
	}
}

// TestPowerShellWorkdirAndMultiline 锁定 workdir 解析与多行脚本物化执行
// （PS 脚本按整段物化，多行天然支持；workdir 语义与 bash 工具一致）。
func TestPowerShellWorkdirAndMultiline(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("windows-only tool")
	}
	root := t.TempDir()
	p := NewPowerShellToolWithRoot(root)
	// PS 脚本按整段物化执行，元字符/多行是脚本的本体语义（等价 bash CLI 模式），
	// 构造后即开放——单行默认契约属 bash 安全模式，对 PS 无意义。
	p.AllowShellMetachars(true)

	res, err := p.Execute(context.Background(), map[string]interface{}{
		"command": "$x = 1\n$x += 1\nWrite-Output \"sum=$x\"\nWrite-Output \"cwd=$((Get-Location).Path)\"",
		"workdir": ".",
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(res.Output, "sum=2") {
		t.Fatalf("multiline script not executed: %q", res.Output)
	}
	if !strings.Contains(res.Output, root) {
		t.Fatalf("workdir not applied: %q (want root %s)", res.Output, root)
	}
}

// TestPowerShellAllowlist 锁定白名单复用（票14：复用 bash 的超时/白名单
// 基建）：启用后清单外命令被拒，清单内放行。
func TestPowerShellAllowlist(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("windows-only tool")
	}
	p := NewPowerShellToolWithRoot(t.TempDir())
	p.AllowShellMetachars(true)
	p.SetCommandAllowlist([]string{"Get-Process:*", "Select-Object:*"})
	if _, err := p.Execute(context.Background(), map[string]interface{}{"command": "Get-Date"}); err == nil {
		t.Fatal("expected allowlist rejection for Get-Date")
	}
	if _, err := p.Execute(context.Background(), map[string]interface{}{"command": "Get-Process | Select-Object -First 1"}); err != nil {
		t.Fatalf("allowlisted command rejected: %v", err)
	}
}

// TestPowerShellMaterializeUTF8BOM 锁定 .ps1 物化的编码契约：Windows
// PowerShell 5.1 对无 BOM 文件按 ANSI 解析，中文脚本会乱码——BOM 是
// 唯一可靠的编码声明（隐藏约束，去掉会静默回归）。
func TestPowerShellMaterializeUTF8BOM(t *testing.T) {
	path, cleanup, err := powershellMaterializeScript("Write-Output '中文输出'")
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	defer cleanup()
	if !strings.HasSuffix(path, ".ps1") {
		t.Fatalf("expected .ps1 suffix, got %s", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(data) < 3 || data[0] != 0xEF || data[1] != 0xBB || data[2] != 0xBF {
		t.Fatalf("script must start with UTF-8 BOM, got %v", data[:minInt(3, len(data))])
	}
}

// TestPowerShellTimeoutCap 锁定超时上限复用（maxBashTimeout=60min）。
func TestPowerShellTimeoutCap(t *testing.T) {
	p := NewPowerShellToolWithRoot(t.TempDir())
	dur, err := p.resolveTimeout(map[string]interface{}{"timeout": 7200.0})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if dur != 60*time.Minute {
		t.Fatalf("expected 60m cap, got %v", dur)
	}
}
