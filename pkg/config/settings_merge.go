package config

// This file provides pure, allocation-safe merge helpers for Settings.
// All functions return new objects and never mutate inputs.

// MergeSettings deep-merges two Settings structs (lower <- higher) and returns a new instance.
// - Scalars: higher non-zero values override lower.
// - *bool / *int pointers: higher non-nil overrides lower.
// - Maps: merged per key with higher entries overriding.
// - []string: concatenated with de-duplication, preserving order.
// - Nested structs: merged recursively.
func MergeSettings(lower, higher *Settings) *Settings {
	if lower == nil && higher == nil {
		return nil
	}
	if lower == nil {
		return cloneSettings(higher)
	}
	if higher == nil {
		return cloneSettings(lower)
	}

	result := cloneSettings(lower)

	if higher.APIKeyHelper != "" {
		result.APIKeyHelper = higher.APIKeyHelper
	}
	if higher.CleanupPeriodDays != nil {
		result.CleanupPeriodDays = intPtr(*higher.CleanupPeriodDays)
	}
	result.CompanyAnnouncements = mergeStringSlices(lower.CompanyAnnouncements, higher.CompanyAnnouncements)
	result.Env = mergeMaps(lower.Env, higher.Env)
	if higher.IncludeCoAuthoredBy != nil {
		result.IncludeCoAuthoredBy = boolPtr(*higher.IncludeCoAuthoredBy)
	}
	result.Permissions = mergePermissions(lower.Permissions, higher.Permissions)
	result.DisallowedTools = mergeStringSlices(lower.DisallowedTools, higher.DisallowedTools)
	result.Hooks = mergeHooks(lower.Hooks, higher.Hooks)
	if higher.DisableAllHooks != nil {
		result.DisableAllHooks = boolPtr(*higher.DisableAllHooks)
	}
	if higher.Model != "" {
		result.Model = higher.Model
	}
	// 官方「列表合并例外键」（票 12）：四键不参与深合并，整值取最高层
	//（settings-reference #lists-merge-instead-of-overriding）。
	if higher.FallbackModel != "" {
		result.FallbackModel = higher.FallbackModel
	}
	result.ModelPicker = replaceIfSet(lower.ModelPicker, higher.ModelPicker)
	result.AvailableModels = replaceIfSet(lower.AvailableModels, higher.AvailableModels)
	result.ModelSettings = replaceMapIfSet(lower.ModelSettings, higher.ModelSettings)
	result.MCP = mergeMCPConfig(lower.MCP, higher.MCP)
	result.LegacyMCPServers = mergeStringSlices(lower.LegacyMCPServers, higher.LegacyMCPServers)
	if higher.ForceLoginMethod != "" {
		result.ForceLoginMethod = higher.ForceLoginMethod
	}
	if higher.ForceLoginOrgUUID != "" {
		result.ForceLoginOrgUUID = higher.ForceLoginOrgUUID
	}
	result.Sandbox = mergeSandbox(lower.Sandbox, higher.Sandbox)
	result.BashOutput = mergeBashOutput(lower.BashOutput, higher.BashOutput)
	result.ToolOutput = mergeToolOutput(lower.ToolOutput, higher.ToolOutput)
	result.AllowedMcpServers = mergeMCPServerRules(lower.AllowedMcpServers, higher.AllowedMcpServers)
	result.DeniedMcpServers = mergeMCPServerRules(lower.DeniedMcpServers, higher.DeniedMcpServers)
	if higher.AWSAuthRefresh != "" {
		result.AWSAuthRefresh = higher.AWSAuthRefresh
	}
	if higher.AWSCredentialExport != "" {
		result.AWSCredentialExport = higher.AWSCredentialExport
	}
	result.StreamStall = mergeStreamStall(lower.StreamStall, higher.StreamStall)
	// 方案 B 迁移新键（票 T1）：标量取高、列表合并去重、UnknownKeys 合并去重。
	if higher.GoalMaxTurns != nil {
		result.GoalMaxTurns = intPtr(*higher.GoalMaxTurns)
	}
	if higher.TaskTimeout != "" {
		result.TaskTimeout = higher.TaskTimeout
	}
	if higher.ToolApprovalTimeout != "" {
		result.ToolApprovalTimeout = higher.ToolApprovalTimeout
	}
	if higher.CheckpointStore != nil {
		result.CheckpointStore = boolPtr(*higher.CheckpointStore)
	}
	if higher.TempDir != "" {
		result.TempDir = higher.TempDir
	}
	if higher.TempTtl != "" {
		result.TempTtl = higher.TempTtl
	}
	if higher.MemoryDreaming != nil {
		result.MemoryDreaming = boolPtr(*higher.MemoryDreaming)
	}
	if higher.MemoryDreamHours != nil {
		result.MemoryDreamHours = intPtr(*higher.MemoryDreamHours)
	}
	if higher.ResourceVersionKeep != nil {
		result.ResourceVersionKeep = intPtr(*higher.ResourceVersionKeep)
	}
	if higher.Vision != nil {
		result.Vision = boolPtr(*higher.Vision)
	}
	if higher.PluginsDir != "" {
		result.PluginsDir = higher.PluginsDir
	}
	if higher.HistoryDir != "" {
		result.HistoryDir = higher.HistoryDir
	}
	if higher.SubagentHistoryDir != "" {
		result.SubagentHistoryDir = higher.SubagentHistoryDir
	}
	if higher.MemoryDir != "" {
		result.MemoryDir = higher.MemoryDir
	}
	if higher.MaxSessions != nil {
		result.MaxSessions = intPtr(*higher.MaxSessions)
	}
	if higher.BuiltinToolsMode != "" {
		result.BuiltinToolsMode = higher.BuiltinToolsMode
	}
	result.BuiltinToolsWhitelist = mergeStringSlices(lower.BuiltinToolsWhitelist, higher.BuiltinToolsWhitelist)
	if higher.ReasoningEffort != "" {
		result.ReasoningEffort = higher.ReasoningEffort
	}
	// runtime-params 五键（票 T1.5）：标量取高（nil = 未设，保留低层/默认）。
	if higher.MaxIterations != nil {
		result.MaxIterations = intPtr(*higher.MaxIterations)
	}
	if higher.TurnTimeout != "" {
		result.TurnTimeout = higher.TurnTimeout
	}
	if higher.TokenLimit != nil {
		result.TokenLimit = intPtr(*higher.TokenLimit)
	}
	if higher.MaxToolOutputSize != nil {
		result.MaxToolOutputSize = intPtr(*higher.MaxToolOutputSize)
	}
	if higher.ToolConcurrency != nil {
		result.ToolConcurrency = intPtr(*higher.ToolConcurrency)
	}
	result.UnknownKeys = mergeStringSlices(lower.UnknownKeys, higher.UnknownKeys)
	return result
}

// mergePermissions merges permission lists with de-duplication and overrides scalar fields.
func mergePermissions(lower, higher *PermissionsConfig) *PermissionsConfig {
	if lower == nil && higher == nil {
		return nil
	}
	if lower == nil {
		return clonePermissions(higher)
	}
	if higher == nil {
		return clonePermissions(lower)
	}
	out := clonePermissions(lower)
	out.Allow = mergeStringSlices(lower.Allow, higher.Allow)
	out.Ask = mergeStringSlices(lower.Ask, higher.Ask)
	out.Deny = mergeStringSlices(lower.Deny, higher.Deny)
	out.AdditionalDirectories = mergeStringSlices(lower.AdditionalDirectories, higher.AdditionalDirectories)
	if higher.DefaultMode != "" {
		out.DefaultMode = higher.DefaultMode
	}
	if higher.DisableBypassPermissionsMode != "" {
		out.DisableBypassPermissionsMode = higher.DisableBypassPermissionsMode
	}
	return out
}

// mergeHooks merges hook matcher entries per event type.
// Higher-priority entries are appended after lower-priority ones.
func mergeHooks(lower, higher *HooksConfig) *HooksConfig {
	if lower == nil && higher == nil {
		return nil
	}
	if lower == nil {
		return cloneHooks(higher)
	}
	if higher == nil {
		return cloneHooks(lower)
	}
	out := cloneHooks(lower)
	out.PreToolUse = mergeHookEntries(lower.PreToolUse, higher.PreToolUse)
	out.PostToolUse = mergeHookEntries(lower.PostToolUse, higher.PostToolUse)
	out.SessionStart = mergeHookEntries(lower.SessionStart, higher.SessionStart)
	out.SessionEnd = mergeHookEntries(lower.SessionEnd, higher.SessionEnd)
	out.SubagentStart = mergeHookEntries(lower.SubagentStart, higher.SubagentStart)
	out.SubagentStop = mergeHookEntries(lower.SubagentStop, higher.SubagentStop)
	out.PreCompact = mergeHookEntries(lower.PreCompact, higher.PreCompact)
	out.PostCompact = mergeHookEntries(lower.PostCompact, higher.PostCompact)
	out.PreModelSwitch = mergeHookEntries(lower.PreModelSwitch, higher.PreModelSwitch)
	out.PostModelSwitch = mergeHookEntries(lower.PostModelSwitch, higher.PostModelSwitch)
	out.FileChanged = mergeHookEntries(lower.FileChanged, higher.FileChanged)
	out.Notification = mergeHookEntries(lower.Notification, higher.Notification)
	out.Stop = mergeHookEntries(lower.Stop, higher.Stop)
	// 票 05：hooks 事件面扩展第二批。
	out.UserPromptSubmit = mergeHookEntries(lower.UserPromptSubmit, higher.UserPromptSubmit)
	out.PostToolUseFailure = mergeHookEntries(lower.PostToolUseFailure, higher.PostToolUseFailure)
	out.PostToolBatch = mergeHookEntries(lower.PostToolBatch, higher.PostToolBatch)
	out.TaskCreated = mergeHookEntries(lower.TaskCreated, higher.TaskCreated)
	out.TaskCompleted = mergeHookEntries(lower.TaskCompleted, higher.TaskCompleted)
	out.Interrupt = mergeHookEntries(lower.Interrupt, higher.Interrupt)
	out.CwdChanged = mergeHookEntries(lower.CwdChanged, higher.CwdChanged)
	out.StopFailure = mergeHookEntries(lower.StopFailure, higher.StopFailure)
	out.PermissionRequest = mergeHookEntries(lower.PermissionRequest, higher.PermissionRequest)
	out.PermissionDenied = mergeHookEntries(lower.PermissionDenied, higher.PermissionDenied)
	out.PreSkillShellCommand = mergeHookEntries(lower.PreSkillShellCommand, higher.PreSkillShellCommand)
	out.Setup = mergeHookEntries(lower.Setup, higher.Setup)
	out.InstructionsLoaded = mergeHookEntries(lower.InstructionsLoaded, higher.InstructionsLoaded)
	out.ConfigChange = mergeHookEntries(lower.ConfigChange, higher.ConfigChange)
	out.DirectoryAdded = mergeHookEntries(lower.DirectoryAdded, higher.DirectoryAdded)
	out.WorktreeCreate = mergeHookEntries(lower.WorktreeCreate, higher.WorktreeCreate)
	out.WorktreeRemove = mergeHookEntries(lower.WorktreeRemove, higher.WorktreeRemove)
	return out
}

// mergeHookEntries concatenates lower and higher hook entries.
func mergeHookEntries(lower, higher []HookMatcherEntry) []HookMatcherEntry {
	if len(lower) == 0 && len(higher) == 0 {
		return nil
	}
	out := make([]HookMatcherEntry, 0, len(lower)+len(higher))
	out = append(out, cloneHookEntries(lower)...)
	out = append(out, cloneHookEntries(higher)...)
	return out
}

// cloneHookEntries deep-copies a slice of HookMatcherEntry.
func cloneHookEntries(src []HookMatcherEntry) []HookMatcherEntry {
	if len(src) == 0 {
		return nil
	}
	out := make([]HookMatcherEntry, len(src))
	for i, entry := range src {
		out[i] = HookMatcherEntry{Matcher: entry.Matcher}
		if len(entry.Hooks) > 0 {
			out[i].Hooks = make([]HookDefinition, len(entry.Hooks))
			copy(out[i].Hooks, entry.Hooks)
		}
	}
	return out
}

// mergeSandbox merges sandbox settings and their nested network config.
func mergeSandbox(lower, higher *SandboxConfig) *SandboxConfig {
	if lower == nil && higher == nil {
		return nil
	}
	if lower == nil {
		return cloneSandbox(higher)
	}
	if higher == nil {
		return cloneSandbox(lower)
	}
	out := cloneSandbox(lower)
	if higher.Enabled != nil {
		out.Enabled = boolPtr(*higher.Enabled)
	}
	if higher.AutoAllowBashIfSandboxed != nil {
		out.AutoAllowBashIfSandboxed = boolPtr(*higher.AutoAllowBashIfSandboxed)
	}
	out.ExcludedCommands = mergeStringSlices(lower.ExcludedCommands, higher.ExcludedCommands)
	if higher.AllowUnsandboxedCommands != nil {
		out.AllowUnsandboxedCommands = boolPtr(*higher.AllowUnsandboxedCommands)
	}
	if higher.EnableWeakerNestedSandbox != nil {
		out.EnableWeakerNestedSandbox = boolPtr(*higher.EnableWeakerNestedSandbox)
	}
	out.Network = mergeSandboxNetwork(lower.Network, higher.Network)
	return out
}

// mergeSandboxNetwork merges network-level sandbox knobs.
func mergeSandboxNetwork(lower, higher *SandboxNetworkConfig) *SandboxNetworkConfig {
	if lower == nil && higher == nil {
		return nil
	}
	if lower == nil {
		return cloneSandboxNetwork(higher)
	}
	if higher == nil {
		return cloneSandboxNetwork(lower)
	}
	out := cloneSandboxNetwork(lower)
	out.AllowUnixSockets = mergeStringSlices(lower.AllowUnixSockets, higher.AllowUnixSockets)
	out.AllowDomains = mergeStringSlices(lower.AllowDomains, higher.AllowDomains)
	if higher.AllowLocalBinding != nil {
		out.AllowLocalBinding = boolPtr(*higher.AllowLocalBinding)
	}
	if higher.HTTPProxyPort != nil {
		v := *higher.HTTPProxyPort
		out.HTTPProxyPort = &v
	}
	if higher.SocksProxyPort != nil {
		v := *higher.SocksProxyPort
		out.SocksProxyPort = &v
	}
	return out
}

func mergeBashOutput(lower, higher *BashOutputConfig) *BashOutputConfig {
	if lower == nil && higher == nil {
		return nil
	}
	if lower == nil {
		return cloneBashOutput(higher)
	}
	if higher == nil {
		return cloneBashOutput(lower)
	}
	out := cloneBashOutput(lower)
	if higher.SyncThresholdBytes != nil {
		v := *higher.SyncThresholdBytes
		out.SyncThresholdBytes = &v
	}
	if higher.AsyncThresholdBytes != nil {
		v := *higher.AsyncThresholdBytes
		out.AsyncThresholdBytes = &v
	}
	return out
}

func mergeToolOutput(lower, higher *ToolOutputConfig) *ToolOutputConfig {
	if lower == nil && higher == nil {
		return nil
	}
	if lower == nil {
		return cloneToolOutput(higher)
	}
	if higher == nil {
		return cloneToolOutput(lower)
	}
	out := cloneToolOutput(lower)
	if higher.DefaultThresholdBytes != 0 {
		out.DefaultThresholdBytes = higher.DefaultThresholdBytes
	}
	out.PerToolThresholdBytes = mergeIntMap(lower.PerToolThresholdBytes, higher.PerToolThresholdBytes)
	return out
}

// mergeMaps merges string maps; higher values override lower keys.
func mergeMaps(lower, higher map[string]string) map[string]string {
	if len(lower) == 0 && len(higher) == 0 {
		return nil
	}
	out := make(map[string]string, len(lower)+len(higher))
	for k, v := range lower {
		out[k] = v
	}
	for k, v := range higher {
		out[k] = v
	}
	return out
}

func mergeIntMap(lower, higher map[string]int) map[string]int {
	if len(lower) == 0 && len(higher) == 0 {
		return nil
	}
	out := make(map[string]int, len(lower)+len(higher))
	for k, v := range lower {
		out[k] = v
	}
	for k, v := range higher {
		out[k] = v
	}
	return out
}

// mergeStringSlices appends slices and removes duplicates while preserving order.
func mergeStringSlices(lower, higher []string) []string {
	if len(lower) == 0 && len(higher) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(lower)+len(higher))
	out := make([]string, 0, len(lower)+len(higher))
	for _, v := range lower {
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	for _, v := range higher {
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

// replaceIfSet 是官方「列表合并例外键」的整替原语：高层非空整值替换，低层
// 非空且高层为空时保留低层（票 12）。
func replaceIfSet(lower, higher []string) []string {
	if len(higher) > 0 {
		return append([]string(nil), higher...)
	}
	if len(lower) == 0 {
		return nil
	}
	return append([]string(nil), lower...)
}

// replaceMapIfSet 是例外键 map 版整替原语：语义同 replaceIfSet（整值取最高
// 定义者，不逐键合并，票 12）。
func replaceMapIfSet[K comparable, V any](lower, higher map[K]V) map[K]V {
	if len(higher) > 0 {
		out := make(map[K]V, len(higher))
		for k, v := range higher {
			out[k] = v
		}
		return out
	}
	if len(lower) == 0 {
		return nil
	}
	out := make(map[K]V, len(lower))
	for k, v := range lower {
		out[k] = v
	}
	return out
}

func mergeStreamStall(lower, higher *StreamStallConfig) *StreamStallConfig {
	if lower == nil && higher == nil {
		return nil
	}
	if lower == nil {
		return cloneStreamStall(higher)
	}
	if higher == nil {
		return cloneStreamStall(lower)
	}
	out := cloneStreamStall(lower)
	if higher.Timeout != "" {
		out.Timeout = higher.Timeout
	}
	if higher.FallbackEnabled != nil {
		out.FallbackEnabled = boolPtr(*higher.FallbackEnabled)
	}
	return out
}

func mergeMCPConfig(lower, higher *MCPConfig) *MCPConfig {
	if lower == nil && higher == nil {
		return nil
	}
	if lower == nil {
		return cloneMCPConfig(higher)
	}
	if higher == nil {
		return cloneMCPConfig(lower)
	}
	out := cloneMCPConfig(lower)
	if len(higher.Servers) > 0 {
		if out.Servers == nil {
			out.Servers = make(map[string]MCPServerConfig, len(higher.Servers))
		}
		for name, cfg := range higher.Servers {
			out.Servers[name] = cloneMCPServerConfig(cfg)
		}
	}
	return out
}

func mergeMCPServerRules(lower, higher []MCPServerRule) []MCPServerRule {
	if len(higher) > 0 {
		return append([]MCPServerRule(nil), higher...)
	}
	if len(lower) == 0 {
		return nil
	}
	return append([]MCPServerRule(nil), lower...)
}

// --- cloning helpers (keep private to avoid aliasing callers) ---

func cloneSettings(src *Settings) *Settings {
	if src == nil {
		return nil
	}
	out := *src
	out.CompanyAnnouncements = mergeStringSlices(nil, src.CompanyAnnouncements)
	out.Env = mergeMaps(nil, src.Env)
	out.IncludeCoAuthoredBy = cloneBoolPtr(src.IncludeCoAuthoredBy)
	out.Permissions = clonePermissions(src.Permissions)
	out.DisallowedTools = mergeStringSlices(nil, src.DisallowedTools)
	out.Hooks = cloneHooks(src.Hooks)
	out.DisableAllHooks = cloneBoolPtr(src.DisableAllHooks)
	out.ModelPicker = replaceIfSet(nil, src.ModelPicker)
	out.AvailableModels = replaceIfSet(nil, src.AvailableModels)
	out.ModelSettings = replaceMapIfSet(nil, src.ModelSettings)
	out.Sandbox = cloneSandbox(src.Sandbox)
	out.BashOutput = cloneBashOutput(src.BashOutput)
	out.ToolOutput = cloneToolOutput(src.ToolOutput)
	out.AllowedMcpServers = mergeMCPServerRules(nil, src.AllowedMcpServers)
	out.DeniedMcpServers = mergeMCPServerRules(nil, src.DeniedMcpServers)
	out.MCP = cloneMCPConfig(src.MCP)
	out.LegacyMCPServers = mergeStringSlices(nil, src.LegacyMCPServers)
	out.StreamStall = cloneStreamStall(src.StreamStall)
	// 方案 B 迁移新键深拷贝（票 T1）。
	out.BuiltinToolsWhitelist = mergeStringSlices(nil, src.BuiltinToolsWhitelist)
	out.UnknownKeys = mergeStringSlices(nil, src.UnknownKeys)
	// 票 35 #118：残余指针族字段深拷贝——out := *src 浅拷贝会让上面清单外
	// 的 *bool/*int 字段在副本与源间共享底值，副本写穿源值。逐一补齐。
	if src.RespectGitignore != nil {
		out.RespectGitignore = cloneBoolPtr(src.RespectGitignore)
	}
	if src.CleanupPeriodDays != nil {
		out.CleanupPeriodDays = intPtr(*src.CleanupPeriodDays)
	}
	if src.GoalMaxTurns != nil {
		out.GoalMaxTurns = intPtr(*src.GoalMaxTurns)
	}
	if src.CheckpointStore != nil {
		out.CheckpointStore = cloneBoolPtr(src.CheckpointStore)
	}
	if src.MemoryDreaming != nil {
		out.MemoryDreaming = cloneBoolPtr(src.MemoryDreaming)
	}
	if src.MemoryDreamHours != nil {
		out.MemoryDreamHours = intPtr(*src.MemoryDreamHours)
	}
	if src.ResourceVersionKeep != nil {
		out.ResourceVersionKeep = intPtr(*src.ResourceVersionKeep)
	}
	if src.Vision != nil {
		out.Vision = cloneBoolPtr(src.Vision)
	}
	if src.MaxSessions != nil {
		out.MaxSessions = intPtr(*src.MaxSessions)
	}
	if src.MaxIterations != nil {
		out.MaxIterations = intPtr(*src.MaxIterations)
	}
	if src.TokenLimit != nil {
		out.TokenLimit = intPtr(*src.TokenLimit)
	}
	if src.MaxToolOutputSize != nil {
		out.MaxToolOutputSize = intPtr(*src.MaxToolOutputSize)
	}
	if src.ToolConcurrency != nil {
		out.ToolConcurrency = intPtr(*src.ToolConcurrency)
	}
	return &out
}

func clonePermissions(src *PermissionsConfig) *PermissionsConfig {
	if src == nil {
		return nil
	}
	out := *src
	out.Allow = mergeStringSlices(nil, src.Allow)
	out.Ask = mergeStringSlices(nil, src.Ask)
	out.Deny = mergeStringSlices(nil, src.Deny)
	out.AdditionalDirectories = mergeStringSlices(nil, src.AdditionalDirectories)
	return &out
}

func cloneHooks(src *HooksConfig) *HooksConfig {
	if src == nil {
		return nil
	}
	out := *src
	out.PreToolUse = cloneHookEntries(src.PreToolUse)
	out.PostToolUse = cloneHookEntries(src.PostToolUse)
	out.SessionStart = cloneHookEntries(src.SessionStart)
	out.SessionEnd = cloneHookEntries(src.SessionEnd)
	out.SubagentStart = cloneHookEntries(src.SubagentStart)
	out.SubagentStop = cloneHookEntries(src.SubagentStop)
	out.PreCompact = cloneHookEntries(src.PreCompact)
	out.PostCompact = cloneHookEntries(src.PostCompact)
	out.PreModelSwitch = cloneHookEntries(src.PreModelSwitch)
	out.PostModelSwitch = cloneHookEntries(src.PostModelSwitch)
	out.FileChanged = cloneHookEntries(src.FileChanged)
	out.Notification = cloneHookEntries(src.Notification)
	out.Stop = cloneHookEntries(src.Stop)
	// 票 05：hooks 事件面扩展第二批。
	out.UserPromptSubmit = cloneHookEntries(src.UserPromptSubmit)
	out.PostToolUseFailure = cloneHookEntries(src.PostToolUseFailure)
	out.PostToolBatch = cloneHookEntries(src.PostToolBatch)
	out.TaskCreated = cloneHookEntries(src.TaskCreated)
	out.TaskCompleted = cloneHookEntries(src.TaskCompleted)
	out.Interrupt = cloneHookEntries(src.Interrupt)
	out.CwdChanged = cloneHookEntries(src.CwdChanged)
	out.StopFailure = cloneHookEntries(src.StopFailure)
	out.PermissionRequest = cloneHookEntries(src.PermissionRequest)
	out.PermissionDenied = cloneHookEntries(src.PermissionDenied)
	out.PreSkillShellCommand = cloneHookEntries(src.PreSkillShellCommand)
	out.Setup = cloneHookEntries(src.Setup)
	out.InstructionsLoaded = cloneHookEntries(src.InstructionsLoaded)
	out.ConfigChange = cloneHookEntries(src.ConfigChange)
	out.DirectoryAdded = cloneHookEntries(src.DirectoryAdded)
	out.WorktreeCreate = cloneHookEntries(src.WorktreeCreate)
	out.WorktreeRemove = cloneHookEntries(src.WorktreeRemove)
	return &out
}

func cloneSandbox(src *SandboxConfig) *SandboxConfig {
	if src == nil {
		return nil
	}
	out := *src
	out.Enabled = cloneBoolPtr(src.Enabled)
	out.AutoAllowBashIfSandboxed = cloneBoolPtr(src.AutoAllowBashIfSandboxed)
	out.ExcludedCommands = mergeStringSlices(nil, src.ExcludedCommands)
	out.AllowUnsandboxedCommands = cloneBoolPtr(src.AllowUnsandboxedCommands)
	out.EnableWeakerNestedSandbox = cloneBoolPtr(src.EnableWeakerNestedSandbox)
	out.Network = cloneSandboxNetwork(src.Network)
	return &out
}

func cloneSandboxNetwork(src *SandboxNetworkConfig) *SandboxNetworkConfig {
	if src == nil {
		return nil
	}
	out := *src
	out.AllowUnixSockets = mergeStringSlices(nil, src.AllowUnixSockets)
	out.AllowDomains = mergeStringSlices(nil, src.AllowDomains)
	if src.HTTPProxyPort != nil {
		v := *src.HTTPProxyPort
		out.HTTPProxyPort = &v
	}
	if src.SocksProxyPort != nil {
		v := *src.SocksProxyPort
		out.SocksProxyPort = &v
	}
	out.AllowLocalBinding = cloneBoolPtr(src.AllowLocalBinding)
	return &out
}

func cloneBashOutput(src *BashOutputConfig) *BashOutputConfig {
	if src == nil {
		return nil
	}
	out := *src
	if src.SyncThresholdBytes != nil {
		v := *src.SyncThresholdBytes
		out.SyncThresholdBytes = &v
	} else {
		out.SyncThresholdBytes = nil
	}
	if src.AsyncThresholdBytes != nil {
		v := *src.AsyncThresholdBytes
		out.AsyncThresholdBytes = &v
	} else {
		out.AsyncThresholdBytes = nil
	}
	return &out
}

func cloneToolOutput(src *ToolOutputConfig) *ToolOutputConfig {
	if src == nil {
		return nil
	}
	out := *src
	out.PerToolThresholdBytes = mergeIntMap(nil, src.PerToolThresholdBytes)
	return &out
}

func cloneMCPConfig(src *MCPConfig) *MCPConfig {
	if src == nil {
		return nil
	}
	out := &MCPConfig{}
	if len(src.Servers) > 0 {
		out.Servers = make(map[string]MCPServerConfig, len(src.Servers))
		for name, cfg := range src.Servers {
			out.Servers[name] = cloneMCPServerConfig(cfg)
		}
	}
	return out
}

func cloneMCPServerConfig(src MCPServerConfig) MCPServerConfig {
	out := src
	out.Args = mergeStringSlices(nil, src.Args)
	out.Env = mergeMaps(nil, src.Env)
	out.Headers = mergeMaps(nil, src.Headers)
	out.EnabledTools = mergeStringSlices(nil, src.EnabledTools)
	out.DisabledTools = mergeStringSlices(nil, src.DisabledTools)
	return out
}

func cloneStreamStall(src *StreamStallConfig) *StreamStallConfig {
	if src == nil {
		return nil
	}
	out := *src
	out.FallbackEnabled = cloneBoolPtr(src.FallbackEnabled)
	return &out
}

func cloneBoolPtr(v *bool) *bool {
	if v == nil {
		return nil
	}
	return boolPtr(*v)
}
