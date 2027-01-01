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
		MCPServers map[string]MCPServerConfig `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("project .mcp.json: decode %s: %w", path, err)
	}
	flat := doc.MCPServers
	if flat == nil {
		// 无 mcpServers 键：按插件 flat form 解析。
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
