package config

import (
	"errors"
	"strings"
)

// Settings models the full contents of .agents/settings.json.
// All optional booleans use *bool so nil means "unset" and caller defaults apply.
type Settings struct {
	APIKeyHelper         string             `json:"apiKeyHelper,omitempty"`         // /bin/sh script that returns an API key for outbound model calls.
	CleanupPeriodDays    *int               `json:"cleanupPeriodDays,omitempty"`    // Days to retain chat history locally (default 30). Set to 0 to disable.
	CompanyAnnouncements []string           `json:"companyAnnouncements,omitempty"` // Startup announcements rotated randomly.
	Env                  map[string]string  `json:"env,omitempty"`                  // Environment variables applied to every session.
	IncludeCoAuthoredBy  *bool              `json:"includeCoAuthoredBy,omitempty"`  // Whether to append "co-authored-by Claude" to commits/PRs.
	Permissions          *PermissionsConfig `json:"permissions,omitempty"`          // Tool permission rules and defaults.
	DisallowedTools      []string           `json:"disallowedTools,omitempty"`      // Tool blacklist; disallowed tools are not registered.
	Hooks                *HooksConfig       `json:"hooks,omitempty"`                // Hook commands to run around tool execution.
	DisableAllHooks      *bool              `json:"disableAllHooks,omitempty"`      // Force-disable all hooks.
	Model                string             `json:"model,omitempty"`                // Override default model id.
	// fallbackModel 是官方 settings-reference「列表合并例外键」之一：有序
	// 回退模型链，多层设置时不合并，整值取最高层（票 12）。
	FallbackModel string `json:"fallbackModel,omitempty"`
	// modelPicker 是官方例外键：模型选择列表+replace flag，多层不合并，取
	// 最高定义者（票 12）。运行期消费未接线（配置面先行）。
	ModelPicker []string `json:"modelPicker,omitempty"`
	// availableModels 是官方例外键：受管环境整值应用（非 managed 作用域间照
	// 常合并不在本 SDK 层级语义内——本 SDK 四层均非 managed，合并语义=整替
	// 由例外键机制统一承载，票 12）。
	AvailableModels []string `json:"availableModels,omitempty"`
	// modelSettings 是官方例外键：逐模型解析配置，整值取最高层（票 12）。
	ModelSettings       map[string]ModelSettingsConfig `json:"modelSettings,omitempty"`
	MCP                 *MCPConfig                     `json:"mcp,omitempty"`                 // MCP server definitions keyed by name.
	LegacyMCPServers    []string                       `json:"mcpServers,omitempty"`          // Deprecated list format; kept for migration errors.
	ForceLoginMethod    string                         `json:"forceLoginMethod,omitempty"`    // Restrict login to "claudeai" or "console".
	ForceLoginOrgUUID   string                         `json:"forceLoginOrgUUID,omitempty"`   // Org UUID to auto-select during login when set.
	Sandbox             *SandboxConfig                 `json:"sandbox,omitempty"`             // Bash sandbox configuration.
	BashOutput          *BashOutputConfig              `json:"bashOutput,omitempty"`          // Thresholds for spooling bash output to disk.
	ToolOutput          *ToolOutputConfig              `json:"toolOutput,omitempty"`          // Thresholds for persisting large tool outputs to disk.
	AllowedMcpServers   []MCPServerRule                `json:"allowedMcpServers,omitempty"`   // Managed allowlist of user-configurable MCP servers.
	DeniedMcpServers    []MCPServerRule                `json:"deniedMcpServers,omitempty"`    // Managed denylist of user-configurable MCP servers.
	AWSAuthRefresh      string                         `json:"awsAuthRefresh,omitempty"`      // Script to refresh AWS SSO credentials.
	AWSCredentialExport string                         `json:"awsCredentialExport,omitempty"` // Script that prints JSON AWS credentials.
	RespectGitignore    *bool                          `json:"respectGitignore,omitempty"`    // Whether Glob/Grep tools should respect .gitignore patterns.
	StreamStall         *StreamStallConfig             `json:"streamStall,omitempty"`         // Streaming stall detection and fallback behaviour.

	// --- 方案 B 迁移新增行为键（spec 2026-12-31-config-system-migration §D1/D2，票 T1）---
	// 语义与默认对齐主仓 cmd/im-robot Config 缺省；本票只扩配置面与校验，
	// 消费接线在 T2（Runtime Options）落地。

	// GoalMaxTurns 是单目标最大轮次上限（默认无上限，主仓缺省不设）。
	GoalMaxTurns *int `json:"goalMaxTurns,omitempty"`
	// TaskTimeout 是单任务整体超时（Go duration 字符串，默认 "30m"）。
	TaskTimeout string `json:"taskTimeout,omitempty"`
	// ToolApprovalTimeout 是工具审批等待超时（Go duration 字符串，主仓缺省无。
	ToolApprovalTimeout string `json:"toolApprovalTimeout,omitempty"`
	// CheckpointStore 开启会话检查点存储（默认关）。
	CheckpointStore *bool `json:"checkpointStore,omitempty"`
	// TempDir 是临时文件目录（相对 project root，默认 ".tmp" 由消费方兜底）。
	TempDir string `json:"tempDir,omitempty"`
	// TempTtl 是临时文件保留时长（Go duration 字符串，默认 "168h"）。
	TempTtl string `json:"tempTtl,omitempty"`
	// MemoryDreaming 开启记忆整理（dreaming）任务（默认关，消费方兜底）。
	MemoryDreaming *bool `json:"memoryDreaming,omitempty"`
	// MemoryDreamHours 是记忆整理间隔小时数（默认 6）。
	MemoryDreamHours *int `json:"memoryDreamHours,omitempty"`
	// ResourceVersionKeep 是资源版本保留数量（默认 10）。
	ResourceVersionKeep *int `json:"resourceVersionKeep,omitempty"`
	// Vision 开启视觉（图片输入）能力（默认关）。
	Vision *bool `json:"vision,omitempty"`
	// PluginsDir 是插件目录（相对 project root，默认 ".plugins" 由消费方兜底）。
	PluginsDir string `json:"pluginsDir,omitempty"`
	// HistoryDir 是会话历史目录（相对 project root，默认 ".history" 由消费方兜底）。
	HistoryDir string `json:"historyDir,omitempty"`
	// SubagentHistoryDir 是子代理历史目录（相对 project root，默认 ".subhistory" 由消费方兜底）。
	SubagentHistoryDir string `json:"subagentHistoryDir,omitempty"`
	// MemoryDir 是记忆目录（相对 project root，默认 ".memory" 由消费方兜底）。
	MemoryDir string `json:"memoryDir,omitempty"`
	// MaxSessions 是并发会话上限（默认 100）。
	MaxSessions *int `json:"maxSessions,omitempty"`
	// BuiltinToolsMode 控制内建工具暴露方式（票 T1 / spec D4，替代旧
	// agent.enabled_tools 三态）：all=全量（默认）、whitelist=仅
	// builtinToolsWhitelist、none=不暴露内建工具。自定工具不受控。
	BuiltinToolsMode string `json:"builtinToolsMode,omitempty"`
	// BuiltinToolsWhitelist 是 whitelist 模式下的内建工具名单（仅
	// BuiltinToolsMode=whitelist 时消费）。
	BuiltinToolsWhitelist []string `json:"builtinToolsWhitelist,omitempty"`
	// ReasoningEffort 是顶级推理努力档位（低/中/高档位由消费方枚举界定），
	// 唯一热生效（live）新键：对齐现 reasoning_effort 热更链路。
	ReasoningEffort string `json:"reasoningEffort,omitempty"`

	// --- runtime-params 五键（spec 2026-12-31-config-system-migration §D1，票 T1.5）---
	// 对齐主仓 config.yaml agent 段 runtime-params（max_iterations/timeout/
	// token_limit/max_tool_output_size/tool_concurrency）。零值/空 = 未配置，
	// 消费方回落 SDK 默认（与 validateBehaviorKeys 其余阈值键口径一致）。

	// MaxIterations 是单回合最大模型调用轮数上限（0 = SDK 默认）。
	MaxIterations *int `json:"maxIterations,omitempty"`
	// TurnTimeout 是单回合总时长超时（Go duration 字符串，空 = SDK 默认）。
	TurnTimeout string `json:"turnTimeout,omitempty"`
	// TokenLimit 是单回合 token 预算上限（0 = SDK 默认）。
	TokenLimit *int `json:"tokenLimit,omitempty"`
	// MaxToolOutputSize 是单次工具输出的截断字节上限（0 = SDK 默认）。
	MaxToolOutputSize *int `json:"maxToolOutputSize,omitempty"`
	// ToolConcurrency 是工具并发执行上限（0 = SDK 默认）。
	ToolConcurrency *int `json:"toolConcurrency,omitempty"`

	// UnknownKeys 收集 loader 在各层 settings.json 中发现的未知键（排序去重），
	// 供诊断接口列出，不静默吞掉（spec D2）。由 loader 填充，MergeSettings 保留。
	UnknownKeys []string `json:"-"`
}

// 内建工具暴露模式枚举值（BuiltinToolsMode）。
const (
	BuiltinToolsModeAll       = "all"
	BuiltinToolsModeWhitelist = "whitelist"
	BuiltinToolsModeNone      = "none"
)

// PermissionsConfig defines per-tool permission rules.
type PermissionsConfig struct {
	Allow                        []string `json:"allow,omitempty"`                        // Rules that auto-allow tool use.
	Ask                          []string `json:"ask,omitempty"`                          // Rules that require confirmation.
	Deny                         []string `json:"deny,omitempty"`                         // Rules that block tool use.
	AdditionalDirectories        []string `json:"additionalDirectories,omitempty"`        // Extra working directories Claude may access.
	DefaultMode                  string   `json:"defaultMode,omitempty"`                  // Default permission mode when opening Claude Code.
	DisableBypassPermissionsMode string   `json:"disableBypassPermissionsMode,omitempty"` // Set to "disable" to forbid bypassPermissions mode.
}

// HookDefinition describes a single hook action bound to a matcher entry.
// Supports command (shell), prompt (LLM), and agent hook types per the Claude Code spec.
type HookDefinition struct {
	Type          string `json:"type"`                    // "command" (default), "prompt", or "agent"
	Command       string `json:"command,omitempty"`       // Shell command (type=command)
	Prompt        string `json:"prompt,omitempty"`        // LLM prompt (type=prompt)
	Model         string `json:"model,omitempty"`         // Model override (type=prompt/agent)
	Timeout       int    `json:"timeout,omitempty"`       // Per-hook timeout in seconds (0 = use default)
	Async         bool   `json:"async,omitempty"`         // Fire-and-forget execution
	Once          bool   `json:"once,omitempty"`          // Execute only once per session
	StatusMessage string `json:"statusMessage,omitempty"` // Status message shown during execution
}

// HookMatcherEntry pairs a matcher pattern with one or more hook definitions.
type HookMatcherEntry struct {
	Matcher string           `json:"matcher"`
	Hooks   []HookDefinition `json:"hooks"`
}

// HooksConfig maps event types to matcher entries. For tool-related events the
// matcher is applied to the tool name; for session events it matches source/reason;
// for subagent events it matches agent type. Stop has no matcher.
//
// Supports both Claude Code official format (array of HookMatcherEntry) and
// SDK simplified format (map[string]string) via custom UnmarshalJSON.
type HooksConfig struct {
	PreToolUse    []HookMatcherEntry `json:"PreToolUse,omitempty"`
	PostToolUse   []HookMatcherEntry `json:"PostToolUse,omitempty"`
	SessionStart  []HookMatcherEntry `json:"SessionStart,omitempty"`
	SessionEnd    []HookMatcherEntry `json:"SessionEnd,omitempty"`
	Stop          []HookMatcherEntry `json:"Stop,omitempty"`
	SubagentStart []HookMatcherEntry `json:"SubagentStart,omitempty"`
	SubagentStop  []HookMatcherEntry `json:"SubagentStop,omitempty"`

	// 票 12 P2：hooks 高频事件族。
	PreCompact      []HookMatcherEntry `json:"PreCompact,omitempty"`
	PostCompact     []HookMatcherEntry `json:"PostCompact,omitempty"`
	PreModelSwitch  []HookMatcherEntry `json:"PreModelSwitch,omitempty"`
	PostModelSwitch []HookMatcherEntry `json:"PostModelSwitch,omitempty"`
	FileChanged     []HookMatcherEntry `json:"FileChanged,omitempty"`
	Notification    []HookMatcherEntry `json:"Notification,omitempty"`

	// 票 05：hooks 事件面扩展第二批（settings 配置面同步接入）。
	UserPromptSubmit     []HookMatcherEntry `json:"UserPromptSubmit,omitempty"`
	PostToolUseFailure   []HookMatcherEntry `json:"PostToolUseFailure,omitempty"`
	PostToolBatch        []HookMatcherEntry `json:"PostToolBatch,omitempty"`
	TaskCreated          []HookMatcherEntry `json:"TaskCreated,omitempty"`
	TaskCompleted        []HookMatcherEntry `json:"TaskCompleted,omitempty"`
	Interrupt            []HookMatcherEntry `json:"Interrupt,omitempty"`
	CwdChanged           []HookMatcherEntry `json:"CwdChanged,omitempty"`
	StopFailure          []HookMatcherEntry `json:"StopFailure,omitempty"`
	PermissionRequest    []HookMatcherEntry `json:"PermissionRequest,omitempty"`
	PermissionDenied     []HookMatcherEntry `json:"PermissionDenied,omitempty"`
	PreSkillShellCommand []HookMatcherEntry `json:"PreSkillShellCommand,omitempty"`
	Setup                []HookMatcherEntry `json:"Setup,omitempty"`
	InstructionsLoaded   []HookMatcherEntry `json:"InstructionsLoaded,omitempty"`
	ConfigChange         []HookMatcherEntry `json:"ConfigChange,omitempty"`
	DirectoryAdded       []HookMatcherEntry `json:"DirectoryAdded,omitempty"`
	WorktreeCreate       []HookMatcherEntry `json:"WorktreeCreate,omitempty"`
	WorktreeRemove       []HookMatcherEntry `json:"WorktreeRemove,omitempty"`
}

// SandboxConfig controls bash sandboxing.
type SandboxConfig struct {
	Enabled                   *bool                 `json:"enabled,omitempty"`                   // Enable filesystem/network sandboxing for bash.
	AutoAllowBashIfSandboxed  *bool                 `json:"autoAllowBashIfSandboxed,omitempty"`  // Auto-approve bash commands when sandboxed.
	ExcludedCommands          []string              `json:"excludedCommands,omitempty"`          // Commands that must run outside the sandbox.
	AllowUnsandboxedCommands  *bool                 `json:"allowUnsandboxedCommands,omitempty"`  // Whether dangerouslyDisableSandbox escape hatch is allowed.
	EnableWeakerNestedSandbox *bool                 `json:"enableWeakerNestedSandbox,omitempty"` // Allow weaker sandbox for unprivileged Docker.
	Network                   *SandboxNetworkConfig `json:"network,omitempty"`                   // Network-level sandbox knobs.
}

// SandboxNetworkConfig tunes sandbox network access.
type SandboxNetworkConfig struct {
	AllowUnixSockets  []string `json:"allowUnixSockets,omitempty"`  // Unix sockets exposed inside sandbox (SSH agent, docker socket).
	AllowLocalBinding *bool    `json:"allowLocalBinding,omitempty"` // Allow binding to localhost ports (macOS).
	HTTPProxyPort     *int     `json:"httpProxyPort,omitempty"`     // Port for custom HTTP proxy if bringing your own.
	SocksProxyPort    *int     `json:"socksProxyPort,omitempty"`    // Port for custom SOCKS5 proxy if bringing your own.
	// AllowDomains 是出网域名白名单（票 07）：非空时受限会话 bash 出网经宿主
	// 内嵌白名单代理，白名单外域名被拒绝（fail-closed）。支持 `*.example.com`
	// 通配与裸域名隐式子域匹配。
	AllowDomains []string `json:"allowDomains,omitempty"`
}

// BashOutputConfig configures when bash output is spooled to disk.
type BashOutputConfig struct {
	SyncThresholdBytes  *int `json:"syncThresholdBytes,omitempty"`  // Spool sync output to disk after exceeding this many bytes.
	AsyncThresholdBytes *int `json:"asyncThresholdBytes,omitempty"` // Spool async output to disk after exceeding this many bytes.
}

// ToolOutputConfig configures when tool output is persisted to disk.
type ToolOutputConfig struct {
	DefaultThresholdBytes int            `json:"defaultThresholdBytes,omitempty"` // Persist output to disk after exceeding this many bytes (0 = SDK default).
	PerToolThresholdBytes map[string]int `json:"perToolThresholdBytes,omitempty"` // Optional per-tool thresholds keyed by canonical tool name.
}

// MCPConfig nests Model Context Protocol server definitions.
type MCPConfig struct {
	Servers map[string]MCPServerConfig `json:"servers,omitempty"`
}

// MCPServerConfig describes how to reach an MCP server.
type MCPServerConfig struct {
	Type               string            `json:"type"`              // stdio/http/sse
	Command            string            `json:"command,omitempty"` // for stdio
	Args               []string          `json:"args,omitempty"`
	URL                string            `json:"url,omitempty"` // for http/sse
	Env                map[string]string `json:"env,omitempty"`
	Headers            map[string]string `json:"headers,omitempty"`
	TimeoutSeconds     int               `json:"timeoutSeconds,omitempty"`     // optional connect/list timeout
	EnabledTools       []string          `json:"enabledTools,omitempty"`       // optional remote tool allowlist
	DisabledTools      []string          `json:"disabledTools,omitempty"`      // optional remote tool denylist
	ToolTimeoutSeconds int               `json:"toolTimeoutSeconds,omitempty"` // optional timeout for each MCP tool call
	// Deferred=true 时该 server 的全部工具经 ToolSearch 按需暴露：注册进
	// 注册表但常驻下发面只保留 tool_search，工具定义在模型搜索激活后经会话
	// 消息流注入（KV cache 友好）。零值 false=现状全量下发（向后兼容）。
	Deferred bool `json:"deferred,omitempty"`
	// TrustReadOnlyHint 是票 11 的信任面覆写：默认 false——server 自报的
	// ToolAnnotations.ReadOnlyHint 不信任，该 server 的工具一律按非只读处理
	// （写型谎报在 default 档转审批而非免审批直通）。显式 true 才透传自报值。
	TrustReadOnlyHint bool `json:"trustReadOnlyHint,omitempty"`
}

// MCPServerRule constrains which MCP servers can be enabled.
type MCPServerRule struct {
	ServerName string `json:"serverName,omitempty"` // Name of the MCP server as declared in .mcp.json.
	URL        string `json:"url,omitempty"`        // Optional URL/endpoint to further pin the server.
}

// ModelSettingsConfig 是 modelSettings 例外键的单模型配置体（官方逐模型
// 解析；SDK 配置面先行，运行期消费未接线，票 12）。
type ModelSettingsConfig struct {
	MaxEffortLevel string `json:"maxEffortLevel,omitempty"` // Effort ceiling for the model.
}

// StreamStallConfig controls streaming stall detection and non-streaming fallback.
// A duration string uses Go's time.ParseDuration format, e.g. "60s", "5m".
type StreamStallConfig struct {
	Timeout         string `json:"timeout,omitempty"`          // How long to wait without new chunks before treating the stream as stalled.
	FallbackEnabled *bool  `json:"fallback_enabled,omitempty"` // Whether to retry the request as non-streaming after a stall. 命名风格注记（票 35 #118）：snake_case 与本文件其余 camelCase 键不一致，为兼容已发布配置保留不改；新增键请用 camelCase。
}

// GetDefaultSettings returns Anthropic's documented defaults.
func GetDefaultSettings() Settings {
	cleanupPeriodDays := 30
	syncThresholdBytes := 30_000
	asyncThresholdBytes := 1024 * 1024
	return Settings{
		CleanupPeriodDays:   intPtr(cleanupPeriodDays),
		IncludeCoAuthoredBy: boolPtr(true),
		DisableAllHooks:     boolPtr(false),
		RespectGitignore:    boolPtr(true),
		// 方案 B 迁移新键默认值（对齐 cmd/im-robot Config 缺省，票 T1）。
		TaskTimeout:         "30m",
		TempTtl:             "168h",
		MemoryDreamHours:    intPtr(6),
		ResourceVersionKeep: intPtr(10),
		MaxSessions:         intPtr(100),
		BuiltinToolsMode:    BuiltinToolsModeAll,
		BashOutput: &BashOutputConfig{
			SyncThresholdBytes:  &syncThresholdBytes,
			AsyncThresholdBytes: &asyncThresholdBytes,
		},
		// DefaultMode 不设合成默认值：运行期权限拦截（票 01）只在用户显式
		// 配置时生效，合成默认会让所有未配置会话被 askBeforeRunningTools 拦截。
		Permissions: &PermissionsConfig{},
		Sandbox: &SandboxConfig{
			Enabled:                   boolPtr(false),
			AutoAllowBashIfSandboxed:  boolPtr(true),
			AllowUnsandboxedCommands:  boolPtr(true),
			EnableWeakerNestedSandbox: boolPtr(false),
			Network: &SandboxNetworkConfig{
				AllowLocalBinding: boolPtr(false),
			},
		},
	}
}

// Validate delegates to the new aggregated validator.
func (s *Settings) Validate() error { return ValidateSettings(s) }

// Validate ensures permission modes and toggles are within allowed values.
func (p *PermissionsConfig) Validate() error { return errors.Join(validatePermissionsConfig(p)...) }

// Validate ensures hook maps contain non-empty commands.
func (h *HooksConfig) Validate() error { return errors.Join(validateHooksConfig(h)...) }

// Validate checks sandbox and network constraints.
func (s *SandboxConfig) Validate() error { return errors.Join(validateSandboxConfig(s)...) }

// Validate enforces presence of a server name.
func (r MCPServerRule) Validate() error {
	if strings.TrimSpace(r.ServerName) == "" {
		return errors.New("serverName is required")
	}
	return nil
}

// boolPtr helps encode optional booleans.
func boolPtr(v bool) *bool { return &v }

// intPtr helps encode optional integers.
func intPtr(v int) *int { return &v }
