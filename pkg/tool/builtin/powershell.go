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
	// childEnvAllowlist 非空时子进程环境按名单过滤（票 08 / GA-S4-15，
	// 语义与 BashTool 同：凭据不得经 Get-ChildItem Env: 直读）。
	childEnvAllowlist []string
	// networkProxy 非空时子进程环境注入 HTTP(S)_PROXY（票 08，与 bash 同面）。
	networkProxy string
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

// SetChildEnvAllowlist 设置 PS 子进程环境白名单，语义与 BashTool 同
// （nil = 不启用）。复用 bash 的过滤实现（bashChildEnv，系统必需变量底座）。
func (p *PowerShellTool) SetChildEnvAllowlist(names []string) {
	if p == nil {
		return
	}
	filtered := make([]string, 0, len(names))
	for _, n := range names {
		n = strings.ToUpper(strings.TrimSpace(n))
		if n != "" {
			filtered = append(filtered, n)
		}
	}
	p.childEnvAllowlist = filtered
}

// SetNetworkProxy 注入出网代理地址（票 08，与 BashTool.SetNetworkProxy 同语义）。
func (p *PowerShellTool) SetNetworkProxy(addr string) {
	if p == nil {
		return
	}
	p.networkProxy = strings.TrimSpace(addr)
}

func (p *PowerShellTool) Name() string { return PowerShellToolName }

func (p *PowerShellTool) Description() string { return powershellDescription }

func (p *PowerShellTool) Schema() *tool.JSONSchema { return powershellSchema }

func (p *PowerShellTool) Metadata() tool.Metadata {
	return tool.Metadata{IsDestructive: true}
}

// powershellResolver 测试接缝：返回解释器路径与错误（非 Windows 恒报不可用）。
var powershellResolver = resolvePowerShellExecutable

// powershellEnvOverride 允许部署方显式指定 pwsh 路径，优先级最高。
const powershellEnvOverride = "AGENTSDK_PWSH_EXECUTABLE"

// powerShellExtraCandidates 供测试注入额外候选，生产代码不使用。
var powerShellExtraCandidates []string

// resolvePowerShellExecutable 解析 PowerShell 解释器（票 08 / GA-S4-16）：
// 绝不做 PATH 搜索——PATH 下被投放的同名 exe 会被 LookPath 命中（与 bash
// 解析器同一条铁律）。候选固定为 Windows 已知安装位置（Program Files 下
// PowerShell 7+ 与系统内置 powershell.exe），存在性以文件系统为准；
// AGENTSDK_PWSH_EXECUTABLE 覆盖优先。非 Windows 报明确不可用。
func resolvePowerShellExecutable() (string, error) {
	if runtime.GOOS != "windows" {
		return "", fmt.Errorf("powershell tool is only available on windows (current platform: %s)", runtime.GOOS)
	}
	if p := strings.TrimSpace(os.Getenv(powershellEnvOverride)); p != "" {
		return p, nil
	}
	var candidates []string
	for _, env := range []string{"ProgramFiles", "ProgramFiles(x86)"} {
		if base := os.Getenv(env); base != "" {
			candidates = append(candidates, filepath.Join(base, "PowerShell", "7", "pwsh.exe"))
		}
	}
	if local := os.Getenv("LOCALAPPDATA"); local != "" {
		candidates = append(candidates, filepath.Join(local, "Microsoft", "WindowsApps", "pwsh.exe"))
	}
	// 测试注入候选排在固定候选之前（生产为空，不影响实际候选顺序）。
	candidates = append(candidates, powerShellExtraCandidates...)
	candidates = append(candidates,
		`C:\Program Files\PowerShell\7\pwsh.exe`,
		`C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe`,
	)
	for _, c := range candidates {
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			// 票 16：MSIX AppExecutionAlias stub 是 0 字节 reparse 点，
			// Stat 成功但执行必败——跳过占位候选，继续尝试下一个。
			if fileIsExecutablePlaceholder(c, info.Size()) {
				continue
			}
			return c, nil
		}
	}
	return "", errors.New("powershell executable not found (expected pwsh 7 under Program Files or Windows built-in powershell.exe; set AGENTSDK_PWSH_EXECUTABLE to override)")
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
	// 票 08 / GA-S4-15：环境白名单 + 出网代理与 bash 同一构造函数
	// （bashChildEnv 含系统必需变量底座与 PYTHONIOENCODING 兜底）。
	env := bashChildEnv(os.Environ(), p.childEnvAllowlist)
	if p.networkProxy != "" {
		env = bashAppendEnv(env,
			"HTTP_PROXY="+p.networkProxy,
			"HTTPS_PROXY="+p.networkProxy,
			"http_proxy="+p.networkProxy,
			"https_proxy="+p.networkProxy,
			"NO_PROXY=localhost,127.0.0.1,::1",
			"no_proxy=localhost,127.0.0.1,::1",
		)
	}
	cmd.Env = env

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
	// 票 02-c：cwd 段句柄化（同 bash ensureDirectory 口径）。
	if op, ok := p.policy.(sandbox.OpenValidatedPolicy); ok {
		fh, err := op.OpenValidated(dir, true)
		if err != nil {
			return "", err
		}
		info, serr := fh.Stat()
		fh.Close()
		if serr != nil {
			return "", fmt.Errorf("workdir stat: %w", serr)
		}
		if !info.IsDir() {
			return "", fmt.Errorf("workdir %s is not a directory", dir)
		}
		return dir, nil
	}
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
