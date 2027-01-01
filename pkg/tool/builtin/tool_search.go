package toolbuiltin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

const ToolSearchName = "tool_search"

var toolSearchSchema = &tool.JSONSchema{
	Type: "object",
	Properties: map[string]any{
		"query": map[string]any{
			"type":        "string",
			"description": "Tool name or capability to search for among deferred tools. Treated as a regular expression (invalid patterns fall back to substring matching).",
		},
		"names": map[string]any{
			"type":        "array",
			"items":       map[string]any{"type": "string"},
			"description": "Exact tool names to activate directly, in addition to query matches. Unknown names are ignored.",
		},
	},
	Required: []string{"query"},
}

type ToolSearchTool struct {
	// lookup 延迟解析 deferred 候选集：Execute 时再取，覆盖构造后才注册的
	// 工具——生产注册顺序中 tool_search 构造（registerTools）早于 MCP 工具
	// 注册（registerMCPServers），构造期快照会让后注册的 deferred MCP 工具
	// 搜不到（死工具），也会错过 tools/list_changed 动态刷新。
	lookup func() []tool.Tool
}

func NewToolSearchTool(tools []tool.Tool) *ToolSearchTool {
	return &ToolSearchTool{lookup: func() []tool.Tool { return tools }}
}

// NewToolSearchToolFromRegistry 构造发现面经注册表惰性解析的 ToolSearch：
// 每次 Execute 现读 registry.List() 并过滤 ShouldDefer，构造后才注册的
// deferred MCP 工具对搜索可见（票11 注册顺序修复的发现面半边）。
func NewToolSearchToolFromRegistry(registry *tool.Registry) *ToolSearchTool {
	if registry == nil {
		return &ToolSearchTool{lookup: func() []tool.Tool { return nil }}
	}
	return &ToolSearchTool{lookup: registry.List}
}

// deferredTools 解析当前 deferred 候选集（ShouldDefer 过滤）。ToolSearch 自身
// 未实现 ShouldDefer，天然不入选。
func (t *ToolSearchTool) deferredTools() []tool.Tool {
	if t == nil || t.lookup == nil {
		return nil
	}
	var deferred []tool.Tool
	for _, impl := range t.lookup() {
		if impl == nil || !tool.ShouldDefer(impl) {
			continue
		}
		deferred = append(deferred, impl)
	}
	return deferred
}

func (t *ToolSearchTool) Name() string { return ToolSearchName }

func (t *ToolSearchTool) Description() string {
	return "Search deferred tools by name or description and activate matches for later turns."
}

func (t *ToolSearchTool) Schema() *tool.JSONSchema { return toolSearchSchema }

func (t *ToolSearchTool) Metadata() tool.Metadata {
	return tool.Metadata{IsReadOnly: true, IsConcurrencySafe: true}
}

func (t *ToolSearchTool) Execute(_ context.Context, params map[string]any) (*tool.ToolResult, error) {
	query, err := toolSearchQuery(params)
	if err != nil {
		return nil, err
	}
	deferred := t.deferredTools()
	matches := t.matches(query, deferred)
	// names 精确激活并入结果（query 模糊匹配之外按名点名，未知名忽略），
	// 经 canonical 名去重避免同一工具重复出现。
	if exact := t.byNames(params["names"], deferred); len(exact) > 0 {
		seen := make(map[string]struct{}, len(matches))
		for _, impl := range matches {
			seen[canonicalNameKey(impl.Name())] = struct{}{}
		}
		for _, impl := range exact {
			key := canonicalNameKey(impl.Name())
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			matches = append(matches, impl)
		}
	}
	payload := make([]map[string]any, 0, len(matches))
	activated := make([]string, 0, len(matches))
	for _, impl := range matches {
		payload = append(payload, map[string]any{
			"name":        impl.Name(),
			"description": strings.TrimSpace(impl.Description()),
			"parameters":  toolSearchSchemaMap(impl.Schema()),
		})
		activated = append(activated, impl.Name())
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return &tool.ToolResult{
		Success: true,
		Output:  string(raw),
		Data: map[string]any{
			"matches":   payload,
			"activated": activated,
		},
	}, nil
}

func toolSearchQuery(params map[string]any) (string, error) {
	if params == nil {
		return "", errors.New("query is required")
	}
	raw, ok := params["query"]
	if !ok {
		return "", errors.New("query is required")
	}
	query, ok := raw.(string)
	if !ok {
		return "", errors.New("query must be string")
	}
	query = strings.ToLower(strings.TrimSpace(query))
	if query == "" {
		return "", errors.New("query cannot be empty")
	}
	// 长度上限（票 18 GA-S4-17）：query 会被当正则编译匹配，超长模式是
	// 回溯型耗时面；限长拒绝而非放任编译。
	if len(query) > toolSearchQueryMaxLen {
		return "", fmt.Errorf("query too long: %d bytes (max %d)", len(query), toolSearchQueryMaxLen)
	}
	return query, nil
}

// toolSearchQueryMaxLen 是 tool_search query 的字节上限。
const toolSearchQueryMaxLen = 512

// matches 对 query 先按正则语义匹配（官方 ToolSearch 支持正则，票07）；正则
// 编译失败时回落子串匹配，保证 query 非法不 panic、行为可用。
func (t *ToolSearchTool) matches(query string, deferred []tool.Tool) []tool.Tool {
	if len(deferred) == 0 {
		return nil
	}
	re, reErr := regexp.Compile(query)
	var matches []tool.Tool
	for _, impl := range deferred {
		name := canonicalNameKey(impl.Name())
		desc := strings.ToLower(strings.TrimSpace(impl.Description()))
		if reErr == nil {
			if re.MatchString(name) || re.MatchString(desc) {
				matches = append(matches, impl)
			}
			continue
		}
		if strings.Contains(name, query) || strings.Contains(desc, query) {
			matches = append(matches, impl)
		}
	}
	sort.Slice(matches, func(i, j int) bool {
		return strings.TrimSpace(matches[i].Name()) < strings.TrimSpace(matches[j].Name())
	})
	return matches
}

// byNames 按精确名（canonical 比较）挑出 deferred 工具，未知名忽略；
// names 非字符串数组时返回 nil。
func (t *ToolSearchTool) byNames(raw any, deferred []tool.Tool) []tool.Tool {
	if raw == nil {
		return nil
	}
	values, ok := raw.([]any)
	if !ok {
		return nil
	}
	var exact []tool.Tool
	for _, value := range values {
		name, ok := value.(string)
		if !ok {
			continue
		}
		key := canonicalNameKey(name)
		if key == "" {
			continue
		}
		for _, impl := range deferred {
			if canonicalNameKey(impl.Name()) == key {
				exact = append(exact, impl)
				break
			}
		}
	}
	return exact
}

func canonicalNameKey(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

func toolSearchSchemaMap(schema *tool.JSONSchema) map[string]any {
	if schema == nil {
		return nil
	}
	out := map[string]any{}
	if schema.Type != "" {
		out["type"] = schema.Type
	}
	if len(schema.Properties) > 0 {
		out["properties"] = schema.Properties
	}
	if len(schema.Required) > 0 {
		out["required"] = append([]string(nil), schema.Required...)
	}
	return out
}
