package toolbuiltin

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/lzq70112/agentsdk-go/pkg/middleware"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
	"github.com/lzq70112/agentsdk-go/pkg/shellmatch"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

const (
	defaultBashTimeout = 10 * time.Minute
	maxBashTimeout     = 60 * time.Minute
	maxBashOutputLen   = 30000
	// defaultBashMaxDiskOutput 磁盘输出上限：输出累计超限时杀树止损、已产出
	// 内容保留在盘（对齐 comate 的 100MB 防炸盘保护），env 可覆盖。
	defaultBashMaxDiskOutput = 100 * 1024 * 1024
	bashDescript = `
	Execute a bash command with a configurable timeout.
	Prefer dedicated file tools (read/write/edit/glob/grep) over shell pipelines.
	Before any delete or move, verify that the resolved absolute target path is the intended one; never run it against a computed path you have not checked.
	An unset variable expands to an empty string, so guard variables in such paths with ${VAR:?}.
	A non-zero exit code is not a tool failure: the result returns normally with an "Exit code: N" note appended to the output (grep exit 1 = no match, diff exit 1 = differences, scripts use their own codes). Read the output and the note to decide what to do next; do not retry blindly. Timeouts and commands that fail to start are still reported as errors.
	Set run_in_background to true for any command that does not exit on its own: servers, listeners, daemons, dev servers, port forwards, watchers, tail -f, interactive repls, long builds and training jobs. A foreground call blocks the whole turn until the command exits or the timeout hits (up to 60 minutes) — never launch a server in the foreground. The background call returns a job_id immediately; poll job_output for incremental output and stop it with job_stop.
	When the runtime enables promote-on-timeout, a foreground command that hits its timeout is promoted to a background job (returns a job_id and the output produced so far) instead of being killed.
	`
)

var (
	bashGetwd       = os.Getwd
	bashFilepathAbs = filepath.Abs

	bashFileClose = func(f *os.File) error { return f.Close() }

	bashRandRead = rand.Read

	// bashMaxDiskOutputEnv 覆盖磁盘输出上限（字节，正整数），无设置时用默认。
	bashMaxDiskOutputEnv = "AGENTSDK_BASH_MAX_OUTPUT_BYTES"

	// bashPromoteOnTimeoutEnv 开启前台超时转后台（"1"/"true"/"yes"/"on"），
	// 默认关闭——宿主按需渐进启用，默认超时行为与历史版本一致。
	bashPromoteOnTimeoutEnv = "AGENTSDK_BASH_PROMOTE_ON_TIMEOUT"
)

var bashSchema = &tool.JSONSchema{
	Type: "object",
	Properties: map[string]interface{}{
		"command": map[string]interface{}{
			"type":        "string",
			"description": "Command string to execute. Shell metacharacters are rejected by default unless explicitly enabled by the runtime.",
		},
		"timeout": map[string]interface{}{
			"type":        "number",
			"description": "Optional timeout in seconds (defaults to 600, caps at 3600).",
		},
		"workdir": map[string]interface{}{
			"type":        "string",
			"description": "Optional working directory relative to the sandbox root.",
		},
		"run_in_background": map[string]interface{}{
			"type":        "boolean",
			"description": "Run the command in the background: returns a job_id immediately; read incremental output with job_output and stop with job_stop. Background jobs ignore the default timeout unless timeout is set explicitly.",
		},
	},
	Required: []string{"command"},
}

// BashTool executes validated commands using bash within a sandbox.
type BashTool struct {
	policy    sandbox.FileSystemPolicy
	validator *bashCommandValidator

	root    string
	timeout time.Duration

	outputThresholdBytes int
	diskLimitBytes       int64
	promoteOnTimeout     bool
	jobs                 *bashJobRegistry
	openPipes            func(*exec.Cmd) (io.ReadCloser, io.ReadCloser, error)
	// childEnvAllowlist 非空时 bash 子进程环境按名单过滤（nil/空 = 全量继承）。
	childEnvAllowlist []string
}

// SetCommandAllowlist 设置 bash 命令白名单。语义：
//   - nil（未配置）= 不启用白名单，命令校验保持旧行为（灰度期兜底）；
//   - 非空（含空切片）= 启用，命令必须命中至少一条模式（段级全命中）才放行，
//     空切片即全禁。
//
// 模式语法与 permissions.deny 的 Bash selector 一致（"dws:*" 前缀 /
// "docker ps" 精确 / "docker * ps" 通配），匹配语义见 pkg/shellmatch。
// 启用后引号外的命令替换/进程替换（$(..)/`..`/<(..)）与变量间接执行恒拒绝。
func (b *BashTool) SetCommandAllowlist(patterns []string) {
	if b == nil || b.validator == nil {
		return
	}
	b.validator.SetAllowlist(patterns)
}

// SetChildEnvAllowlist 设置 bash 子进程环境白名单：非空时子进程环境仅保留
// 名单内变量（外加系统必需项），封死模型经 printenv/env 直读宿主凭据的通道；
// nil/空 = 保持旧行为（全量继承宿主环境）。运行期设置对后续命令生效。
func (b *BashTool) SetChildEnvAllowlist(names []string) {
	if b == nil {
		return
	}
	filtered := make([]string, 0, len(names))
	for _, n := range names {
		n = strings.ToUpper(strings.TrimSpace(n))
		if n != "" {
			filtered = append(filtered, n)
		}
	}
	b.childEnvAllowlist = filtered
}

// childEnv 按白名单配置构造子进程环境：未配置时全量继承，配置时过滤。
func (b *BashTool) childEnv(env []string) []string {
	if b == nil {
		return bashChildEnv(env, nil)
	}
	return bashChildEnv(env, b.childEnvAllowlist)
}

// NewBashTool builds a BashTool rooted at the current directory.
func NewBashTool() *BashTool {
	return NewBashToolWithRoot("")
}

// NewBashToolWithRoot builds a BashTool rooted at the provided directory.
func NewBashToolWithRoot(root string) *BashTool {
	resolved := resolveRoot(root)
	return &BashTool{
		policy:    sandbox.NewFileSystemAllowList(resolved),
		validator: newBashCommandValidator(),

		root:    resolved,
		timeout: defaultBashTimeout,

		outputThresholdBytes: maxBashOutputLen,
		diskLimitBytes:       bashDiskLimitFromEnv(),
		promoteOnTimeout:     bashPromoteOnTimeoutFromEnv(),
		jobs:                 newBashJobRegistry(),
	}
}

// NewBashToolWithSandbox builds a BashTool with a custom sandbox.
// Used when sandbox needs to be pre-configured (e.g., disabled mode).
func NewBashToolWithSandbox(root string, policy sandbox.FileSystemPolicy) *BashTool {
	resolved := resolveRoot(root)
	return &BashTool{
		policy:    policy,
		validator: newBashCommandValidator(),

		root:    resolved,
		timeout: defaultBashTimeout,

		outputThresholdBytes: maxBashOutputLen,
		diskLimitBytes:       bashDiskLimitFromEnv(),
		promoteOnTimeout:     bashPromoteOnTimeoutFromEnv(),
		jobs:                 newBashJobRegistry(),
	}
}

// SetOutputThresholdBytes controls when output is spooled to disk.
func (b *BashTool) SetOutputThresholdBytes(threshold int) {
	if b == nil {
		return
	}
	b.outputThresholdBytes = threshold
}

func (b *BashTool) effectiveOutputThresholdBytes() int {
	if b == nil || b.outputThresholdBytes <= 0 {
		return maxBashOutputLen
	}
	return b.outputThresholdBytes
}

// SetMaxDiskOutputBytes 覆盖磁盘输出上限（字节，>0 生效；0 恢复默认来源）。
// 输出累计超限时整树终止命令止损，已产出内容保留在盘随错误报告路径。
func (b *BashTool) SetMaxDiskOutputBytes(limit int64) {
	if b == nil {
		return
	}
	b.diskLimitBytes = limit
}

func (b *BashTool) effectiveMaxDiskOutputBytes() int64 {
	if b == nil {
		return defaultBashMaxDiskOutput
	}
	if b.diskLimitBytes > 0 {
		return b.diskLimitBytes
	}
	if v := bashDiskLimitFromEnv(); v > 0 {
		return v
	}
	return defaultBashMaxDiskOutput
}

func bashDiskLimitFromEnv() int64 {
	raw := strings.TrimSpace(os.Getenv(bashMaxDiskOutputEnv))
	if raw == "" {
		return 0
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v <= 0 {
		return 0
	}
	return v
}

// SetPromoteOnTimeout 开启前台超时转后台：超时不杀树，命令转后台 job 继续
// 跑并返回 jobId+已有输出（默认关闭，超时行为与现状一致）。
func (b *BashTool) SetPromoteOnTimeout(enable bool) {
	if b == nil {
		return
	}
	b.promoteOnTimeout = enable
}

func bashPromoteOnTimeoutFromEnv() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(bashPromoteOnTimeoutEnv))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// SetCommandLimits overrides the maximum command length (bytes) and argument count
// enforced by the security validator. Use this for code-generation scenarios where
// agents write files via bash heredocs or long cat commands.
func (b *BashTool) SetCommandLimits(maxBytes, maxArgs int) {
	if b != nil && b.validator != nil {
		b.validator.SetMaxCommandBytes(maxBytes)
		b.validator.SetMaxArgs(maxArgs)
	}
}

// AllowShellMetachars enables shell pipes and metacharacters (CLI mode).
func (b *BashTool) AllowShellMetachars(allow bool) {
	if b != nil && b.validator != nil {
		b.validator.AllowShellMetachars(allow)
	}
}

func (b *BashTool) Name() string { return "bash" }

func (b *BashTool) Description() string {
	return bashDescript
}

func (b *BashTool) Schema() *tool.JSONSchema { return bashSchema }

func (b *BashTool) Metadata() tool.Metadata {
	return tool.Metadata{IsDestructive: true}
}

func (b *BashTool) Execute(ctx context.Context, params map[string]interface{}) (*tool.ToolResult, error) {
	if ctx == nil {
		return nil, errors.New("context is nil")
	}
	if b == nil || b.validator == nil {
		return nil, errors.New("bash tool is not initialised")
	}
	command, err := extractCommand(params)
	if err != nil {
		return nil, err
	}
	if err := b.validator.Validate(command); err != nil {
		return nil, err
	}
	workdir, err := b.resolveWorkdir(params)
	if err != nil {
		return nil, err
	}
	timeout, err := b.resolveTimeout(params)
	if err != nil {
		return nil, err
	}

	// 后台执行：启动即返回 jobId，命令生命周期与主 runtime 绑定（Close 时
	// 整树终止全部在跑 job），不受默认超时约束（显式传 timeout 才生效）。
	if bashRunInBackground(params) {
		return b.executeBackground(ctx, command, workdir, params)
	}

	// 超时转后台（默认关闭）：命令以后台 job 形态执行，同步等待到超时点——
	// 超时不杀树而是转注册表继续跑，返回 jobId+已有输出。
	if b.promoteOnTimeout && timeout > 0 {
		return b.executeWithPromotion(ctx, command, workdir, timeout)
	}

	execCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		execCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	// 命令物化为临时脚本执行：多行（heredoc/续行）与超长脚本不再受命令行
	// 转义与 Windows CreateProcess 32K 上限限制；validator 已作用于原始命令。
	scriptPath, cleanupScript, err := bashMaterializeScript(command)
	if err != nil {
		return nil, err
	}
	defer cleanupScript()

	// bash 路径经三段式解析（候选 → 探活 → 缓存），Windows 上绝不 PATH
	// 搜 bash（WSL stub 陷阱）。解析结果进程级缓存，此处调用零成本。
	bashPath, _ := ResolveBashExecutable()
	cmd := exec.CommandContext(execCtx, bashPath, scriptPath)
	cmd.Env = b.childEnv(os.Environ())
	cmd.Dir = workdir

	// 超时/取消整树终止：Cancel 钩子对整组（Unix 进程组）或整树（Windows
	// taskkill /T）终止 bash 及其全部后代；WaitDelay 兜底树杀未竟的场景——
	// 后代继承的管道写端不再挂死 Wait。软杀宽限期内 Wait 正常等待组退出。
	bashConfigureProcessGroup(cmd)
	cmd.Cancel = func() error {
		_ = bashKillProcessTree(cmd.Process)
		return nil
	}
	cmd.WaitDelay = 5 * time.Second

	sessionDir := filepath.Join(bashOutputBaseDir(), sanitizePathComponent(bashSessionID(ctx)))
	spool := newBashOutputSpool(b.effectiveOutputThresholdBytes(), sessionDir)
	defer spool.cleanup()
	cmd.Stdout = spool.StdoutWriter()
	cmd.Stderr = spool.StderrWriter()

	diskLimit := b.effectiveMaxDiskOutputBytes()
	stopWatch := spool.watchDiskLimit(execCtx, func() { _ = bashKillProcessTree(cmd.Process) }, diskLimit)

	start := time.Now()
	runErr := cmd.Run()
	stopWatch()
	duration := time.Since(start)

	output, outputFile, spoolErr := spool.Finalize()

	exitCode := bashExitCode(runErr)

	data := map[string]interface{}{
		"workdir":     workdir,
		"duration_ms": duration.Milliseconds(),
		"timeout_ms":  timeout.Milliseconds(),
		"exit_code":   exitCode,
	}
	if outputFile != "" {
		data["output_file"] = outputFile
	}
	if spoolErr != nil {
		data["spool_error"] = spoolErr.Error()
	}

	result := &tool.ToolResult{
		Success: runErr == nil,
		Output:  output,
		Data:    data,
	}

	if spool.overflow.Load() {
		// 磁盘上限触发：watcher 已整树终止命令，输出按失败处理并报告已
		// 落盘路径（优先于超时/取消/非零退出判定——根因是输出失控）。
		return result, fmt.Errorf("command output exceeded disk limit of %d bytes; persisted output: %s", diskLimit, outputFile)
	}

	if runErr != nil {
		if execCtx.Err() != nil {
			// 超时与用户取消按失败处理（树杀已完成，无残留进程）；强杀产生
			// 的非零退出码/信号不得落入下方非零退出语义，否则取消会被当成
			// 正常结果返回。WaitDelay 兜底触发的 ErrWaitDelay 同理归入此路径。
			if errors.Is(execCtx.Err(), context.Canceled) {
				return result, fmt.Errorf("command canceled: %w", execCtx.Err())
			}
			return result, fmt.Errorf("command timeout after %s", timeout)
		}
		// 非零退出码全量统一（对齐 Claude Code）：POSIX 的非零只表示「有话
		// 要说」，各命令语义无法在代码侧枚举，判断权交模型——正常返回并在
		// 输出末尾标注退出码。仅超时（上方）与取不到可靠退出码（exitCode < 0）
		// 保留 error 路径。
		if exitCode > 0 {
			result.Success = true
			result.Output = appendExitCodeNote(output, exitCode)
			return result, nil
		}
		return result, fmt.Errorf("command failed: %w", runErr)
	}
	return result, nil
}

func (b *BashTool) resolveWorkdir(params map[string]interface{}) (string, error) {
	dir := b.root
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
		dir = filepath.Join(b.root, dir)
	}
	dir = filepath.Clean(dir)
	return b.ensureDirectory(dir)
}

func (b *BashTool) ensureDirectory(path string) (string, error) {
	if b.policy != nil {
		if err := b.policy.Validate(path); err != nil {
			return "", err
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("workdir stat: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("workdir %s is not a directory", path)
	}
	return path, nil
}

func (b *BashTool) resolveTimeout(params map[string]interface{}) (time.Duration, error) {
	timeout := b.timeout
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

func extractCommand(params map[string]interface{}) (string, error) {
	if params == nil {
		return "", errors.New("params is nil")
	}
	raw, ok := params["command"]
	if !ok {
		// 提供更详细的错误信息帮助调试
		keys := make([]string, 0, len(params))
		for k := range params {
			keys = append(keys, k)
		}
		if len(keys) == 0 {
			return "", errors.New("command is required (params is empty)")
		}
		return "", fmt.Errorf("command is required (got params with keys: %v)", keys)
	}
	cmd, err := coerceString(raw)
	if err != nil {
		return "", fmt.Errorf("command must be string: %w", err)
	}
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return "", errors.New("command cannot be empty")
	}
	return cmd, nil
}

func coerceString(value interface{}) (string, error) {
	switch v := value.(type) {
	case string:
		return v, nil
	case json.Number:
		return v.String(), nil
	case fmt.Stringer:
		return v.String(), nil
	case []byte:
		return string(v), nil
	default:
		return "", fmt.Errorf("expected string got %T", value)
	}
}

func durationFromParam(value interface{}) (time.Duration, error) {
	switch v := value.(type) {
	case time.Duration:
		if v < 0 {
			return 0, errors.New("duration cannot be negative")
		}
		return v, nil
	case float64:
		return secondsToDuration(v)
	case float32:
		return secondsToDuration(float64(v))
	case int:
		return secondsToDuration(float64(v))
	case int64:
		return secondsToDuration(float64(v))
	case uint:
		return secondsToDuration(float64(v))
	case uint64:
		return secondsToDuration(float64(v))
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return 0, err
		}
		return secondsToDuration(f)
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return 0, nil
		}
		if strings.ContainsAny(trimmed, "hms") {
			return time.ParseDuration(trimmed)
		}
		f, err := strconv.ParseFloat(trimmed, 64)
		if err != nil {
			return 0, err
		}
		return secondsToDuration(f)
	default:
		return 0, fmt.Errorf("unsupported duration type %T", value)
	}
}

func secondsToDuration(seconds float64) (time.Duration, error) {
	if seconds < 0 {
		return 0, errors.New("duration cannot be negative")
	}
	return time.Duration(seconds * float64(time.Second)), nil
}

func combineOutput(stdout, stderr string) string {
	stdout = strings.TrimRight(stdout, "\r\n")
	stderr = strings.TrimRight(stderr, "\r\n")
	switch {
	case stdout == "" && stderr == "":
		return ""
	case stdout == "":
		return stderr
	case stderr == "":
		return stdout
	default:
		return stdout + "\n" + stderr
	}
}

func resolveRoot(dir string) string {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		if cwd, err := bashGetwd(); err == nil {
			trimmed = cwd
		} else {
			trimmed = "."
		}
	}
	if abs, err := bashFilepathAbs(trimmed); err == nil {
		return abs
	}
	return filepath.Clean(trimmed)
}

type bashOutputSpool struct {
	threshold  int
	dir        string
	outputPath string

	stdoutFile *os.File
	stderrFile *os.File
	stdoutPath string
	stderrPath string

	initErr  error
	overflow atomic.Bool
}

// newBashOutputSpool 直写 fd：构造即建两路临时文件，stdout/stderr 由 exec
// 直传（无 pipe、无 copy goroutine、零内存缓冲），磁盘上限保护因此成立。
// 建档失败不报错、记入 initErr，由 Finalize 上抛进 data["spool_error"]。
func newBashOutputSpool(threshold int, sessionDir string) *bashOutputSpool {
	s := &bashOutputSpool{
		threshold:  threshold,
		dir:        sessionDir,
		outputPath: filepath.Join(sessionDir, bashOutputFilename()),
	}
	if err := ensureBashOutputDir(sessionDir); err != nil {
		s.initErr = err
		return s
	}
	stdout, err := os.CreateTemp(sessionDir, "stdout-*.tmp")
	if err != nil {
		s.initErr = err
		return s
	}
	s.stdoutFile = stdout
	s.stdoutPath = stdout.Name()
	stderr, err := os.CreateTemp(sessionDir, "stderr-*.tmp")
	if err != nil {
		s.initErr = err
		_ = bashFileClose(stdout)
		_ = os.Remove(s.stdoutPath)
		s.stdoutFile = nil
		s.stdoutPath = ""
		return s
	}
	s.stderrFile = stderr
	s.stderrPath = stderr.Name()
	return s
}

// StdoutWriter/StderrWriter 返回 *os.File（exec 直传 fd）。未建档时退化为
// io.Discard，输出丢弃但命令照常执行，错误经 data["spool_error"] 上报。
func (s *bashOutputSpool) StdoutWriter() io.Writer {
	if s == nil || s.stdoutFile == nil {
		return io.Discard
	}
	return s.stdoutFile
}

func (s *bashOutputSpool) StderrWriter() io.Writer {
	if s == nil || s.stderrFile == nil {
		return io.Discard
	}
	return s.stderrFile
}

// Append 供 StreamExecute 逐行写入（Execute 走直写 fd 不经此方法）。
func (s *bashOutputSpool) Append(text string, isStderr bool) error {
	if s == nil {
		return nil
	}
	f := s.stdoutFile
	if isStderr {
		f = s.stderrFile
	}
	if f == nil {
		return nil
	}
	_, err := f.WriteString(text)
	return err
}

// watchFileLimit 轮询 files 落盘体量，合计超限即置 overflow 并调用 kill
// 整树止损；已产出内容留在盘上由调用方收尾。返回 stop 供结束后停表。
// Stat 只读元数据，不动共享打开描述的写偏移（fork 继承的 fd 不受干扰）。
func watchFileLimit(ctx context.Context, files []*os.File, kill func(), limit int64, overflow *atomic.Bool) (stop func()) {
	if limit <= 0 || overflow == nil {
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				var total int64
				for _, f := range files {
					if f == nil {
						continue
					}
					if info, err := f.Stat(); err == nil {
						total += info.Size()
					}
				}
				if total > limit {
					overflow.Store(true)
					if kill != nil {
						kill()
					}
					return
				}
			}
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(done) }) }
}

// watchDiskLimit 轮询两路输出落盘体量，超限即置 overflow 并整树终止命令
// 止损；已产出内容留在临时文件，由 Finalize 拼合落盘后随错误报告路径。
func (s *bashOutputSpool) watchDiskLimit(ctx context.Context, kill func(), limit int64) (stop func()) {
	if s == nil {
		return func() {}
	}
	return watchFileLimit(ctx, []*os.File{s.stdoutFile, s.stderrFile}, kill, limit, &s.overflow)
}

// cleanup 兜底：正常路径 Finalize 已关文件并删临时文件；这里覆盖未走到
// Finalize 的提前返回（如 cmd.Start 失败），防临时文件泄漏。
func (s *bashOutputSpool) cleanup() {
	if s == nil {
		return
	}
	_ = s.closeFiles()
	s.removeTempFiles()
}

// Finalize 按体量收尾：总量 ≤ threshold 读回合并文本（无引用）；超限或
// overflow 流式拼合到 outputPath 返回引用。内容语义与内存版 combineOutput
// 一致（去尾部换行、单换行分隔）。
func (s *bashOutputSpool) Finalize() (output string, outputPath string, err error) {
	if s == nil {
		return "", "", nil
	}
	if s.initErr != nil {
		return "", "", s.initErr
	}
	defer s.removeTempFiles()
	defer func() { err = errors.Join(err, s.closeFiles()) }()

	if s.overflow.Load() {
		path, perr := s.persistCombined()
		if perr != nil {
			return "", "", perr
		}
		return formatBashOutputReference(path), path, nil
	}

	if s.totalSize() <= int64(s.threshold) {
		stdoutText, rerr := s.readAll(s.stdoutFile)
		if rerr != nil {
			return "", "", rerr
		}
		stderrText, rerr := s.readAll(s.stderrFile)
		if rerr != nil {
			return "", "", rerr
		}
		return combineOutput(stdoutText, stderrText), "", nil
	}

	path, perr := s.persistCombined()
	if perr != nil {
		return "", "", perr
	}
	return formatBashOutputReference(path), path, nil
}

func (s *bashOutputSpool) closeFiles() error {
	var errs []error
	for _, f := range []*os.File{s.stdoutFile, s.stderrFile} {
		if f == nil {
			continue
		}
		if err := bashFileClose(f); err != nil {
			errs = append(errs, err)
		}
	}
	s.stdoutFile = nil
	s.stderrFile = nil
	return errors.Join(errs...)
}

func (s *bashOutputSpool) removeTempFiles() {
	for _, path := range []string{s.stdoutPath, s.stderrPath} {
		if path != "" {
			_ = os.Remove(path)
		}
	}
}

func (s *bashOutputSpool) totalSize() int64 {
	var total int64
	for _, f := range []*os.File{s.stdoutFile, s.stderrFile} {
		if f == nil {
			continue
		}
		if info, err := f.Stat(); err == nil {
			total += info.Size()
		}
	}
	return total
}

func (s *bashOutputSpool) readAll(f *os.File) (string, error) {
	if f == nil {
		return "", nil
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func (s *bashOutputSpool) persistCombined() (string, error) {
	if err := ensureBashOutputDir(s.dir); err != nil {
		return "", err
	}
	out, err := os.OpenFile(s.outputPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return "", err
	}
	perr := s.writeCombined(out)
	cerr := bashFileClose(out)
	if perr != nil || cerr != nil {
		return "", errors.Join(perr, cerr)
	}
	return s.outputPath, nil
}

// writeCombined 流式拼合：stdout 去尾换行 + 单换行分隔 + stderr 去尾换行，
// 全程 io.CopyN 不经内存（体量可达磁盘上限量级）。
func (s *bashOutputSpool) writeCombined(out *os.File) error {
	stdoutSize, err := trimmedFileSize(s.stdoutFile)
	if err != nil {
		return err
	}
	stderrSize, err := trimmedFileSize(s.stderrFile)
	if err != nil {
		return err
	}
	if stdoutSize > 0 {
		if _, err := copyFrom(out, s.stdoutFile, stdoutSize); err != nil {
			return err
		}
	}
	if stdoutSize > 0 && stderrSize > 0 {
		if _, err := out.WriteString("\n"); err != nil {
			return err
		}
	}
	if stderrSize > 0 {
		if _, err := copyFrom(out, s.stderrFile, stderrSize); err != nil {
			return err
		}
	}
	return nil
}

func copyFrom(out *os.File, src *os.File, size int64) (int64, error) {
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return 0, err
	}
	return io.CopyN(out, src, size)
}

func bashSessionID(ctx context.Context) string {
	const fallback = "default"
	var session string
	if ctx != nil {
		if st, ok := ctx.Value(model.MiddlewareStateKey).(*middleware.State); ok && st != nil {
			if value, ok := st.Values["session_id"]; ok && value != nil {
				if s, err := coerceString(value); err == nil {
					session = s
				}
			}
			if session == "" {
				if value, ok := st.Values["trace.session_id"]; ok && value != nil {
					if s, err := coerceString(value); err == nil {
						session = s
					}
				}
			}
		}
		if session == "" {
			if value, ok := ctx.Value(middleware.TraceSessionIDContextKey).(string); ok {
				session = value
			} else if value, ok := ctx.Value(middleware.SessionIDContextKey).(string); ok {
				session = value
			}
		}
	}
	session = strings.TrimSpace(session)
	if session == "" {
		return fallback
	}
	return session
}

func sanitizePathComponent(value string) string {
	const fallback = "default"
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return fallback
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	for _, r := range trimmed {
		switch {
		case r >= 'a' && r <= 'z',
			r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9',
			r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	sanitized := strings.Trim(b.String(), "-")
	if sanitized == "" {
		return fallback
	}
	return sanitized
}

func bashOutputFilename() string {
	var randBuf [4]byte
	ts := time.Now().UnixNano()
	if _, err := bashRandRead(randBuf[:]); err == nil {
		return fmt.Sprintf("%d-%s.txt", ts, hex.EncodeToString(randBuf[:]))
	}
	return fmt.Sprintf("%d.txt", ts)
}

func ensureBashOutputDir(dir string) error {
	if strings.TrimSpace(dir) == "" {
		return errors.New("output directory is empty")
	}
	return os.MkdirAll(dir, 0o700)
}

func formatBashOutputReference(path string) string {
	return fmt.Sprintf("[Output saved to: %s]", path)
}

func trimmedFileSize(f *os.File) (int64, error) {
	if f == nil {
		return 0, nil
	}
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	size := info.Size()
	if size == 0 {
		return 0, nil
	}

	const chunkSize int64 = 1024
	offset := size
	trimmed := size

	for offset > 0 {
		readSize := chunkSize
		if readSize > offset {
			readSize = offset
		}
		buf := make([]byte, readSize)
		if _, err := f.ReadAt(buf, offset-readSize); err != nil {
			return 0, err
		}
		i := len(buf) - 1
		for i >= 0 {
			if buf[i] != '\n' && buf[i] != '\r' {
				break
			}
			i--
		}
		trimmed = (offset - readSize) + int64(i+1)
		if i >= 0 {
			break
		}
		offset -= readSize
	}
	return trimmed, nil
}

type bashCommandValidator struct {
	mu sync.RWMutex

	maxCommandBytes int
	maxArgs         int
	allowShellMeta  bool
	// allowPatterns 命令白名单（nil = 未启用；非 nil 空 = 全禁）。
	// 编译好的 shellmatch.Pattern，Validate 时所有段必须命中至少一条。
	allowPatterns []shellmatch.Pattern
	allowEnabled  bool
}

func newBashCommandValidator() *bashCommandValidator {
	return &bashCommandValidator{
		maxCommandBytes: 32768,
		maxArgs:         512,
		allowShellMeta:  false,
	}
}

// SetAllowlist 编译并装载命令白名单。nil = 关闭白名单；非 nil（含空切片）
// = 启用，空切片即全禁。
func (v *bashCommandValidator) SetAllowlist(patterns []string) {
	if v == nil {
		return
	}
	compiled := make([]shellmatch.Pattern, 0, len(patterns))
	for _, p := range patterns {
		p = strings.TrimSpace(p)
		if p != "" {
			compiled = append(compiled, shellmatch.Compile(p))
		}
	}
	v.mu.Lock()
	v.allowPatterns = compiled
	v.allowEnabled = patterns != nil
	v.mu.Unlock()
}

func (v *bashCommandValidator) SetMaxCommandBytes(n int) {
	if v == nil {
		return
	}
	v.mu.Lock()
	v.maxCommandBytes = n
	v.mu.Unlock()
}

func (v *bashCommandValidator) SetMaxArgs(n int) {
	if v == nil {
		return
	}
	v.mu.Lock()
	v.maxArgs = n
	v.mu.Unlock()
}

func (v *bashCommandValidator) AllowShellMetachars(allow bool) {
	if v == nil {
		return
	}
	v.mu.Lock()
	v.allowShellMeta = allow
	v.mu.Unlock()
}

func (v *bashCommandValidator) Validate(input string) error {
	if v == nil {
		return errors.New("bash: validator is nil")
	}
	cmd := strings.TrimSpace(input)
	if cmd == "" {
		return errors.New("bash: empty command")
	}

	v.mu.RLock()
	maxBytes := v.maxCommandBytes
	maxArgs := v.maxArgs
	allowMeta := v.allowShellMeta
	allowPatterns := v.allowPatterns
	allowEnabled := v.allowEnabled
	v.mu.RUnlock()

	if maxBytes > 0 && len(cmd) > maxBytes {
		return fmt.Errorf("bash: command too long (%d bytes)", len(cmd))
	}

	// 多行仅在元字符开放（CLI/运行时模式）时放行：命令会物化为临时脚本
	// 执行，安全模式维持单行契约、零新增攻击面。
	if strings.ContainsAny(cmd, "\n\r") && !allowMeta {
		return errors.New("bash: multiline command is not allowed (enable shell metacharacters to run multiline commands)")
	}

	if containsControlNonWhitespace(cmd) {
		return errors.New("bash: control characters detected")
	}

	if !allowMeta && strings.ContainsAny(cmd, "|;&><`$") {
		return errors.New("bash: pipe or shell metacharacters are blocked")
	}

	args, err := splitCommand(cmd)
	if err != nil {
		return fmt.Errorf("bash: parse failed: %w", err)
	}
	if len(args) == 0 {
		return errors.New("bash: empty command")
	}
	if maxArgs > 0 && len(args) > maxArgs {
		return fmt.Errorf("bash: too many arguments (%d)", len(args))
	}

	// 命令白名单（allow 语义）：启用时所有段必须命中至少一条模式。
	// 段切分/环境前缀剥离/间接执行检测由 shellmatch 统一处理（与
	// permissions.deny 共用同一匹配器）。
	if allowEnabled && !bashAllowlistMatches(cmd, allowPatterns) {
		return fmt.Errorf("bash: command not in allowlist: %q", firstLine(cmd))
	}

	return nil
}

// bashAllowlistMatches 报告命令是否命中白名单：所有段命中至少一条模式才放行。
// 纯赋值段（VAR=value / export VAR=value）不是可执行入口，跳过不参与匹配。
func bashAllowlistMatches(cmd string, patterns []shellmatch.Pattern) bool {
	if len(patterns) == 0 {
		return false
	}
	segs := shellmatch.SplitSegments(cmd)
	if len(segs) == 0 {
		return false
	}
	for _, seg := range segs {
		if strings.TrimSpace(shellmatch.StripEnvPrefixes(seg)) == "" || shellmatch.IsBareAssignment(seg) {
			continue
		}
		if shellmatch.HasIndirectExecution(seg) {
			return false
		}
		matched := false
		for _, p := range patterns {
			if p.MatchSegment(seg) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	// 走到这里说明所有非赋值段都命中（或全部段都是赋值段——单独的 export
	// 无副作用风险，放行，与 bash 交互行为一致）。
	return true
}

// firstLine 取命令首行用于错误信息（多行脚本不整段回显）。
func firstLine(cmd string) string {
	if i := strings.IndexAny(cmd, "\r\n"); i >= 0 {
		return cmd[:i]
	}
	return cmd
}

func containsControlNonWhitespace(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' {
			return true
		}
	}
	return false
}

func splitCommand(input string) ([]string, error) {
	var (
		args               []string
		current            strings.Builder
		inSingle, inDouble bool
		escape             bool
	)

	flush := func() {
		if current.Len() == 0 {
			return
		}
		args = append(args, current.String())
		current.Reset()
	}

	for _, r := range input {
		switch {
		case escape:
			current.WriteRune(r)
			escape = false
		case r == '\\':
			if inSingle {
				current.WriteRune(r)
				continue
			}
			escape = true
		case r == '\'':
			if inDouble {
				current.WriteRune(r)
				continue
			}
			inSingle = !inSingle
		case r == '"':
			if inSingle {
				current.WriteRune(r)
				continue
			}
			inDouble = !inDouble
		case unicode.IsSpace(r):
			if inSingle || inDouble {
				current.WriteRune(r)
				continue
			}
			flush()
		default:
			current.WriteRune(r)
		}
	}

	if escape {
		return nil, errors.New("unterminated escape")
	}
	if inSingle || inDouble {
		return nil, errors.New("unterminated quote")
	}
	flush()
	return args, nil
}
