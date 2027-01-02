package toolbuiltin

import (
	"bytes"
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
	"regexp"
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
	// BashOutputReferencePrefix 是输出溢写占位符的前缀。pkg/api 的微压缩据此
	// 识别占位符并跳过修剪——占位符携带落盘路径与头尾预览，再截断会把路径
	// 截掉，模型永远拿不回全文。
	BashOutputReferencePrefix = "[Output saved to: "
	// defaultBashMaxDiskOutput 磁盘输出上限：输出累计超限时杀树止损、已产出
	// 内容保留在盘（对齐 comate 的 100MB 防炸盘保护），env 可覆盖。
	defaultBashMaxDiskOutput = 100 * 1024 * 1024
	bashDescript             = `
	Execute a bash command with a configurable timeout.
	Prefer dedicated file tools (read/write/edit/glob/grep) over shell pipelines.
	Before any delete or move, verify that the resolved absolute target path is the intended one; never run it against a computed path you have not checked.
	An unset variable expands to an empty string, so guard variables in such paths with ${VAR:?}.
	A non-zero exit code is not a tool failure: the result returns normally with an "Exit code: N" note appended to the output (grep exit 1 = no match, diff exit 1 = differences, scripts use their own codes). Read the output and the note to decide what to do next; do not retry blindly. Timeouts and commands that fail to start are still reported as errors.
	Set run_in_background to true for any command that does not exit on its own: servers, listeners, daemons, dev servers, port forwards, watchers, tail -f, interactive repls, long builds and training jobs. A foreground call blocks the whole turn until the command exits or the timeout hits (up to 60 minutes) — never launch a server in the foreground. The background call returns a job_id immediately; the job's terminal state (completed/failed/stopped) is delivered as a completion notification in a new turn — never sleep or poll job_output while waiting, just end the turn and do other work; when notified, read the output with job_output to continue. job_stop stops a running job.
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
			"description": "Optional timeout in seconds (defaults to 600, caps at 3600). A plain numeric value is interpreted as seconds; duration strings like \"2s\" or \"1h\" are also accepted. Pass 0 with run_in_background for no time limit.",
		},
		"workdir": map[string]interface{}{
			"type":        "string",
			"description": "Optional working directory relative to the sandbox root.",
		},
		"run_in_background": map[string]interface{}{
			"type":        "boolean",
			"description": "Run the command in the background: returns a job_id immediately; read incremental output with job_output and stop with job_stop. Background jobs ignore the default timeout unless timeout is set explicitly.",
		},
		"description": map[string]interface{}{
			"type":        "string",
			"description": "Clear, concise description of what this command does (5-10 words). Shown on the approval card and in logs; ignored by execution.",
		},
	},
	Required:             []string{"command"},
	AdditionalProperties: &bashSchemaAdditionalFalse,
}

// bashSchemaAdditionalFalse 票 22 #64：additionalProperties=false，
// 未知参数交由校验器拒绝而非静默忽略（与第一波 T16 口径一致）。
var bashSchemaAdditionalFalse = false

// bashDescriptionParam 提取可选 description 参数（票 05 子项 3）：仅透传
// 展示，非串或空串一律视为未提供，不参与校验与执行。
func bashDescriptionParam(params map[string]interface{}) string {
	raw, ok := params["description"]
	if !ok || raw == nil {
		return ""
	}
	s, err := coerceString(raw)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(s)
}

// claudeEnvFileVar 是 bash 执行环境的 env 文件机制变量（票 05 子项 5）：
// 宿主/hooks 把 KEY=VALUE 写入该变量指向的文件，bash 子进程在白名单过滤
// 之后追加之——机制变量本身不经名单（hooks 注入通道不该被名单挡掉）。
const claudeEnvFileVar = "CLAUDE_ENV_FILE"

// bashClaudeEnvFileEntries 读取 CLAUDE_ENV_FILE 指向的 env 文件并解析为
// 环境条目：每行 KEY=VALUE（去引号），# 注释与空行忽略；变量未设置、文件
// 缺失或解析失败均静默跳过（返回 nil）——注入是尽力而为，不阻断命令。
func bashClaudeEnvFileEntries(env []string, policy sandbox.FileSystemPolicy) []string {
	filePath := ""
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok && k == claudeEnvFileVar {
			filePath = strings.TrimSpace(v)
			break
		}
	}
	if filePath == "" {
		return nil
	}
	// 票 02-c：env file 读取句柄化——policy 实现 OpenValidatedPolicy 时以
	// OpenValidated 原子打开（校验+打开合一）；文件缺失/越界按既有口径静默
	// 跳过（注入是尽力而为，不阻断命令）。旧策略回落 os.ReadFile。
	data, err := func() ([]byte, error) {
		if op, ok := policy.(sandbox.OpenValidatedPolicy); ok {
			fh, herr := op.OpenValidated(filePath, false)
			if herr != nil {
				return nil, herr
			}
			defer fh.Close()
			return io.ReadAll(fh)
		}
		return os.ReadFile(filePath)
	}()
	if err != nil {
		return nil
	}
	var entries []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(strings.TrimRight(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(k) == "" {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
			v = v[1 : len(v)-1]
		}
		entries = append(entries, strings.TrimSpace(k)+"="+v)
	}
	return entries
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
	// jobDone 后台 job 终态回调（宿主经 SetJobDoneCallback 注册；nil = 不通知）。
	jobDone atomic.Pointer[BashJobDoneFunc]
	// openPipes 为 cmd 挂接输出管道并返回读端（测试注入点；默认手动 os.Pipe，
	// 见 openCommandPipes）。closeWriteEnds 须在 cmd.Start 成功后调用。
	openPipes func(cmd *exec.Cmd) (stdout, stderr io.ReadCloser, closeWriteEnds func(), err error)
	// childEnvAllowlist 非空时 bash 子进程环境按名单过滤（nil/空 = 全量继承）。
	childEnvAllowlist []string
	// childEnvSessionAllowlists 是会话级环境白名单覆盖（长线票子票 B 遗留
	// 补接）：key 为会话 ID，非 nil 覆盖优先于全局 childEnvAllowlist；
	// nil = 该会话用全局名单。childEnvMu 保护并发读写（bash 实例多会话
	// 共用，名单设置与命令执行并发）。
	childEnvMu                sync.Mutex
	childEnvSessionAllowlists map[string][]string
	// writeGuard 是 FS 边界守卫（票 06）：非 nil 时命令里的写目标路径逐个交
	// FS 策略校验，出界写整条拒绝。nil = 未接线（旧行为，命令内容不做路径
	// 校验）。三条执行路径共用。
	writeGuard *bashWriteGuard
	// processLimit 并发命令数上限（票 06 资源限流，0 = 不约束）：在跑命令
	//（前台 + 流式 + 后台 job）达到上限即拒绝启动新命令。
	processLimit int
	// runningCommands 是当前在跑命令计数（Enter/Exit 成对维护）。
	runningCommands atomic.Int64
	// networkProxy 出网代理地址（票 07，空 = 不注入）：非空时子进程环境追
	// 加 HTTP_PROXY/HTTPS_PROXY 指向宿主白名单代理（NO_PROXY 排除环回）。
	networkProxy string
	// cwdStore per-session 持久工作目录（票 03）：cd 在同一会话的 bash 调用
	// 间保留；不落盘，会话重启回落 root。
	// workdirOverride 会话工作目录覆盖层（票 08，nil = 未接线）：EnterWorktree
	// 进树后 bash 起始目录基准切到树根。
	workdirOverride *SessionWorkdirOverrides
	// cwdChanged 是会话持久 cwd 变化回调（票 05，nil = 未接线）：探测发现
	// 目录变化时以 (sessionID, from, to) 通知 api 层发 CwdChanged 事件。
	cwdChanged func(sessionID, from, to string)
	cwdStore   *bashCwdStore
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
	// 票 #34：与 session 版同锁——childEnv 读该字段走 childEnvMu，无锁写
	// 是 data race。
	b.childEnvMu.Lock()
	defer b.childEnvMu.Unlock()
	b.childEnvAllowlist = filtered
}

// SetChildEnvAllowlistForSession 设置指定会话的子进程环境白名单覆盖（长线
// 票子票 B 遗留补接）：会话 ID 取执行 ctx（tool.WithSessionID 注入），非 nil
// 名单优先于全局 SetChildEnvAllowlist 名单——宿主按会话绑定环境资源下发
// per-session 收窄面。nil = 清除该会话覆盖（回落全局名单）。
func (b *BashTool) SetChildEnvAllowlistForSession(sessionID string, names []string) {
	if b == nil || sessionID == "" {
		return
	}
	filtered := make([]string, 0, len(names))
	for _, n := range names {
		n = strings.ToUpper(strings.TrimSpace(n))
		if n != "" {
			filtered = append(filtered, n)
		}
	}
	b.childEnvMu.Lock()
	defer b.childEnvMu.Unlock()
	if b.childEnvSessionAllowlists == nil {
		b.childEnvSessionAllowlists = map[string][]string{}
	}
	if names == nil {
		delete(b.childEnvSessionAllowlists, sessionID)
		return
	}
	b.childEnvSessionAllowlists[sessionID] = filtered
}

// sessionChildEnvAllowlist 返回会话级白名单覆盖（无覆盖返回 nil）。
func (b *BashTool) sessionChildEnvAllowlist(sessionID string) []string {
	if b == nil {
		return nil
	}
	b.childEnvMu.Lock()
	defer b.childEnvMu.Unlock()
	return b.childEnvSessionAllowlists[sessionID]
}

// SessionChildEnvAllowlist 导出会话级白名单覆盖快照（宿主观测/测试面）：
// 返回副本防外改；无覆盖返回 nil。
func (b *BashTool) SessionChildEnvAllowlist(sessionID string) []string {
	names := b.sessionChildEnvAllowlist(sessionID)
	if names == nil {
		return nil
	}
	out := make([]string, len(names))
	copy(out, names)
	return out
}

// childEnv 按白名单配置构造子进程环境：未配置时全量继承，配置时过滤。
// networkProxy 非空时追加 HTTP(S)_PROXY/NO_PROXY（票 07 出网白名单接线）。
func (b *BashTool) childEnv(ctx context.Context, env []string) []string {
	if b == nil {
		return bashChildEnv(env, nil)
	}
	allowlist := func() []string {
		b.childEnvMu.Lock()
		defer b.childEnvMu.Unlock()
		return b.childEnvAllowlist
	}()
	if sessionID := bashSessionID(ctx); sessionID != "" {
		if override := b.sessionChildEnvAllowlist(sessionID); override != nil {
			allowlist = override
		}
	}
	out := bashChildEnv(env, allowlist)
	// 票 05 子项 5：CLAUDE_ENV_FILE 指向的 env 文件在白名单过滤之后注入
	// （hooks 注入通道不经名单）；文件缺失/未设置静默跳过。
	if entries := bashClaudeEnvFileEntries(env, b.policy); len(entries) > 0 {
		out = bashAppendEnv(out, entries...)
	}
	if b.networkProxy != "" {
		out = bashAppendEnv(out,
			"HTTP_PROXY="+b.networkProxy,
			"HTTPS_PROXY="+b.networkProxy,
			"http_proxy="+b.networkProxy,
			"https_proxy="+b.networkProxy,
			"NO_PROXY=localhost,127.0.0.1,::1",
			"no_proxy=localhost,127.0.0.1,::1",
		)
	}
	return out
}

// SetNetworkProxy 注入出网代理地址（票 07）：非空时子进程环境追加
// HTTP_PROXY/HTTPS_PROXY 指向宿主白名单代理，bash 内 curl 等遵循代理环境
// 变量的客户端出网即经白名单判定；空串 = 不注入（旧行为）。运行期设置对
// 后续命令生效。
func (b *BashTool) SetNetworkProxy(addr string) {
	if b == nil {
		return
	}
	b.networkProxy = strings.TrimSpace(addr)
}

// bashAppendEnv 覆盖或追加环境条目（同名变量以新值替换，保持其余原序）。
func bashAppendEnv(env []string, entries ...string) []string {
	byName := make(map[string]string, len(entries))
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		name, _, _ := strings.Cut(e, "=")
		byName[name] = e
		names = append(names, name)
	}
	out := make([]string, 0, len(env)+len(entries))
	seen := make(map[string]struct{}, len(names))
	for _, e := range env {
		name, _, _ := strings.Cut(e, "=")
		if _, ok := byName[name]; ok {
			if _, dup := seen[name]; !dup {
				seen[name] = struct{}{}
				out = append(out, byName[name])
			}
			continue
		}
		out = append(out, e)
	}
	for _, name := range names {
		if _, ok := seen[name]; !ok {
			out = append(out, byName[name])
		}
	}
	return out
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
		cwdStore:             newBashCwdStore(),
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
		cwdStore:             newBashCwdStore(),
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

// SetWriteGuard 注入 FS 边界守卫（票 06）：非 nil 策略时，命令里的写目标
// 路径（重定向/tee/mkdir/touch/cp/mv 目的地）逐个交策略校验，沙箱会话中
// bash 写工作目录外即被拒；nil = 关闭（普通会话旧行为）。运行期设置对后续
// 命令生效。
func (b *BashTool) SetWriteGuard(policy sandbox.FileSystemPolicy) {
	if b == nil {
		return
	}
	if policy == nil {
		b.writeGuard = nil
		return
	}
	b.writeGuard = newBashWriteGuard(policy)
}

// SetProcessLimit 设置并发命令数上限（票 06 资源限流，>0 生效；0 = 不约束）：
// 在跑命令（前台 + 流式 + 后台 job）达到上限时拒绝启动新命令，错误按
// sandbox.ErrResourceExceeded 语义可诊断。
func (b *BashTool) SetProcessLimit(limit int) {
	if b == nil {
		return
	}
	b.processLimit = limit
}

// acquireCommandSlot 尝试占一个并发命令名额：未配置限流恒通过；达到上限
// 返回 ErrResourceExceeded。成功占坑返回释放函数（幂等）。
func (b *BashTool) acquireCommandSlot() (func(), error) {
	if b == nil || b.processLimit <= 0 {
		return func() {}, nil
	}
	for {
		current := b.runningCommands.Load()
		if int(current) >= b.processLimit {
			return nil, fmt.Errorf("%w: bash concurrent commands %d > limit %d",
				sandbox.ErrResourceExceeded, current, b.processLimit)
		}
		if b.runningCommands.CompareAndSwap(current, current+1) {
			return func() { b.runningCommands.Add(-1) }, nil
		}
	}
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
	// 持久 cwd（票 03）：显式 workdir 一次性生效（不探测更新）；否则用会话
	// 持久 cwd（首次回落 root）。后台 job 用持久 cwd 作起点但不更新。
	var startDir string
	var explicitWorkdir bool
	startDir, explicitWorkdir, err = b.persistentWorkdir(ctx, params, b.root)
	if err != nil {
		return nil, err
	}
	var workdir string
	if explicitWorkdir {
		workdir, err = b.resolveWorkdir(params)
	} else {
		workdir, err = b.ensureDirectory(startDir)
	}
	if err != nil {
		return nil, err
	}
	// FS 边界守卫（票 06）：三条执行路径共用，命令里的写目标出界即拒。
	if err := b.writeGuard.Check(command, b.root); err != nil {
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

	// 资源限流（票 06）：占并发命令名额，超限拒绝（后台 job 路径在
	// startBackgroundJob 内占坑）。
	releaseSlot, err := b.acquireCommandSlot()
	if err != nil {
		return nil, err
	}
	defer releaseSlot()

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
	// 前台路径附 pwd 探测（票 03）：探测行追加在脚本末尾，命令结束后提取
	// 最终目录更新持久 cwd。
	var scriptPath string
	var cleanupScript func()
	if explicitWorkdir {
		scriptPath, cleanupScript, err = bashMaterializeScript(command)
	} else {
		scriptPath, cleanupScript, err = bashMaterializeScriptWithProbe(command)
	}
	if err != nil {
		return nil, err
	}
	defer cleanupScript()

	// bash 路径经三段式解析（候选 → 探活 → 缓存），Windows 上绝不 PATH
	// 搜 bash（WSL stub 陷阱）。解析结果进程级缓存，此处调用零成本。
	bashPath, _ := ResolveBashExecutable()
	cmd := exec.CommandContext(execCtx, bashPath, scriptPath)
	cmd.Env = b.childEnv(ctx, os.Environ())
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

	// 提取探测 pwd 更新持久 cwd（票 03）：越界/不存在拒绝更新并记 note。
	var cwdNote string
	if !explicitWorkdir {
		var cleaned string
		cleaned, cwdNote = b.updateSessionCwd(ctx, false, output)
		output = cleaned
	}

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
	if cwdNote != "" {
		data["cwd_note"] = cwdNote
	}
	// 票 05 子项 3：可选 description 参数透传到结果 data——审批卡/日志经
	// data 渲染即自动呈现命令意图；未传时不出现（旧行为）。
	if desc := bashDescriptionParam(params); desc != "" {
		data["description"] = desc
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

	// spool 初始化失败（票 13 GA-S3-08）：输出全程 io.Discard，模型拿到的是
	// 空输出——若仍标 Success:true 极易误判命令成功。标失败并保留
	// spool_error 细节（非零退出语义在下方，需先于它判定）。
	if spool.initErr != nil {
		result.Success = false
		// exitCode<0 的 error 路径经 runtime_tool_executor 收敛为模型侧
		// is_error（票 13 GA-S3-08）；ExitError 通道在下方会覆盖 Success，
		// 须保持失败语义不被非零退出语义洗回成功。
		result.Error = fmt.Errorf("command output could not be captured (spool init failed); command output was discarded: %w", spool.initErr)
		if exitCode > 0 {
			result.Output = appendExitCodeNote(output, exitCode)
			return result, result.Error
		}
		return result, result.Error
	}

	if runErr != nil {
		if execCtx.Err() != nil {
			// 超时与用户取消按失败处理（树杀已完成，无残留进程）；强杀产生
			// 的非零退出码/信号不得落入下方非零退出语义，否则取消会被当成
			// 正常结果返回。WaitDelay 兜底触发的 ErrWaitDelay 同理归入此路径。
			if errors.Is(execCtx.Err(), context.Canceled) {
				return result, fmt.Errorf("command canceled: %w", execCtx.Err())
			}
			// 票 22 #62：错误信息带字段名 timeout 与修复提示，便于模型自纠。
			return result, fmt.Errorf("command timeout after %s (timeout parameter); consider increasing timeout or using run_in_background", timeout)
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
	// 票 02-c：cwd 段句柄化——策略实现 OpenValidatedPolicy 时以
	// OpenValidated(dir=true) 原子打开目录句柄（校验+打开合一，检查后被换
	// symlink 的 W1/W2 残窗在读时刻拒绝）；Windows 无 chdir-by-handle，句柄
	// 交付后即关（校验语义已收口，执行期残窗按设计 §4.2 已裁定口径接受）。
	// 旧策略/测试桩回落 Validate+Stat（行为不劣于现状）。
	if op, ok := b.policy.(sandbox.OpenValidatedPolicy); ok {
		fh, err := op.OpenValidated(path, true)
		if err != nil {
			return "", err
		}
		info, serr := fh.Stat()
		fh.Close()
		if serr != nil {
			return "", fmt.Errorf("workdir stat: %w", serr)
		}
		if !info.IsDir() {
			return "", fmt.Errorf("workdir %s is not a directory", path)
		}
		return path, nil
	}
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
		return bashOutputReference(path), path, nil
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
	return bashOutputReference(path), path, nil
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
	// 落盘即脱敏：常见密钥模式替换为 [REDACTED]，防 token 经落盘文件与
	// 占位符预览泄漏（对齐 comate 的 offload 脱敏语义）。
	redacted := &redactingLineWriter{out: out}
	perr := s.writeCombined(redacted)
	ferr := redacted.flush()
	cerr := bashFileClose(out)
	if perr != nil || ferr != nil || cerr != nil {
		return "", errors.Join(perr, ferr, cerr)
	}
	return s.outputPath, nil
}

// writeCombined 流式拼合：stdout 去尾换行 + 单换行分隔 + stderr 去尾换行，
// 全程 io.CopyN 不经内存（体量可达磁盘上限量级）。
func (s *bashOutputSpool) writeCombined(out io.Writer) error {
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
		if _, err := io.WriteString(out, "\n"); err != nil {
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

func copyFrom(out io.Writer, src *os.File, size int64) (int64, error) {
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return 0, err
	}
	return io.CopyN(out, src, size)
}

func bashSessionID(ctx context.Context) string {
	const fallback = "default"
	var session string
	// 票 08：api 层经 tool.WithSessionID 注入的会话 ID（与中间件态取值路径
	// 不同、key 同源）优先——独立 Executor 直连调用方（如接线测试）依赖此值。
	if ctx != nil {
		if id := tool.SessionIDFromContext(ctx); id != "" {
			return strings.TrimSpace(id)
		}
	}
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

// bashOutputPreviewBytes 是占位符头/尾预览各自读取的字节数（约十行上下文）：
// 测试失败摘要、报错栈通常在尾部，有预览多数情况模型不用读回整个文件。
const bashOutputPreviewBytes = 600

// bashOutputPreviewMaxLines 是头/尾预览各自的行数上限：防超短行文件把预览
// 撑成上百行。
const bashOutputPreviewMaxLines = 10

// formatBashOutputReference 构造溢写占位符：路径 + 大小 + 头尾预览 + 取回
// 指引。防循环的设计约束：占位符必须可恢复（带路径）且可判断（带头尾预览，
// 模型的理性行为是看预览或按指引分页读回，而不是重跑工具）。以
// BashOutputReferencePrefix 开头、"]" 结尾；pkg/api 的微压缩按前缀识别并
// 跳过修剪（退出码注释会拼在占位符尾部，不能按后缀判定）。
func formatBashOutputReference(path string, size int64, head, tail string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s%s (%d bytes). First/last lines preview:", BashOutputReferencePrefix, path, size)
	if head != "" {
		b.WriteString("\n--- head ---\n")
		b.WriteString(head)
	}
	if tail != "" {
		b.WriteString("\n--- tail ---\n")
		b.WriteString(tail)
	}
	b.WriteString("\nRead the file with the read tool (use offset/limit for large files) if you need more.]")
	return b.String()
}

// bashOutputReference 读回落盘文件的头尾预览并组装占位符。预览是增强而非
// 依赖：Stat 或读预览失败时退化为纯路径占位符（与旧格式一致），不能因
// 预览丢失路径。
func bashOutputReference(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Sprintf("%s%s]", BashOutputReferencePrefix, path)
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Sprintf("%s%s]", BashOutputReferencePrefix, path)
	}
	head, tail := bashPreviewHeadTail(f, info.Size())
	_ = bashFileClose(f)
	return formatBashOutputReference(path, info.Size(), head, tail)
}

// bashPreviewHeadTail 取头尾各 bashOutputPreviewBytes 字节并裁齐到可展示形态。
func bashPreviewHeadTail(f *os.File, size int64) (head, tail string) {
	head = sanitizePreviewLines(bashPreviewWindow(f, 0, true), bashOutputPreviewMaxLines, true)
	if size > bashOutputPreviewBytes {
		tail = sanitizePreviewLines(bashPreviewWindow(f, size-bashOutputPreviewBytes, false), bashOutputPreviewMaxLines, false)
	}
	return head, tail
}

// bashPreviewWindow 从 offset 读至多 bashOutputPreviewBytes 字节。窗口不完整
// 的行按位置裁掉：头部窗口裁掉最后一个不完整行（窗口读满时），尾部窗口裁掉
// 第一个不完整行；窗口未读满（到文件尾）时内容本身是完整的，原样保留。
func bashPreviewWindow(f *os.File, offset int64, fromHead bool) string {
	buf := make([]byte, bashOutputPreviewBytes)
	n, err := f.ReadAt(buf, offset)
	if n <= 0 && err != nil {
		return ""
	}
	text := string(buf[:n])
	if fromHead {
		if n == len(buf) {
			if idx := strings.LastIndexByte(text, '\n'); idx >= 0 {
				text = text[:idx]
			}
		}
		return text
	}
	if idx := strings.IndexByte(text, '\n'); idx >= 0 {
		text = text[idx+1:]
	}
	return text
}

// sanitizePreviewLines 清理控制字符并按方向裁行数：head 保前 maxLines 行、
// tail 保后 maxLines 行，超出以 … 标记截断方向。
func sanitizePreviewLines(text string, maxLines int, fromHead bool) string {
	text = strings.TrimRight(text, "\n")
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = sanitizePreviewControl(strings.TrimSuffix(line, "\r"))
	}
	if len(lines) > maxLines {
		if fromHead {
			lines = append(lines[:maxLines], "…")
		} else {
			lines = append([]string{"…"}, lines[len(lines)-maxLines:]...)
		}
	}
	return strings.Join(lines, "\n")
}

// sanitizePreviewControl 把控制字符换成 ?（\t 除外），防二进制输出把占位符
// 搅成乱码。
func sanitizePreviewControl(line string) string {
	if strings.IndexFunc(line, func(r rune) bool { return r < 0x20 && r != '\t' || r == 0x7f }) < 0 {
		return line
	}
	var b strings.Builder
	b.Grow(len(line))
	for _, r := range line {
		if r == '\t' || r >= 0x20 && r != 0x7f {
			b.WriteRune(r)
		} else {
			b.WriteByte('?')
		}
	}
	return b.String()
}

// bashSecretPatterns 是输出落盘前的密钥脱敏规则（对齐 comate 的 offload
// 脱敏）：常见密钥形态替换为 [REDACTED]，防 token 经落盘文件与占位符预览
// 泄漏。repl 为 nil 时整体替换。
var bashSecretPatterns = []struct {
	re   *regexp.Regexp
	repl func(match []string) string
}{
	// Bearer token：取 16+ 长度防误伤普通英文词（如 "Bearer authentication"）。
	{regexp.MustCompile(`(?i)\b(bearer\s+)[A-Za-z0-9\-._~+/=]{16,}`), func(m []string) string { return m[1] + "[REDACTED]" }},
	{regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}`), nil},
	{regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}`), nil},
	{regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{22,}`), nil},
	{regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}`), nil},
	{regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`), nil},
	// key=value / key: value 形态：值经 redactSecretValue 保守判定。
	{regexp.MustCompile(`(?i)\b(api[_-]?key|apikey|secret|password|passwd|access[_-]?token|client[_-]?secret)\b\s*([:=]\s*)("[^"\n]{8,}"|[^\s"',;\\]{8,})`), redactSecretKeyValue},
}

// redactSecretKeyValue 对 key=value 形态做保守脱敏：值必须同时含字母与数字
// 才替换，避免 max_tokens=16384 之类的普通配置被误伤。
func redactSecretKeyValue(m []string) string {
	if !hasLetterAndDigit(strings.Trim(m[3], `"`)) {
		return m[0]
	}
	return m[1] + m[2] + "[REDACTED]"
}

func hasLetterAndDigit(s string) bool {
	var hasLetter, hasDigit bool
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
			hasDigit = true
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= 0x80:
			hasLetter = true
		}
	}
	return hasLetter && hasDigit
}

func redactSecrets(text string) string {
	for _, p := range bashSecretPatterns {
		if p.repl == nil {
			text = p.re.ReplaceAllString(text, "[REDACTED]")
			continue
		}
		text = p.re.ReplaceAllStringFunc(text, func(s string) string {
			return p.repl(p.re.FindStringSubmatch(s))
		})
	}
	return text
}

// maxRedactLineBuffer 是流式脱敏的行缓冲上限：超过即整行原样透传（脱敏按
// 行，防单超长行撑爆内存；密钥藏在 1MB 无换行行里属可接受边角）。
const maxRedactLineBuffer = 1 << 20

// redactingLineWriter 按行脱敏的流式写包装：writeCombined 的输出经它落盘，
// 全程不经内存全量缓冲（体量可达磁盘上限量级）。
type redactingLineWriter struct {
	out io.Writer
	buf []byte
}

func (w *redactingLineWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		idx := bytes.IndexByte(w.buf, '\n')
		if idx < 0 {
			if len(w.buf) > maxRedactLineBuffer {
				if _, err := w.out.Write(w.buf); err != nil {
					return len(p), err
				}
				w.buf = w.buf[:0]
			}
			return len(p), nil
		}
		if _, err := io.WriteString(w.out, redactSecrets(string(w.buf[:idx+1]))); err != nil {
			return len(p), err
		}
		w.buf = append(w.buf[:0], w.buf[idx+1:]...)
	}
}

func (w *redactingLineWriter) flush() error {
	if len(w.buf) == 0 {
		return nil
	}
	_, err := io.WriteString(w.out, redactSecrets(string(w.buf)))
	w.buf = w.buf[:0]
	return err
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
	// 0/负值会静默关闭长度校验（GA-S4-18），归一化回默认值。
	if n <= 0 {
		n = 32768
	}
	v.mu.Lock()
	v.maxCommandBytes = n
	v.mu.Unlock()
}

func (v *bashCommandValidator) SetMaxArgs(n int) {
	if v == nil {
		return
	}
	if n <= 0 {
		n = 512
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
