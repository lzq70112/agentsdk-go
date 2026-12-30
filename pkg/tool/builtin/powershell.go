package toolbuiltin

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
	"github.com/lzq70112/agentsdk-go/pkg/shellmatch"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// PowerShellToolName 是 powershell 工具的注册名。
const PowerShellToolName = "powershell"

const powershellDescription = `Execute a PowerShell script on Windows (pwsh preferred, powershell.exe fallback).
The script is materialized to a UTF-8 BOM .ps1 file and run with -NoProfile -NonInteractive -ExecutionPolicy Bypass.
On non-Windows platforms this tool reports unavailable.
A non-zero exit code returns normally with an "Exit code: N" note appended; timeouts are reported as errors.`

var powershellSchema = &tool.JSONSchema{
	Type: "object",
	Properties: map[string]any{
		"command": map[string]any{
			"type":        "string",
			"description": "PowerShell script to execute. Materialized to a .ps1 file; multiline scripts are supported.",
		},
		"timeout": map[string]any{
			"type":        "number",
			"description": "Optional timeout in seconds (defaults to 600, caps at 3600).",
		},
		"workdir": map[string]any{
			"type":        "string",
			"description": "Optional working directory relative to the sandbox root.",
		},
	},
	Required: []string{"command"},
}

// PowerShellTool executes PowerShell scripts, reusing the bash tool's
// materialize-timeout-allowlist infrastructure with a PowerShell interpreter.
type PowerShellTool struct {
	policy    sandbox.FileSystemPolicy
	validator *bashCommandValidator

	root    string
	timeout time.Duration
}

// NewPowerShellToolWithRoot builds a PowerShell tool rooted at the directory.
func NewPowerShellToolWithRoot(root string) *PowerShellTool {
	resolved := resolveRoot(root)
	return &PowerShellTool{
		policy:    sandbox.NewFileSystemAllowList(resolved),
		validator: newBashCommandValidator(),

		root:    resolved,
		timeout: defaultBashTimeout,
	}
}

// NewPowerShellToolWithSandbox builds a PowerShell tool with a custom sandbox.
func NewPowerShellToolWithSandbox(root string, policy sandbox.FileSystemPolicy) *PowerShellTool {
	resolved := resolveRoot(root)
	return &PowerShellTool{
		policy:    policy,
		validator: newBashCommandValidator(),

		root:    resolved,
		timeout: defaultBashTimeout,
	}
}

// SetCommandAllowlist 设置 PS 命令白名单，语义与 BashTool 同（nil = 不启用）。
// 段切分与匹配复用 shellmatch（与 permissions.deny 同一匹配器）。
func (p *PowerShellTool) SetCommandAllowlist(patterns []string) {
	if p == nil || p.validator == nil {
		return
	}
	p.validator.SetAllowlist(patterns)
}

// AllowShellMetachars 放行多行与元字符：PS 脚本按整段物化执行，等价 bash
// 的 CLI 模式契约（默认单行，宿主显式开放后多行可用）。
func (p *PowerShellTool) AllowShellMetachars(allow bool) {
	if p == nil || p.validator == nil {
		return
	}
	p.validator.AllowShellMetachars(allow)
}

// SetCommandLimits 覆盖命令长度与段数上限，语义与 BashTool 同。
func (p *PowerShellTool) SetCommandLimits(maxBytes, maxArgs int) {
	if p == nil || p.validator == nil {
		return
	}
	p.validator.SetMaxCommandBytes(maxBytes)
	p.validator.SetMaxArgs(maxArgs)
}

func (p *PowerShellTool) Name() string { return PowerShellToolName }

func (p *PowerShellTool) Description() string { return powershellDescription }

func (p *PowerShellTool) Schema() *tool.JSONSchema { return powershellSchema }

func (p *PowerShellTool) Metadata() tool.Metadata {
	return tool.Metadata{IsDestructive: true}
}

// powershellResolver 测试接缝：返回解释器路径与错误（非 Windows 恒报不可用）。
var powershellResolver = resolvePowerShellExecutable

// resolvePowerShellExecutable 解析 PowerShell 解释器：pwsh 优先（PowerShell 7+），
// 回落 Windows 内置 powershell.exe；非 Windows 报明确不可用。
func resolvePowerShellExecutable() (string, error) {
	if runtime.GOOS != "windows" {
		return "", fmt.Errorf("powershell tool is only available on windows (current platform: %s)", runtime.GOOS)
	}
	for _, name := range []string{"pwsh.exe", "pwsh", "powershell.exe"} {
		if path, err := exec.LookPath(name); err == nil {
			return path, nil
		}
	}
	return "", errors.New("powershell executable not found (expected pwsh or powershell.exe on PATH)")
}

// powershellMaterializeScript 把脚本物化为带 UTF-8 BOM 的 .ps1：Windows
// PowerShell 5.1 对无 BOM 文件按 ANSI 解析，中文会乱码；BOM 是唯一可靠
// 的编码声明通道。换行归一复用 bash 的 normalizeBashNewlines。
func powershellMaterializeScript(command string) (string, func(), error) {
	payload := normalizeBashNewlines(command)
	if !strings.HasSuffix(payload, "\n") {
		payload += "\n"
	}
	body := append([]byte{0xEF, 0xBB, 0xBF}, []byte(payload)...)
	f, err := os.CreateTemp("", "agentsdk-powershell-*.ps1")
	if err != nil {
		return "", nil, fmt.Errorf("create powershell script: %w", err)
	}
	path := f.Name()
	_, writeErr := f.Write(body)
	closeErr := f.Close()
	if writeErr != nil || closeErr != nil {
		_ = os.Remove(path)
		return "", nil, fmt.Errorf("write powershell script %s: %w", path, errors.Join(writeErr, closeErr))
	}
	return path, func() { _ = os.Remove(path) }, nil
}

func (p *PowerShellTool) Execute(ctx context.Context, params map[string]interface{}) (*tool.ToolResult, error) {
	if ctx == nil {
		return nil, errors.New("context is nil")
	}
	if p == nil || p.validator == nil {
		return nil, errors.New("powershell tool is not initialised")
	}
	// 非 Windows 在校验前短路：明确的不可用语义优先于参数诊断。
	psPath, err := powershellResolver()
	if err != nil {
		return nil, err
	}
	command, err := extractCommand(params)
	if err != nil {
		return nil, err
	}
	if err := p.validator.Validate(command); err != nil {
		return nil, err
	}
	workdir, err := p.resolveWorkdir(params)
	if err != nil {
		return nil, err
	}
	timeout, err := p.resolveTimeout(params)
	if err != nil {
		return nil, err
	}

	execCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		execCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	scriptPath, cleanupScript, err := powershellMaterializeScript(command)
	if err != nil {
		return nil, err
	}
	defer cleanupScript()

	cmd := exec.CommandContext(execCtx, psPath, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", scriptPath)
	cmd.Dir = workdir

	var outBuf strings.Builder
	cmd.Stdout = &limitWriter{w: &outBuf, limit: maxBashOutputLen}
	cmd.Stderr = &limitWriter{w: &outBuf, limit: maxBashOutputLen}

	start := time.Now()
	runErr := cmd.Run()
	duration := time.Since(start)

	exitCode := bashExitCode(runErr)
	output := outBuf.String()

	data := map[string]interface{}{
		"workdir":     workdir,
		"duration_ms": duration.Milliseconds(),
		"timeout_ms":  timeout.Milliseconds(),
		"exit_code":   exitCode,
	}
	result := &tool.ToolResult{
		Success: runErr == nil,
		Output:  output,
		Data:    data,
	}
	if runErr != nil {
		if execCtx.Err() != nil {
			if errors.Is(execCtx.Err(), context.Canceled) {
				return result, fmt.Errorf("command canceled: %w", execCtx.Err())
			}
			return result, fmt.Errorf("command timeout after %s", timeout)
		}
		if exitCode > 0 {
			result.Success = true
			result.Output = appendExitCodeNote(output, exitCode)
			return result, nil
		}
		return result, fmt.Errorf("command failed: %w", runErr)
	}
	return result, nil
}

func (p *PowerShellTool) resolveWorkdir(params map[string]interface{}) (string, error) {
	dir := p.root
	if raw, ok := params["workdir"]; ok && raw != nil {
		value, err := coerceString(raw)
		if err != nil {
			return "", fmt.Errorf("workdir must be string: %w", err)
		}
		value = strings.TrimSpace(value)
		if value != "" {
			dir = value
		}
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(p.root, dir)
	}
	dir = filepath.Clean(dir)
	if p.policy != nil {
		if err := p.policy.Validate(dir); err != nil {
			return "", err
		}
	}
	info, err := os.Stat(dir)
	if err != nil {
		return "", fmt.Errorf("workdir stat: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("workdir %s is not a directory", dir)
	}
	return dir, nil
}

func (p *PowerShellTool) resolveTimeout(params map[string]interface{}) (time.Duration, error) {
	timeout := p.timeout
	raw, ok := params["timeout"]
	if !ok || raw == nil {
		return timeout, nil
	}
	dur, err := durationFromParam(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid timeout: %w", err)
	}
	if dur == 0 {
		return timeout, nil
	}
	if dur > maxBashTimeout {
		dur = maxBashTimeout
	}
	return dur, nil
}

// limitWriter 是输出上限截断 writer：超出上限后丢弃后续字节（PS 前台路径
// 不做磁盘溢写，对齐 bash 的 maxBashOutputLen 内存阈值即可）。
type limitWriter struct {
	w       *strings.Builder
	limit   int
	written int
}

func (l *limitWriter) Write(buf []byte) (int, error) {
	if l.written >= l.limit {
		return len(buf), nil
	}
	remain := l.limit - l.written
	if len(buf) > remain {
		l.w.Write(buf[:remain])
		l.written = l.limit
		return len(buf), nil
	}
	l.w.Write(buf)
	l.written += len(buf)
	return len(buf), nil
}

// bashAllowlistMatches 由 bash.go 提供；PS 白名单复用同一段匹配语义。
var _ = shellmatch.Compile
