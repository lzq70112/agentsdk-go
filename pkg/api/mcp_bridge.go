package api

import (
	"net/url"
	"sort"
	"strings"

	"github.com/lzq70112/agentsdk-go/pkg/config"
)

type mcpServer struct {
	Name               string
	Spec               string
	URL                string
	Headers            map[string]string
	Env                map[string]string
	TimeoutSeconds     int
	EnabledTools       []string
	DisabledTools      []string
	ToolTimeoutSeconds int
	// Deferred 来自 MCPServerConfig.Deferred（票11）：server 级 deferred 标志，
	// withToolSearch 据此决定是否附加 tool_search，wrapper 据此报告 ShouldDefer。
	Deferred bool
	// TrustReadOnlyHint 是票 11 的信任面覆写（默认 false=不信任 server 自报
	// readOnlyHint，MCP 工具一律按非只读走审批面）。
	TrustReadOnlyHint bool
}

// collectMCPServers merges explicit API inputs, settings.json entries, project
// root .mcp.json, plugin contributions and managed allow/deny policies.
// disabled lists MCP server config names (case-insensitive) that must not be
// connected; the list is inherited by sub-runtimes so admin disable decisions
// stay effective there.
// 同名 server 优先级（票 03 拍板）：settings > 项目级 projectServers > plugin
//（越靠近用户显式意图的来源越优先）；同名让位走名字去重，不同 spec 不再
// 触发 URL 去重兜底。
func collectMCPServers(settings *config.Settings, explicit, disabled []string, pluginServers map[string]config.MCPServerConfig, projectServers map[string]config.MCPServerConfig) []mcpServer {
	seen := map[string]struct{}{}
	named := map[string]struct{}{} // 已注册 server 名（小写）：插件来源遇同名让位
	var servers []mcpServer
	allowRules := managedAllowRules(settings)
	denyRules := managedDenyRules(settings)

	add := func(server mcpServer) {
		server.Spec = strings.TrimSpace(server.Spec)
		if server.Spec == "" {
			return
		}
		if isDisabledServer(server.Name, disabled) {
			return
		}
		if !allowedByManagedPolicies(server.Name, server.URL, allowRules, denyRules) {
			return
		}
		// 去重键做 stream 提示归一化：显式传入的 "http://x" 与 settings 生成的
		// "http+stream://x" 是同一个 server，不能因传输提示不同而重复注册。
		dedupKey := addStreamHint(server.Spec)
		if _, ok := seen[dedupKey]; ok {
			return
		}
		seen[dedupKey] = struct{}{}
		server.Name = strings.TrimSpace(server.Name)
		server.URL = strings.TrimSpace(server.URL)
		if server.Name != "" {
			named[strings.ToLower(server.Name)] = struct{}{}
		}
		servers = append(servers, server)
	}

	for _, spec := range explicit {
		add(mcpServer{Spec: spec, URL: spec})
	}

	// map 遍历顺序随机：异名同 URL 的 server 谁先进 seen 谁的名字胜出，
	// mcp__<server>__<tool> 工具名就会随 New() 漂移、打破 tools 前缀稳定，
	// 因此两处来源都按名字排序后遍历，保证注册顺序与去重胜者确定。
	if settings != nil && settings.MCP != nil {
		names := make([]string, 0, len(settings.MCP.Servers))
		for name := range settings.MCP.Servers {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			add(mcpServerFromConfig(name, settings.MCP.Servers[name]))
		}
	}

	// 项目级 .mcp.json（票 03）：优先级 settings > 项目级 > plugin，故在
	// settings 之后、plugin 之前遍历；同名时 plugin 让位（见下）。
	projectNames := make([]string, 0, len(projectServers))
	for name := range projectServers {
		projectNames = append(projectNames, name)
	}
	sort.Strings(projectNames)
	for _, name := range projectNames {
		if _, ok := named[strings.ToLower(strings.TrimSpace(name))]; ok {
			continue // settings 已注册：同名 settings 定义胜出
		}
		add(mcpServerFromConfig(name, projectServers[name]))
	}

	pluginNames := make([]string, 0, len(pluginServers))
	for name := range pluginServers {
		pluginNames = append(pluginNames, name)
	}
	sort.Strings(pluginNames)
	for _, name := range pluginNames {
		if _, ok := named[strings.ToLower(strings.TrimSpace(name))]; ok {
			continue // settings/项目级优先：同名 server 由更显式来源定义胜出
		}
		add(mcpServerFromConfig(name, pluginServers[name]))
	}
	return servers
}

// mcpServerFromConfig converts a config.MCPServerConfig into the internal
// mcpServer shape shared by the settings and plugin sources.
func mcpServerFromConfig(name string, cfg config.MCPServerConfig) mcpServer {
	return mcpServer{
		Name:               name,
		Spec:               mcpConfigToSpec(cfg),
		URL:                cfg.URL,
		Headers:            cfg.Headers,
		Env:                cfg.Env,
		TimeoutSeconds:     cfg.TimeoutSeconds,
		EnabledTools:       cfg.EnabledTools,
		DisabledTools:      cfg.DisabledTools,
		ToolTimeoutSeconds: cfg.ToolTimeoutSeconds,
		Deferred:           cfg.Deferred,
		TrustReadOnlyHint:  cfg.TrustReadOnlyHint,
	}
}

func managedAllowRules(s *config.Settings) []config.MCPServerRule {
	if s == nil {
		return nil
	}
	return s.AllowedMcpServers
}

func managedDenyRules(s *config.Settings) []config.MCPServerRule {
	if s == nil {
		return nil
	}
	return s.DeniedMcpServers
}

// isDisabledServer 判断 server 是否在禁用名单中；大小写不敏感，空名不匹配。
func isDisabledServer(name string, disabled []string) bool {
	if len(disabled) == 0 {
		return false
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	for _, d := range disabled {
		if strings.EqualFold(strings.TrimSpace(d), name) {
			return true
		}
	}
	return false
}

func allowedByManagedPolicies(name, target string, allow, deny []config.MCPServerRule) bool {
	if matchesRule(name, target, deny) {
		return false
	}
	if len(allow) == 0 {
		return true
	}
	return matchesRule(name, target, allow)
}

func matchesRule(name, target string, rules []config.MCPServerRule) bool {
	for _, rule := range rules {
		if rule.ServerName != "" && !strings.EqualFold(rule.ServerName, name) {
			continue
		}
		if rule.URL != "" && !mcpRuleURLMatches(rule.URL, target) {
			continue
		}
		if strings.TrimSpace(rule.ServerName) == "" && strings.TrimSpace(rule.URL) == "" {
			continue
		}
		return true
	}
	return false
}

// mcpRuleURLMatches 规则 URL 与目标 URL 的归一化比对（票 08 / GB-403）：
// 精确 EqualFold 会被斜杠/端口拼写差异击穿（spec 写 https://x 而规则写
// https://x/ 时 managed deny 静默失效）。归一化：小写、去尾斜杠、补默认
// 端口（https→443、http→80）；两者解析失败时回落 EqualFold。
func mcpRuleURLMatches(ruleURL, target string) bool {
	if strings.EqualFold(ruleURL, target) {
		return true
	}
	normRule, okRule := normalizeMCPRuleURL(ruleURL)
	normTarget, okTarget := normalizeMCPRuleURL(target)
	if !okRule || !okTarget {
		return false
	}
	return normRule == normTarget
}

func normalizeMCPRuleURL(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", false
	}
	host := strings.ToLower(u.Hostname())
	if port := u.Port(); port != "" {
		switch {
		case u.Scheme == "https" && port == "443":
		case u.Scheme == "http" && port == "80":
		default:
			host += ":" + port
		}
	}
	return u.Scheme + "://" + host + strings.TrimRight(u.Path, "/"), true
}
