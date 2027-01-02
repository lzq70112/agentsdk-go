package config

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

var (
	toolNamePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]*$`)
)

// ValidateSettings checks the merged Settings structure for logical consistency.
// Aggregates all failures using errors.Join so callers can surface every issue at once.
func ValidateSettings(s *Settings) error {
	if s == nil {
		return errors.New("settings is nil")
	}

	var errs []error

	// model
	if strings.TrimSpace(s.Model) == "" {
		errs = append(errs, errors.New("model is required"))
	}

	// permissions
	errs = append(errs, validatePermissionsConfig(s.Permissions)...)

	// hooks
	errs = append(errs, validateHooksConfig(s.Hooks)...)

	// sandbox
	errs = append(errs, validateSandboxConfig(s.Sandbox)...)

	// bash output spooling thresholds
	errs = append(errs, validateBashOutputConfig(s.BashOutput)...)

	// tool output persistence thresholds
	errs = append(errs, validateToolOutputConfig(s.ToolOutput)...)

	// mcp
	errs = append(errs, validateMCPConfig(s.MCP, s.LegacyMCPServers)...)

	// force login options
	errs = append(errs, validateForceLoginConfig(s.ForceLoginMethod, s.ForceLoginOrgUUID)...)

	// 方案 B 迁移新键（票 T1）。
	errs = append(errs, validateBehaviorKeys(s)...)

	if len(errs) == 0 {
		return nil
	}
	return errors.Join(errs...)
}

// validateBehaviorKeys 校验方案 B 迁移新键：duration 字符串可解析、阈值 >0、
// 枚举域。错误带键路径（spec 用户故事 7）。
func validateBehaviorKeys(s *Settings) []error {
	var errs []error

	if s.GoalMaxTurns != nil && *s.GoalMaxTurns <= 0 {
		errs = append(errs, fmt.Errorf("goalMaxTurns must be >0, got %d", *s.GoalMaxTurns))
	}
	if err := validateDurationKey("taskTimeout", s.TaskTimeout); err != nil {
		errs = append(errs, err)
	}
	if err := validateDurationKey("toolApprovalTimeout", s.ToolApprovalTimeout); err != nil {
		errs = append(errs, err)
	}
	if err := validateDurationKey("tempTtl", s.TempTtl); err != nil {
		errs = append(errs, err)
	}
	if s.MemoryDreamHours != nil && *s.MemoryDreamHours <= 0 {
		errs = append(errs, fmt.Errorf("memoryDreamHours must be >0, got %d", *s.MemoryDreamHours))
	}
	if s.ResourceVersionKeep != nil && *s.ResourceVersionKeep <= 0 {
		errs = append(errs, fmt.Errorf("resourceVersionKeep must be >0, got %d", *s.ResourceVersionKeep))
	}
	if s.MaxSessions != nil && *s.MaxSessions <= 0 {
		errs = append(errs, fmt.Errorf("maxSessions must be >0, got %d", *s.MaxSessions))
	}

	switch s.BuiltinToolsMode {
	case "", BuiltinToolsModeAll, BuiltinToolsModeWhitelist, BuiltinToolsModeNone:
		if s.BuiltinToolsMode == BuiltinToolsModeWhitelist && len(s.BuiltinToolsWhitelist) == 0 {
			errs = append(errs, errors.New("builtinToolsWhitelist must not be empty when builtinToolsMode is \"whitelist\""))
		}
	default:
		errs = append(errs, fmt.Errorf("builtinToolsMode %q is not supported (must be all, whitelist or none)", s.BuiltinToolsMode))
	}
	for i, tool := range s.BuiltinToolsWhitelist {
		if err := validateToolName(tool); err != nil {
			errs = append(errs, fmt.Errorf("builtinToolsWhitelist[%d]: %w", i, err))
		}
	}

	if err := validateReasoningEffort(s.ReasoningEffort); err != nil {
		errs = append(errs, err)
	}

	// runtime-params 五键（票 T1.5）：阈值非 0 必须正，duration 非空可解析。
	for _, c := range []struct {
		name string
		v    *int
	}{
		{"maxIterations", s.MaxIterations},
		{"tokenLimit", s.TokenLimit},
		{"maxToolOutputSize", s.MaxToolOutputSize},
		{"toolConcurrency", s.ToolConcurrency},
	} {
		if c.v != nil && *c.v < 0 {
			errs = append(errs, fmt.Errorf("%s must be >=0 (0 = SDK default), got %d", c.name, *c.v))
		}
	}
	if err := validateDurationKey("turnTimeout", s.TurnTimeout); err != nil {
		errs = append(errs, err)
	}
	return errs
}

// validateDurationKey 校验 duration 字符串键（空值放行=未配置）。
func validateDurationKey(key, value string) error {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	if _, err := time.ParseDuration(value); err != nil {
		return fmt.Errorf("%s %q is not a valid duration (e.g. \"30m\", \"168h\")", key, value)
	}
	return nil
}

// validateReasoningEffort 校验顶级 reasoningEffort 枚举域（空值放行；对齐
// Anthropic effort 档位）。
func validateReasoningEffort(effort string) error {
	switch strings.TrimSpace(effort) {
	case "", "low", "medium", "high":
		return nil
	default:
		return fmt.Errorf("reasoningEffort %q is not supported (must be low, medium or high)", effort)
	}
}

func validatePermissionsConfig(p *PermissionsConfig) []error {
	if p == nil {
		return nil
	}
	var errs []error

	mode := strings.TrimSpace(p.DefaultMode)
	switch mode {
	case "askBeforeRunningTools", "acceptReadOnly", "acceptEdits", "bypassPermissions":
	case "plan":
		// 票 09：plan 模式（只读研究态，进出经 EnterPlanMode/ExitPlanMode）。
	case "":
		// 未配置 = 运行期不按模式拦截（仅 deny/allow 规则生效）。历史版本
		// defaultMode 必填校验会让 loader 合成默认值渗透进每次会话；票 01
		// 起 defaultMode 只在用户显式配置时生效，故空值放行。
	default:
		errs = append(errs, fmt.Errorf("permissions.defaultMode %q is not supported", mode))
	}

	if p.DisableBypassPermissionsMode != "" && p.DisableBypassPermissionsMode != "disable" {
		errs = append(errs, fmt.Errorf("permissions.disableBypassPermissionsMode must be \"disable\", got %q", p.DisableBypassPermissionsMode))
	}

	errs = append(errs, validateRuleSlice("permissions.allow", p.Allow)...)
	errs = append(errs, validateRuleSlice("permissions.ask", p.Ask)...)
	errs = append(errs, validateRuleSlice("permissions.deny", p.Deny)...)

	for i, dir := range p.AdditionalDirectories {
		if strings.TrimSpace(dir) == "" {
			errs = append(errs, fmt.Errorf("permissions.additionalDirectories[%d] is empty", i))
		}
	}

	return errs
}

func validateRuleSlice(label string, rules []string) []error {
	var errs []error
	for i, rule := range rules {
		if err := validatePermissionRule(rule); err != nil {
			errs = append(errs, fmt.Errorf("%s[%d]: %w", label, i, err))
		}
	}
	return errs
}

// validatePermissionRule enforces the Tool(target) pattern used by allow/ask/deny.
func validatePermissionRule(rule string) error {
	rule = strings.TrimSpace(rule)
	if rule == "" {
		return errors.New("permission rule is empty")
	}

	if !strings.Contains(rule, "(") {
		return nil
	}

	if !strings.HasSuffix(rule, ")") {
		return fmt.Errorf("permission rule %q must end with )", rule)
	}
	if strings.Count(rule, "(") != 1 || strings.Count(rule, ")") != 1 {
		return fmt.Errorf("permission rule %q must look like Tool(pattern)", rule)
	}
	open := strings.IndexRune(rule, '(')
	tool := rule[:open]
	target := rule[open+1 : len(rule)-1]
	if err := validateToolName(tool); err != nil {
		return fmt.Errorf("invalid tool name: %w", err)
	}
	if strings.TrimSpace(target) == "" {
		return fmt.Errorf("permission rule %q target is empty", rule)
	}
	return nil
}

// validateToolName ensures hooks and permission prefixes use a predictable charset.
func validateToolName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("tool name is empty")
	}
	if !toolNamePattern.MatchString(name) {
		return fmt.Errorf("tool name %q must match %s", name, toolNamePattern.String())
	}
	return nil
}

// validateToolPattern accepts literal tool names, wildcard "*", and arbitrary regex patterns.
// Selector in pkg/hooks compiles the provided string, so we enforce regex validity here
// while still allowing the catch-all wildcard used in configs.
func validateToolPattern(pattern string) error {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return errors.New("tool pattern is empty")
	}
	if pattern == "*" {
		return nil
	}
	if _, err := regexp.Compile(pattern); err != nil {
		return fmt.Errorf("tool pattern %q is not a valid regexp: %w", pattern, err)
	}
	return nil
}

// validateHooksConfig 校验 hooks 配置。校验范围注记（票 36 #120）：本函数
// 只校验官方 7 事件面（PreToolUse/PostToolUse/SessionStart/SessionEnd/
// SubagentStart/SubagentStop/Stop）；票 05/12 扩展的中间层事件
// （PreCompact、Notification、Setup 等见 HooksConfig 其余字段）不在此校验、
// 原样透传——最小实现不改透传行为，此处仅显式声明范围，防止被误读为全覆盖。
func validateHooksConfig(h *HooksConfig) []error {
	if h == nil {
		return nil
	}
	var errs []error
	errs = append(errs, validateHookEntries("hooks.PreToolUse", h.PreToolUse)...)
	errs = append(errs, validateHookEntries("hooks.PostToolUse", h.PostToolUse)...)
	errs = append(errs, validateHookEntries("hooks.SessionStart", h.SessionStart)...)
	errs = append(errs, validateHookEntries("hooks.SessionEnd", h.SessionEnd)...)
	errs = append(errs, validateHookEntries("hooks.SubagentStart", h.SubagentStart)...)
	errs = append(errs, validateHookEntries("hooks.SubagentStop", h.SubagentStop)...)
	errs = append(errs, validateHookEntries("hooks.Stop", h.Stop)...)
	return errs
}

func validateHookEntries(label string, entries []HookMatcherEntry) []error {
	if len(entries) == 0 {
		return nil
	}
	var errs []error
	for i, entry := range entries {
		if entry.Matcher != "" && entry.Matcher != "*" {
			if err := validateToolPattern(entry.Matcher); err != nil {
				errs = append(errs, fmt.Errorf("%s[%d].matcher: %w", label, i, err))
			}
		}
		if len(entry.Hooks) == 0 {
			errs = append(errs, fmt.Errorf("%s[%d]: hooks array is empty", label, i))
			continue
		}
		for j, hook := range entry.Hooks {
			switch hook.Type {
			case "command", "":
				if strings.TrimSpace(hook.Command) == "" {
					errs = append(errs, fmt.Errorf("%s[%d].hooks[%d]: command is required for type %q", label, i, j, hook.Type))
				}
			case "prompt":
				if strings.TrimSpace(hook.Prompt) == "" {
					errs = append(errs, fmt.Errorf("%s[%d].hooks[%d]: prompt is required for type \"prompt\"", label, i, j))
				}
			case "agent":
				// agent hooks require a prompt
				if strings.TrimSpace(hook.Prompt) == "" {
					errs = append(errs, fmt.Errorf("%s[%d].hooks[%d]: prompt is required for type \"agent\"", label, i, j))
				}
			default:
				errs = append(errs, fmt.Errorf("%s[%d].hooks[%d]: unsupported type %q", label, i, j, hook.Type))
			}
			if hook.Timeout < 0 {
				errs = append(errs, fmt.Errorf("%s[%d].hooks[%d]: timeout must be >= 0", label, i, j))
			}
		}
	}
	return errs
}

func validateSandboxConfig(s *SandboxConfig) []error {
	if s == nil {
		return nil
	}
	var errs []error
	for i, cmd := range s.ExcludedCommands {
		if strings.TrimSpace(cmd) == "" {
			errs = append(errs, fmt.Errorf("sandbox.excludedCommands[%d] is empty", i))
		}
	}
	if s.Network != nil {
		if s.Network.HTTPProxyPort != nil {
			if err := validatePortRange(*s.Network.HTTPProxyPort); err != nil {
				errs = append(errs, fmt.Errorf("sandbox.network.httpProxyPort: %w", err))
			}
		}
		if s.Network.SocksProxyPort != nil {
			if err := validatePortRange(*s.Network.SocksProxyPort); err != nil {
				errs = append(errs, fmt.Errorf("sandbox.network.socksProxyPort: %w", err))
			}
		}
	}
	return errs
}

func validateBashOutputConfig(cfg *BashOutputConfig) []error {
	if cfg == nil {
		return nil
	}
	var errs []error
	if cfg.SyncThresholdBytes != nil {
		if v := *cfg.SyncThresholdBytes; v <= 0 {
			errs = append(errs, fmt.Errorf("bashOutput.syncThresholdBytes must be >0, got %d", v))
		}
	}
	if cfg.AsyncThresholdBytes != nil {
		if v := *cfg.AsyncThresholdBytes; v <= 0 {
			errs = append(errs, fmt.Errorf("bashOutput.asyncThresholdBytes must be >0, got %d", v))
		}
	}
	return errs
}

func validateToolOutputConfig(cfg *ToolOutputConfig) []error {
	if cfg == nil {
		return nil
	}

	var errs []error
	if cfg.DefaultThresholdBytes < 0 {
		errs = append(errs, fmt.Errorf("toolOutput.defaultThresholdBytes must be >=0, got %d", cfg.DefaultThresholdBytes))
	}

	if len(cfg.PerToolThresholdBytes) == 0 {
		return errs
	}

	names := make([]string, 0, len(cfg.PerToolThresholdBytes))
	for name := range cfg.PerToolThresholdBytes {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		raw := name
		name = strings.TrimSpace(name)
		if name == "" {
			errs = append(errs, errors.New("toolOutput.perToolThresholdBytes has an empty tool name"))
			continue
		}
		if raw != name {
			errs = append(errs, fmt.Errorf("toolOutput.perToolThresholdBytes[%s] tool name must not include leading/trailing whitespace", raw))
		}
		if strings.ToLower(name) != name {
			errs = append(errs, fmt.Errorf("toolOutput.perToolThresholdBytes[%s] tool name must be lowercase", raw))
		}
		if v := cfg.PerToolThresholdBytes[raw]; v <= 0 {
			errs = append(errs, fmt.Errorf("toolOutput.perToolThresholdBytes[%s] must be >0, got %d", raw, v))
		}
	}

	return errs
}

func validateMCPConfig(cfg *MCPConfig, legacy []string) []error {
	var errs []error
	if len(legacy) > 0 {
		errs = append(errs, errors.New("mcpServers is deprecated; migrate to mcp.servers map"))
	}
	if cfg == nil || len(cfg.Servers) == 0 {
		return errs
	}
	names := make([]string, 0, len(cfg.Servers))
	for name := range cfg.Servers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" {
			errs = append(errs, errors.New("mcp.servers has an empty name"))
			continue
		}
		entry := cfg.Servers[name]
		serverType := strings.ToLower(strings.TrimSpace(entry.Type))
		if serverType == "" {
			serverType = "stdio"
		}
		if entry.TimeoutSeconds < 0 {
			errs = append(errs, fmt.Errorf("mcp.servers[%s].timeoutSeconds must be >=0", name))
		}
		if entry.ToolTimeoutSeconds < 0 {
			errs = append(errs, fmt.Errorf("mcp.servers[%s].toolTimeoutSeconds must be >=0", name))
		}
		switch serverType {
		case "stdio":
			if strings.TrimSpace(entry.Command) == "" {
				errs = append(errs, fmt.Errorf("mcp.servers[%s].command is required for type stdio", name))
			}
		case "http", "sse":
			if strings.TrimSpace(entry.URL) == "" {
				errs = append(errs, fmt.Errorf("mcp.servers[%s].url is required for type %s", name, serverType))
			}
		default:
			errs = append(errs, fmt.Errorf("mcp.servers[%s].type %q is not supported", name, entry.Type))
		}
		for k := range entry.Headers {
			if strings.TrimSpace(k) == "" {
				errs = append(errs, fmt.Errorf("mcp.servers[%s].headers contains empty key", name))
				break
			}
		}
		errs = append(errs, validateMCPToolList(name, "enabledTools", entry.EnabledTools)...)
		errs = append(errs, validateMCPToolList(name, "disabledTools", entry.DisabledTools)...)
	}
	return errs
}

func validateMCPToolList(serverName, field string, tools []string) []error {
	if len(tools) == 0 {
		return nil
	}
	seen := make(map[string]int, len(tools))
	var errs []error
	for idx, raw := range tools {
		name := strings.TrimSpace(raw)
		if name == "" {
			errs = append(errs, fmt.Errorf("mcp.servers[%s].%s[%d] cannot be empty", serverName, field, idx))
			continue
		}
		if prev, ok := seen[name]; ok {
			errs = append(errs, fmt.Errorf("mcp.servers[%s].%s[%d] duplicates entry at index %d (%q)", serverName, field, idx, prev, name))
			continue
		}
		seen[name] = idx
	}
	return errs
}

// validatePortRange expects a TCP/UDP port in the inclusive 1-65535 range.
func validatePortRange(port int) error {
	if port < 1 || port > 65535 {
		return fmt.Errorf("port %d out of range (1-65535)", port)
	}
	return nil
}

func validateForceLoginConfig(method, org string) []error {
	rawOrg := org
	method = strings.TrimSpace(method)
	org = strings.TrimSpace(org)
	if method == "" {
		return nil
	}

	var errs []error
	if method != "claudeai" && method != "console" {
		errs = append(errs, fmt.Errorf("forceLoginMethod must be \"claudeai\" or \"console\", got %q", method))
	}
	if rawOrg != "" && org == "" {
		errs = append(errs, errors.New("forceLoginOrgUUID cannot be blank"))
	}
	return errs
}
