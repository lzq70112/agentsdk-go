package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	defaultCommandTimeout = 600 * time.Second
	defaultPromptTimeout  = 30 * time.Second
	defaultAgentTimeout   = 60 * time.Second
	defaultHookTimeout    = defaultCommandTimeout
)

// Decision maps hook exit codes: 0=success(parse JSON), 2=blocking error, other=non-blocking.
type Decision int

const (
	DecisionAllow         Decision = iota // exit 0: success, parse JSON stdout
	DecisionBlockingError                 // exit 2: blocking error, stderr is message
	DecisionNonBlocking                   // exit 1,3+: non-blocking, log & continue
)

func (d Decision) String() string {
	switch d {
	case DecisionAllow:
		return "allow"
	case DecisionBlockingError:
		return "blocking_error"
	default:
		return "non_blocking"
	}
}

// HookOutput is parsed JSON stdout for exit code 0.
type HookOutput struct {
	Continue      *bool  `json:"continue,omitempty"`
	StopReason    string `json:"stopReason,omitempty"`
	Decision      string `json:"decision,omitempty"`
	Reason        string `json:"reason,omitempty"`
	SystemMessage string `json:"systemMessage,omitempty"`

	HookSpecificOutput *HookSpecificOutput `json:"hookSpecificOutput,omitempty"`
}

type HookSpecificOutput struct {
	HookEventName string `json:"hookEventName,omitempty"`

	// PreToolUse specific
	PermissionDecision       string         `json:"permissionDecision,omitempty"`
	PermissionDecisionReason string         `json:"permissionDecisionReason,omitempty"`
	UpdatedInput             map[string]any `json:"updatedInput,omitempty"`
	AdditionalContext        string         `json:"additionalContext,omitempty"`
}

type Result struct {
	Event    Event
	Decision Decision
	ExitCode int
	Output   *HookOutput // parsed JSON stdout on exit 0
	Stdout   string
	Stderr   string
}

type Selector struct {
	ToolName *regexp.Regexp
	Pattern  *regexp.Regexp
}

// NewSelector compiles optional regex patterns; empty strings are wildcards.
func NewSelector(toolPattern, payloadPattern string) (Selector, error) {
	sel := Selector{}
	if strings.TrimSpace(toolPattern) != "" {
		re, err := regexp.Compile(toolPattern)
		if err != nil {
			return sel, fmt.Errorf("hooks: compile tool matcher: %w", err)
		}
		sel.ToolName = re
	}
	if strings.TrimSpace(payloadPattern) != "" {
		re, err := regexp.Compile(payloadPattern)
		if err != nil {
			return sel, fmt.Errorf("hooks: compile payload matcher: %w", err)
		}
		sel.Pattern = re
	}
	return sel, nil
}

func (s Selector) Match(evt Event) bool {
	if s.ToolName != nil {
		target := extractMatcherTarget(evt.Type, evt.Payload)
		if target == "" || !s.ToolName.MatchString(target) {
			return false
		}
	}
	if s.Pattern != nil {
		payload, err := json.Marshal(evt.Payload)
		if err != nil {
			return false
		}
		if !s.Pattern.Match(payload) {
			return false
		}
	}
	return true
}

type ShellHook struct {
	Event         EventType
	Command       string
	Selector      Selector
	Timeout       time.Duration
	Env           map[string]string
	Name          string // optional label for debugging
	Async         bool   // fire-and-forget execution
	Once          bool   // execute only once per session
	StatusMessage string // status message shown during execution

	// HookType 是 settings hook 的类型（"command"（默认）/ "prompt" /
	// "agent"）：prompt/agent 型不走 shell，经 PromptRunner 以模型调用产出
	// 决议（票 01 三缺之一）。
	HookType string
	// Prompt 是 prompt/agent 型 hook 的判定提示词（settings hook.prompt）。
	Prompt string
	// Model 是 prompt/agent 型 hook 的模型覆盖提示（settings hook.model），
	// 仅作标注透传给 PromptRunner（模型实例由宿主装配）。
	Model string
}

type Executor struct {
	hooks   []ShellHook
	hooksMu sync.RWMutex

	mw      []Middleware
	timeout time.Duration
	errFn   func(EventType, error)
	workDir string

	defaultCommand string

	// onceTracker tracks which Once hooks have already executed per session.
	onceTracker sync.Map // key: "sessionID:hookName" -> struct{}

	// promptRunner 是 prompt 型 hook 的模型执行器（票 01 三缺之一，
	// nil = 未装配）：以 hook prompt + 事件载荷发起一次轻量模型调用，产出
	// JSON 决议（与 command 型 stdout JSON 同构）。
	promptRunner PromptRunner
	// agentRunner 是 agent 型 hook 的子代理执行器（票 01 回炉项①，nil =
	// 未装配）：以 hook prompt + 事件载荷起一个真子代理，返回其输出。
	agentRunner AgentRunner
}

type ExecutorOption func(*Executor)

// WithMiddleware wraps execution with the provided middleware chain.
func WithMiddleware(mw ...Middleware) ExecutorOption {
	return func(e *Executor) {
		e.mw = append(e.mw, mw...)
	}
}

// WithTimeout sets the default timeout per hook run. Zero uses the default budget.
func WithTimeout(d time.Duration) ExecutorOption {
	return func(e *Executor) {
		e.timeout = d
	}
}

// WithErrorHandler installs an async error sink. Errors are still returned to callers.
func WithErrorHandler(fn func(EventType, error)) ExecutorOption {
	return func(e *Executor) {
		e.errFn = fn
	}
}

// WithCommand defines the fallback shell command used when a hook omits Command.
func WithCommand(cmd string) ExecutorOption {
	return func(e *Executor) {
		e.defaultCommand = strings.TrimSpace(cmd)
	}
}

// WithWorkDir sets the working directory for hook command execution.
func WithWorkDir(dir string) ExecutorOption {
	return func(e *Executor) {
		e.workDir = dir
	}
}

// PromptRunner 以 prompt/agent 型 hook 的判定提示词与事件载荷 JSON 发起一次
// 轻量模型调用，返回模型原始文本输出（票 01 三缺之一）。宿主装配（模型实例
// 在 api 层），SDK 不绑死具体模型实现。
type PromptRunner func(ctx context.Context, hookPrompt, eventPayloadJSON, modelHint string) (string, error)

// WithPromptRunner 装配 prompt/agent 型 hook 的模型执行器；未装配时 prompt/
// agent 型 hook 仍会注册并触发，但返回可诊断错误（不再静默 skip）。
func WithPromptRunner(runner PromptRunner) ExecutorOption {
	return func(e *Executor) {
		e.promptRunner = runner
	}
}

// AgentRunner 以 agent 型 hook 的判定提示词与事件载荷 JSON 起一个子代理执行
//（票 01 回炉项①），返回子代理最终输出。与 PromptRunner 分离：agent 型走
// 真子代理编排，prompt 型走单次模型调用；未装配 AgentRunner 而 hook 配置为
// agent 型时返回可诊断错误（不静默退化为 prompt 型）。
type AgentRunner func(ctx context.Context, hookPrompt, eventPayloadJSON string) (string, error)

// WithAgentRunner 装配 agent 型 hook 的子代理执行器。
func WithAgentRunner(runner AgentRunner) ExecutorOption {
	return func(e *Executor) {
		e.agentRunner = runner
	}
}

// NewExecutor constructs a shell-based hook executor.
func NewExecutor(opts ...ExecutorOption) *Executor {
	exe := &Executor{timeout: defaultHookTimeout, errFn: func(EventType, error) {}}
	for _, opt := range opts {
		opt(exe)
	}
	if exe.timeout <= 0 {
		exe.timeout = defaultHookTimeout
	}
	return exe
}

// Register adds shell hooks to the executor. Hooks are matched by event type and selector.
func (e *Executor) Register(hooks ...ShellHook) {
	e.hooksMu.Lock()
	defer e.hooksMu.Unlock()
	e.hooks = append(e.hooks, hooks...)
}

// Publish executes hooks with a background context (compat wrapper around Execute).
func (e *Executor) Publish(evt Event) error {
	_, err := e.Execute(context.Background(), evt)
	return err
}

// Execute runs all matching hooks for the provided event and returns their results.
func (e *Executor) Execute(ctx context.Context, evt Event) ([]Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateEvent(evt.Type); err != nil {
		return nil, err
	}

	var results []Result
	handler := Chain(func(c context.Context, ev Event) error {
		var err error
		results, err = e.runHooks(c, ev)
		return err
	}, e.mw...)

	if err := handler(ctx, evt); err != nil {
		e.report(evt.Type, err)
		return nil, err
	}
	return results, nil
}

func (*Executor) Close() {}

func (e *Executor) runHooks(ctx context.Context, evt Event) ([]Result, error) {
	hooks := e.matchingHooks(evt)
	if len(hooks) == 0 {
		return nil, nil
	}

	payload, err := buildPayload(evt)
	if err != nil {
		return nil, err
	}

	results := make([]Result, 0, len(hooks))
	for _, hook := range hooks {
		// Check Once constraint. Use hook name as key; fall back to command
		// string, then prompt (prompt/agent 型 hook 无 Command，票 01）。
		if hook.Once {
			onceKey := hook.Name
			if onceKey == "" {
				onceKey = hook.Command
			}
			if onceKey == "" {
				onceKey = hook.Prompt
			}
			if onceKey != "" {
				key := evt.SessionID + ":" + onceKey
				if _, loaded := e.onceTracker.LoadOrStore(key, struct{}{}); loaded {
					continue
				}
			}
		}

		// prompt/agent 型 hook：prompt 型经 PromptRunner 以单次模型调用产出
		// 决议；agent 型经 AgentRunner 起真子代理（票 01 回炉项①）。输出与
		// command 型 stdout JSON 同构，复用同一解析通道；未装配对应 runner
		// 时报可诊断错误（不再静默 skip、不静默互退化）。
		switch hook.HookType {
		case "prompt", "agent":
			if hook.HookType == "agent" {
				if e.agentRunner == nil {
					e.report(evt.Type, fmt.Errorf("hooks: agent hook %q configured but no agent runner registered", hook.Name))
					return nil, fmt.Errorf("hooks: agent hook %q requires an agent runner (not registered)", hook.Name)
				}
				res, err := e.executeAgentHook(ctx, hook, payload)
				if err != nil {
					e.report(evt.Type, err)
					return nil, err
				}
				results = append(results, res)
				continue
			}
			if e.promptRunner == nil {
				e.report(evt.Type, fmt.Errorf("hooks: %s hook %q configured but no prompt runner registered", hook.HookType, hook.Name))
				return nil, fmt.Errorf("hooks: %s hook %q requires a prompt runner (not registered)", hook.HookType, hook.Name)
			}
			res, err := e.executePromptHook(ctx, hook, payload)
			if err != nil {
				e.report(evt.Type, err)
				return nil, err
			}
			results = append(results, res)
			continue
		}

		// Async hooks: fire-and-forget
		if hook.Async {
			go func(h ShellHook, p []byte, ev Event) {
				_, err := e.executeHook(context.Background(), h, p, ev)
				if err != nil {
					e.report(ev.Type, err)
				}
			}(hook, payload, evt)
			continue
		}

		res, err := e.executeHook(ctx, hook, payload, evt)
		if err != nil {
			e.report(evt.Type, err)
			return nil, err
		}
		results = append(results, res)
	}
	return results, nil
}

func (e *Executor) matchingHooks(evt Event) []ShellHook {
	e.hooksMu.RLock()
	defer e.hooksMu.RUnlock()

	var matches []ShellHook
	for _, hook := range e.hooks {
		if hook.Event != evt.Type {
			continue
		}
		if hook.Selector.Match(evt) {
			matches = append(matches, hook)
		}
	}

	// Fallback: single default command bound to all events.
	if len(matches) == 0 && strings.TrimSpace(e.defaultCommand) != "" {
		matches = append(matches, ShellHook{Event: evt.Type, Command: e.defaultCommand})
	}
	return matches
}

// executePromptHook 以 PromptRunner 执行 prompt/agent 型 hook：模型文本输出
// 按 command 型 stdout 同构解析（exit 0 语义），失败按 blocking error 处理。
func (e *Executor) executePromptHook(ctx context.Context, hook ShellHook, payload []byte) (Result, error) {
	var res Result
	deadline := effectiveTimeout(hook.Timeout, e.timeout)
	runCtx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()
	out, err := e.promptRunner(runCtx, hook.Prompt, string(payload), hook.Model)
	if err != nil {
		return res, fmt.Errorf("hooks: %s hook %q prompt run failed: %w", hook.HookType, hook.Name, err)
	}
	res.Stdout = out
	trimmed := strings.TrimSpace(out)
	if trimmed == "" {
		// 空输出 = 无决议（allow 语义，非阻断）。
		return res, nil
	}
	output, parseErr := decodeHookOutput(trimmed)
	if parseErr != nil {
		return res, fmt.Errorf("hooks: %s hook %q output is not valid hook JSON: %w", hook.HookType, hook.Name, parseErr)
	}
	res.Output = output
	return res, nil
}

// executeAgentHook 以 AgentRunner 执行 agent 型 hook（票 01 回炉项①）：子代理
// 文本输出按 command 型 stdout 同构解析，解析语义与 prompt 型一致。
func (e *Executor) executeAgentHook(ctx context.Context, hook ShellHook, payload []byte) (Result, error) {
	var res Result
	deadline := effectiveTimeout(hook.Timeout, e.timeout)
	runCtx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()
	out, err := e.agentRunner(runCtx, hook.Prompt, string(payload))
	if err != nil {
		return res, fmt.Errorf("hooks: agent hook %q agent run failed: %w", hook.Name, err)
	}
	res.Stdout = out
	trimmed := strings.TrimSpace(out)
	if trimmed == "" {
		return res, nil
	}
	output, parseErr := decodeHookOutput(trimmed)
	if parseErr != nil {
		return res, fmt.Errorf("hooks: agent hook %q output is not valid hook JSON: %w", hook.Name, parseErr)
	}
	res.Output = output
	return res, nil
}

func (e *Executor) executeHook(ctx context.Context, hook ShellHook, payload []byte, evt Event) (Result, error) {
	var res Result
	res.Event = evt

	cmdStr := strings.TrimSpace(hook.Command)
	if cmdStr == "" {
		cmdStr = e.defaultCommand
	}
	if cmdStr == "" {
		return res, errors.New("hooks: missing command")
	}

	deadline := effectiveTimeout(hook.Timeout, e.timeout)
	runCtx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()

	cmd := newShellCommand(runCtx, cmdStr)
	cmd.Env = mergeEnv(os.Environ(), hook.Env)
	if e.workDir != "" {
		cmd.Dir = e.workDir
	}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.Stdin = bytes.NewReader(payload)

	err := cmd.Run()
	outStr := stdout.String()
	errStr := stderr.String()

	// Handle context timeout explicitly.
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		if cmd.Process != nil {
			// nolint:errcheck // Process cleanup, error not actionable
			cmd.Process.Kill()
		}
		return res, fmt.Errorf("hooks: command timed out after %s: %s", deadline, errStr)
	}

	decision, exitCode := classifyExit(err)
	res.Decision = decision
	res.ExitCode = exitCode
	res.Stdout = outStr
	res.Stderr = errStr

	switch decision {
	case DecisionAllow:
		// Exit 0: parse JSON stdout if present
		if trimmed := strings.TrimSpace(outStr); trimmed != "" {
			output, parseErr := decodeHookOutput(trimmed)
			if parseErr != nil {
				return res, parseErr
			}
			res.Output = output
		}
	case DecisionBlockingError:
		// Exit 2: blocking error, stderr is the error message
		return res, fmt.Errorf("hooks: blocking error: %s", errStr)
	case DecisionNonBlocking:
		// Exit 1, 3+: non-blocking, log stderr and continue
		if errStr != "" {
			e.report(evt.Type, fmt.Errorf("hooks: non-blocking (exit %d): %s", exitCode, errStr))
		}
	}

	return res, nil
}

func effectiveTimeout(hookTimeout, defaultTimeout time.Duration) time.Duration {
	if hookTimeout > 0 {
		return hookTimeout
	}
	if defaultTimeout > 0 {
		return defaultTimeout
	}
	return defaultHookTimeout
}

func classifyExit(runErr error) (Decision, int) {
	if runErr == nil {
		return DecisionAllow, 0
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		code := exitErr.ExitCode()
		switch code {
		case 2:
			return DecisionBlockingError, code
		default:
			return DecisionNonBlocking, code
		}
	}
	// Non-exit errors (e.g., command not found) are blocking.
	return DecisionBlockingError, -1
}

func decodeHookOutput(out string) (*HookOutput, error) {
	var parsed HookOutput
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		return nil, fmt.Errorf("hooks: decode hook output: %w", err)
	}
	return &parsed, nil
}

// setIfStr / setIfInt64 / setIfLen 是 buildPayload 各 payload 分支的同型
// 赋值 helper（票 15 项 3 清理）：非零值才写 envelope 键——与既有 if != ""
// 逐字段守卫语义完全一致，收敛重复样板。
func setIfStr(envelope map[string]any, key, v string) {
	if v != "" {
		envelope[key] = v
	}
}

func setIfInt(envelope map[string]any, key string, v int) {
	if v > 0 {
		envelope[key] = v
	}
}

func setIfLen[T any](envelope map[string]any, key string, v []T) {
	if len(v) > 0 {
		envelope[key] = v
	}
}

func buildPayload(evt Event) ([]byte, error) {
	envelope := map[string]any{
		"hook_event_name": evt.Type,
	}
	if evt.SessionID != "" {
		envelope["session_id"] = evt.SessionID
	}

	// Flatten payload fields into envelope per Claude Code spec.
	switch p := evt.Payload.(type) {
	case ToolUsePayload:
		envelope["tool_name"] = p.Name
		envelope["tool_input"] = p.Params
		setIfStr(envelope, "tool_use_id", p.ToolUseID)
	case ToolResultPayload:
		envelope["tool_name"] = p.Name
		if p.Params != nil {
			envelope["tool_input"] = p.Params
		}
		setIfStr(envelope, "tool_use_id", p.ToolUseID)
		if p.Result != nil {
			envelope["tool_result"] = p.Result
		}
		if p.Duration > 0 {
			envelope["duration_ms"] = p.Duration.Milliseconds()
		}
		if p.Err != nil {
			envelope["error"] = p.Err.Error()
			envelope["is_error"] = true
		}
	case SubagentStartPayload:
		envelope["agent_name"] = p.Name
		setIfStr(envelope, "agent_id", p.AgentID)
		setIfStr(envelope, "agent_type", p.AgentType)
		if p.Metadata != nil {
			envelope["metadata"] = p.Metadata
		}
	case SubagentStopPayload:
		envelope["agent_name"] = p.Name
		setIfStr(envelope, "reason", p.Reason)
		setIfStr(envelope, "agent_id", p.AgentID)
		setIfStr(envelope, "agent_type", p.AgentType)
		setIfStr(envelope, "transcript_path", p.TranscriptPath)
		envelope["stop_hook_active"] = p.StopHookActive
	case SubagentCompletePayload:
		setIfStr(envelope, "task_id", p.TaskID)
		setIfStr(envelope, "agent_name", p.Name)
		setIfStr(envelope, "status", p.Status)
		setIfStr(envelope, "output", p.Output)
		setIfStr(envelope, "error", p.Error)
	case SessionStartPayload:
		setIfStr(envelope, "session_id", p.SessionID)
		setIfStr(envelope, "source", p.Source)
		setIfStr(envelope, "model", p.Model)
		setIfStr(envelope, "agent_type", p.AgentType)
		if p.Metadata != nil {
			envelope["metadata"] = p.Metadata
		}
	case SessionEndPayload:
		setIfStr(envelope, "session_id", p.SessionID)
		setIfStr(envelope, "reason", p.Reason)
		if p.Metadata != nil {
			envelope["metadata"] = p.Metadata
		}
	case StopPayload:
		setIfStr(envelope, "reason", p.Reason)
		setIfStr(envelope, "blocking_error", p.BlockingError)
		envelope["stop_hook_active"] = p.StopHookActive
	case PreCompactPayload:
		setIfStr(envelope, "session_id", p.SessionID)
		setIfStr(envelope, "trigger", p.Trigger)
	case PostCompactPayload:
		setIfStr(envelope, "session_id", p.SessionID)
		setIfStr(envelope, "trigger", p.Trigger)
		setIfInt(envelope, "summary_chars", p.SummaryChars)
	case ModelSwitchPayload:
		setIfStr(envelope, "session_id", p.SessionID)
		setIfStr(envelope, "from", p.From)
		setIfStr(envelope, "to", p.To)
	case FileChangedPayload:
		setIfStr(envelope, "session_id", p.SessionID)
		setIfLen(envelope, "files", p.Files)
	case NotificationPayload:
		setIfStr(envelope, "session_id", p.SessionID)
		setIfStr(envelope, "message", p.Message)
	// 票 05：hooks 事件面扩展第二批的 payload 平铺（字段对照官方 hooks.md）。
	case UserPromptSubmitPayload:
		setIfStr(envelope, "prompt", p.Prompt)
	case ToolBatchPayload:
		setIfLen(envelope, "tool_use_ids", p.ToolUseIDs)
		setIfLen(envelope, "tool_names", p.ToolNames)
		setIfInt(envelope, "count", p.Count)
		setIfInt(envelope, "failed", p.Failed)
	case TaskEventPayload:
		setIfStr(envelope, "task_id", p.TaskID)
		setIfStr(envelope, "subject", p.Subject)
		setIfStr(envelope, "description", p.Description)
		setIfStr(envelope, "status", p.Status)
		setIfLen(envelope, "blocked_by", p.BlockedBy)
	case InterruptPayload:
		setIfStr(envelope, "reason", p.Reason)
	case CwdChangedPayload:
		setIfStr(envelope, "from", p.From)
		setIfStr(envelope, "to", p.To)
		setIfStr(envelope, "source", p.Source)
	case StopFailurePayload:
		setIfStr(envelope, "reason", p.Reason)
		setIfStr(envelope, "blocking_error", p.BlockingError)
		setIfInt(envelope, "reinjections", p.Reinjections)
	case PermissionEventPayload:
		setIfStr(envelope, "tool_name", p.ToolName)
		if p.Params != nil {
			envelope["tool_input"] = p.Params
		}
		setIfStr(envelope, "mode", p.Mode)
		setIfStr(envelope, "reason", p.Reason)
	case SkillShellCommandPayload:
		setIfStr(envelope, "skill_name", p.SkillName)
		setIfStr(envelope, "command", p.Command)
		setIfStr(envelope, "phase", p.Phase)
	case SetupPayload:
		setIfStr(envelope, "source", p.Source)
	case InstructionsLoadedPayload:
		setIfStr(envelope, "path", p.Path)
		setIfStr(envelope, "kind", p.Kind)
		setIfInt(envelope, "chars", p.Chars)
	case ConfigChangePayload:
		setIfStr(envelope, "source", p.Source)
		setIfLen(envelope, "keys", p.Keys)
	case DirectoryAddedPayload:
		setIfStr(envelope, "path", p.Path)
		setIfStr(envelope, "source", p.Source)
	case WorktreeEventPayload:
		setIfStr(envelope, "path", p.Path)
		setIfStr(envelope, "branch", p.Branch)
	case nil:
		// allowed
	default:
		return nil, fmt.Errorf("hooks: unsupported payload type %T", evt.Payload)
	}

	// Add cwd to all payloads
	if cwd, err := os.Getwd(); err == nil {
		envelope["cwd"] = cwd
	}

	data, err := json.Marshal(envelope)
	if err != nil {
		return nil, fmt.Errorf("hooks: marshal payload: %w", err)
	}
	return data, nil
}

func mergeEnv(base []string, extra map[string]string) []string {
	if len(extra) == 0 {
		return base
	}
	env := append([]string(nil), base...)
	for k, v := range extra {
		env = append(env, fmt.Sprintf("%s=%s", k, v))
	}
	return env
}

// extractMatcherTarget returns the selector target string based on event type and payload.
func extractMatcherTarget(eventType EventType, payload any) string {
	switch eventType {
	case PreToolUse:
		if p, ok := payload.(ToolUsePayload); ok {
			return p.Name
		}
	case PostToolUse:
		if p, ok := payload.(ToolResultPayload); ok {
			return p.Name
		}
	case SessionStart:
		if p, ok := payload.(SessionStartPayload); ok {
			return p.Source
		}
	case SessionEnd:
		if p, ok := payload.(SessionEndPayload); ok {
			return p.Reason
		}
	case SubagentStart:
		if p, ok := payload.(SubagentStartPayload); ok {
			if p.AgentType != "" {
				return p.AgentType
			}
			return p.Name
		}
	case SubagentStop:
		if p, ok := payload.(SubagentStopPayload); ok {
			if p.AgentType != "" {
				return p.AgentType
			}
			return p.Name
		}
	case SubagentComplete:
		if p, ok := payload.(SubagentCompletePayload); ok {
			return p.Name
		}
	case Stop:
		return ""
	case PreCompact, PostCompact:
		return "" // compact events are session-scoped, no matcher target
	case PreModelSwitch, PostModelSwitch:
		if p, ok := payload.(ModelSwitchPayload); ok {
			return p.To
		}
	case FileChanged:
		return "" // matched by session, files listed in payload
	case Notification:
		return ""
	// 票 05：第二批事件的 matcher target。任务/权限/失败工具/ skill 命令可按
	// 名称过滤；其余为会话级事件（无名称 target）。
	case PostToolUseFailure:
		if p, ok := payload.(ToolResultPayload); ok {
			return p.Name
		}
	case TaskCreated, TaskCompleted:
		if p, ok := payload.(TaskEventPayload); ok {
			return p.TaskID
		}
	case PermissionRequest, PermissionDenied:
		if p, ok := payload.(PermissionEventPayload); ok {
			return p.ToolName
		}
	case PreSkillShellCommand:
		if p, ok := payload.(SkillShellCommandPayload); ok {
			return p.SkillName
		}
	case UserPromptSubmit, PostToolBatch, Interrupt, CwdChanged, StopFailure, Setup, InstructionsLoaded, ConfigChange, DirectoryAdded:
		return ""
	case WorktreeCreate, WorktreeRemove:
		return "" // 会话级事件，路径/分支在 payload
	}
	return ""
}

func validateEvent(t EventType) error {
	switch t {
	case PreToolUse, PostToolUse, SessionStart, SessionEnd, Stop, SubagentStart, SubagentStop, SubagentComplete,
		PreCompact, PostCompact, PreModelSwitch, PostModelSwitch, FileChanged, Notification,
		// 票 05：hooks 事件面扩展第二批。
		UserPromptSubmit, PostToolUseFailure, PostToolBatch, TaskCreated, TaskCompleted, Interrupt,
		CwdChanged, StopFailure, PermissionRequest, PermissionDenied, PreSkillShellCommand,
		Setup, InstructionsLoaded, ConfigChange, DirectoryAdded,
		WorktreeCreate, WorktreeRemove:
		return nil
	default:
		return fmt.Errorf("hooks: unsupported event %s", t)
	}
}

func (e *Executor) report(t EventType, err error) {
	if e.errFn != nil && err != nil {
		e.errFn(t, err)
	}
}
