package config

// KeyMeta 是单个 settings 键的机器可读元数据（票 T1：键清单单一来源）。
type KeyMeta struct {
	// Name 是 settings.json 里的 camelCase 键名。
	Name string `json:"name"`
	// Type 是值类型：string / int / bool / string[] / enum（枚举域见 Enum）。
	Type string `json:"type"`
	// Default 是默认值（nil = 无合成默认，消费方兜底）。仅基础类型可 JSON 序列化。
	Default any `json:"default,omitempty"`
	// Scope 是键作用域（user / project / local）。
	Scope string `json:"scope"`
	// Effective 是生效时机：restart = 改后需重启进程；live = 立即生效。
	Effective string `json:"effective"`
	// Description 是键的简短说明（schema description 复用同一文案）。
	Description string `json:"description"`
	// Enum 是枚举域（仅 enum 类型键非空）。
	Enum []string `json:"enum,omitempty"`
}

// Keys 返回 settings.json 全部顶层键的元数据清单（键名/类型/默认值/作用域/
// 生效时机）。键清单单一来源在此：schema/settings.schema.json 由一致性测试
// 钉住与本清单字段集一致（票 T1）。
//
// 作用域口径：本 SDK 四层（global/global-local/project/local）均可用同键，
// Scope 统一填 "project"（配置性 agent 行为键的宿主惯例层），供 H5 徽标展示。
func Keys() []KeyMeta {
	restart := "restart"
	live := "live"
	scope := "project"
	return []KeyMeta{
		{Name: "apiKeyHelper", Type: "string", Scope: scope, Effective: restart, Description: "Script that returns an API key for outbound model calls."},
		{Name: "cleanupPeriodDays", Type: "int", Default: 30, Scope: scope, Effective: restart, Description: "Days to retain chat history locally."},
		{Name: "companyAnnouncements", Type: "string[]", Scope: scope, Effective: restart, Description: "Startup announcements rotated randomly."},
		{Name: "env", Type: "map", Scope: scope, Effective: restart, Description: "Environment variables applied to every session."},
		{Name: "includeCoAuthoredBy", Type: "bool", Default: true, Scope: scope, Effective: restart, Description: "Append co-authored-by to commits/PRs."},
		{Name: "permissions", Type: "object", Scope: scope, Effective: restart, Description: "Tool permission rules and defaults."},
		{Name: "disallowedTools", Type: "string[]", Scope: scope, Effective: restart, Description: "Tool blacklist; disallowed tools are not registered."},
		{Name: "hooks", Type: "object", Scope: scope, Effective: restart, Description: "Hook commands to run around tool execution."},
		{Name: "disableAllHooks", Type: "bool", Default: false, Scope: scope, Effective: restart, Description: "Force-disable all hooks."},
		{Name: "model", Type: "string", Scope: scope, Effective: restart, Description: "Override default model id."},
		{Name: "fallbackModel", Type: "string", Scope: scope, Effective: restart, Description: "Fallback model chain; whole-value takes the highest layer."},
		{Name: "modelPicker", Type: "string[]", Scope: scope, Effective: restart, Description: "Model picker list; whole-value takes the highest layer."},
		{Name: "availableModels", Type: "string[]", Scope: scope, Effective: restart, Description: "Available model list; whole-value takes the highest layer."},
		{Name: "modelSettings", Type: "map", Scope: scope, Effective: restart, Description: "Per-model settings; whole-value takes the highest layer."},
		{Name: "mcp", Type: "object", Scope: scope, Effective: restart, Description: "MCP server definitions keyed by name."},
		{Name: "mcpServers", Type: "string[]", Scope: scope, Effective: restart, Description: "Deprecated list format; migrate to mcp.servers."},
		{Name: "forceLoginMethod", Type: "enum", Enum: []string{"claudeai", "console"}, Scope: scope, Effective: restart, Description: "Restrict login method."},
		{Name: "forceLoginOrgUUID", Type: "string", Scope: scope, Effective: restart, Description: "Org UUID to auto-select during login."},
		{Name: "sandbox", Type: "object", Scope: scope, Effective: restart, Description: "Bash sandbox configuration."},
		{Name: "bashOutput", Type: "object", Scope: scope, Effective: restart, Description: "Thresholds for spooling bash output to disk."},
		{Name: "toolOutput", Type: "object", Scope: scope, Effective: restart, Description: "Thresholds for persisting large tool outputs to disk."},
		{Name: "allowedMcpServers", Type: "object[]", Scope: scope, Effective: restart, Description: "Managed allowlist of MCP servers."},
		{Name: "deniedMcpServers", Type: "object[]", Scope: scope, Effective: restart, Description: "Managed denylist of MCP servers."},
		{Name: "awsAuthRefresh", Type: "string", Scope: scope, Effective: restart, Description: "Script to refresh AWS SSO credentials."},
		{Name: "awsCredentialExport", Type: "string", Scope: scope, Effective: restart, Description: "Script that prints JSON AWS credentials."},
		{Name: "respectGitignore", Type: "bool", Default: true, Scope: scope, Effective: restart, Description: "Glob/Grep tools respect .gitignore patterns."},
		{Name: "streamStall", Type: "object", Scope: scope, Effective: restart, Description: "Streaming stall detection and fallback behaviour."},
		// --- 方案 B 迁移新键（票 T1）---
		{Name: "goalMaxTurns", Type: "int", Scope: scope, Effective: restart, Description: "Maximum turns per goal."},
		{Name: "taskTimeout", Type: "string", Default: "30m", Scope: scope, Effective: restart, Description: "Overall task timeout (Go duration, e.g. 30m)."},
		{Name: "toolApprovalTimeout", Type: "string", Scope: scope, Effective: restart, Description: "Tool approval wait timeout (Go duration)."},
		{Name: "checkpointStore", Type: "bool", Scope: scope, Effective: restart, Description: "Enable session checkpoint storage."},
		{Name: "tempDir", Type: "string", Scope: scope, Effective: restart, Description: "Temp file directory (relative to project root)."},
		{Name: "tempTtl", Type: "string", Default: "168h", Scope: scope, Effective: restart, Description: "Temp file retention (Go duration, e.g. 168h)."},
		{Name: "memoryDreaming", Type: "bool", Scope: scope, Effective: restart, Description: "Enable memory dreaming (consolidation)."},
		{Name: "memoryDreamHours", Type: "int", Default: 6, Scope: scope, Effective: restart, Description: "Memory dreaming interval in hours."},
		{Name: "resourceVersionKeep", Type: "int", Default: 10, Scope: scope, Effective: restart, Description: "Resource versions to keep."},
		{Name: "vision", Type: "bool", Scope: scope, Effective: restart, Description: "Enable vision (image input)."},
		{Name: "pluginsDir", Type: "string", Scope: scope, Effective: restart, Description: "Plugins directory (relative to project root)."},
		{Name: "historyDir", Type: "string", Scope: scope, Effective: restart, Description: "Session history directory (relative to project root)."},
		{Name: "subagentHistoryDir", Type: "string", Scope: scope, Effective: restart, Description: "Subagent history directory (relative to project root)."},
		{Name: "memoryDir", Type: "string", Scope: scope, Effective: restart, Description: "Memory directory (relative to project root)."},
		{Name: "maxSessions", Type: "int", Default: 100, Scope: scope, Effective: restart, Description: "Maximum concurrent sessions."},
		{Name: "builtinToolsMode", Type: "enum", Enum: []string{BuiltinToolsModeAll, BuiltinToolsModeWhitelist, BuiltinToolsModeNone}, Default: BuiltinToolsModeAll, Scope: scope, Effective: restart, Description: "How builtin tools are exposed: all, whitelist or none."},
		{Name: "builtinToolsWhitelist", Type: "string[]", Scope: scope, Effective: restart, Description: "Builtin tool allowlist used when builtinToolsMode is whitelist."},
		{Name: "reasoningEffort", Type: "enum", Enum: []string{"low", "medium", "high"}, Scope: scope, Effective: live, Description: "Reasoning effort level; takes effect immediately."},
		// --- runtime-params 五键（票 T1.5）---
		{Name: "maxIterations", Type: "int", Scope: scope, Effective: restart, Description: "Max model-call iterations per turn (0 = SDK default)."},
		{Name: "turnTimeout", Type: "string", Scope: scope, Effective: restart, Description: "Per-turn overall timeout (Go duration, empty = SDK default)."},
		{Name: "tokenLimit", Type: "int", Scope: scope, Effective: restart, Description: "Per-turn token budget limit (0 = SDK default)."},
		{Name: "maxToolOutputSize", Type: "int", Scope: scope, Effective: restart, Description: "Tool output truncation threshold in bytes (0 = SDK default)."},
		{Name: "toolConcurrency", Type: "int", Scope: scope, Effective: restart, Description: "Max concurrent tool executions (0 = SDK default)."},
		{Name: "unknownKeys", Type: "string[]", Scope: scope, Effective: restart, Description: "Diagnostic: unknown keys found by the loader (not settable)."},
	}
}
