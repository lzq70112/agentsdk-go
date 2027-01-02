package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// 票 03：项目工作目录级 .mcp.json 加载。格式兼容两种形态：
//   - 官方标准形 {"mcpServers": {"name": {...}}}（Claude Code 项目根惯例）
//   - 插件 flat form {"name": {...}}（pkg/plugin loadPluginMCP 同源）
//
// 有 mcpServers 键时按标准形解析（此时顶层不再接受 flat 混合，避免歧义）；
// 否则按 flat form。条目校验与 plugin 侧同规则（type/command/url 必填面），
// 坏条目报错而非静默跳过——配置错误 fail loudly。
//
// 优先级（票面拍板）：settings 显式配置 > 项目级 .mcp.json > plugin 贡献；
// 合并去重在 api.collectMCPServers 侧按名字实现（后者遇同名让位）。
func LoadProjectMCP(workdir string) (map[string]MCPServerConfig, error) {
	workdir = strings.TrimSpace(workdir)
	if workdir == "" {
		return nil, nil
	}
	path := filepath.Join(workdir, ".mcp.json")
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("project .mcp.json: read %s: %w", path, err)
	}

	var doc struct {
		MCPServers json.RawMessage `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("project .mcp.json: decode %s: %w", path, err)
	}
	var flat map[string]MCPServerConfig
	if len(doc.MCPServers) > 0 && !isNullJSON(doc.MCPServers) {
		// 有 mcpServers 键且非 null：按标准形解析（顶层不再接受 flat 混合）。
		if err := json.Unmarshal(doc.MCPServers, &flat); err != nil {
			// 票 36 #120：值为数组/标量等非法形态时错误信息声明两种支持形态
			// 与实际类型，可纠错性优先。
			return nil, fmt.Errorf("project .mcp.json: %s: mcpServers must be an object ({\"name\":{...}}) or an array form; got %s: %w", path, jsonKind(doc.MCPServers), err)
		}
	}
	if flat == nil {
		// 无 mcpServers 键：按插件 flat form 解析。值为 null 的 mcpServers
		// 经 flat form 会在条目校验处得到误导性错误——票 36 #120：直接给
		// 出形态提示。
		if len(doc.MCPServers) > 0 && isNullJSON(doc.MCPServers) {
			return nil, fmt.Errorf("project .mcp.json: %s: mcpServers is null; must be an object ({\"name\":{...}}) or an array form; got null", path)
		}
		if err := json.Unmarshal(data, &flat); err != nil {
			return nil, fmt.Errorf("project .mcp.json: decode %s: %w", path, err)
		}
	}

	out := make(map[string]MCPServerConfig, len(flat))
	for name, srv := range flat {
		name = strings.TrimSpace(name)
		if name == "" {
			return nil, fmt.Errorf("project .mcp.json: %s: empty server name", path)
		}
		switch srv.Type {
		case "stdio":
			if srv.Command == "" {
				return nil, fmt.Errorf("project .mcp.json: %s: mcp server %q: command is required for type stdio", path, name)
			}
		case "http", "sse":
			if srv.URL == "" {
				return nil, fmt.Errorf("project .mcp.json: %s: mcp server %q: url is required for type %s", path, name, srv.Type)
			}
		default:
			return nil, fmt.Errorf("project .mcp.json: %s: mcp server %q: type %q is not supported", path, name, srv.Type)
		}
		out[name] = srv
	}
	return out, nil
}

// isNullJSON 判断 raw 是否为 JSON null 字面量。
func isNullJSON(raw json.RawMessage) bool {
	return strings.TrimSpace(string(raw)) == "null"
}

// jsonKind 返回 JSON 值的形态名（票 36 #120 错误提示用）。
func jsonKind(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	switch {
	case s == "null":
		return "null"
	case strings.HasPrefix(s, "{"):
		return "object"
	case strings.HasPrefix(s, "["):
		return "array"
	case strings.HasPrefix(s, "\""):
		return "string"
	case s == "true" || s == "false":
		return "boolean"
	default:
		return "number"
	}
}
