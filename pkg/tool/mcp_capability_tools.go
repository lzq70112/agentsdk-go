package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/mcp"
)

// 本文件实现票11 的 MCP 能力面工具：prompts 以工具形态暴露（prompt__<name>，
// 官方语义「MCP prompts 可作为命令消费」在本 SDK 的等价形态），resources 以
// list_resources / read_resource 发现+读取对暴露。工具按 MCP 官方语义转发
// prompts/get、resources/list、resources/read。

// mcpPromptTool 把一个 MCP prompt 包装成本地工具：Execute 转发 prompts/get，
// 消息序列化成可读文本回给模型。
type mcpPromptTool struct {
	name        string
	description string
	schema      *JSONSchema
	session     *mcp.ClientSession
	promptName  string
}

func newMCPPromptTool(session *mcp.ClientSession, toolName string, p *mcp.Prompt) *mcpPromptTool {
	schema := &JSONSchema{Type: "object", Properties: map[string]interface{}{}}
	required := []string{}
	if p != nil {
		for _, arg := range p.Arguments {
			if arg == nil || arg.Name == "" {
				continue
			}
			schema.Properties[arg.Name] = map[string]interface{}{
				"type":        "string",
				"description": arg.Description,
			}
			if arg.Required {
				required = append(required, arg.Name)
			}
		}
	}
	if len(required) > 0 {
		schema.Required = required
	}
	return &mcpPromptTool{
		name:        toolName,
		description: promptToolDescription(p),
		schema:      schema,
		session:     session,
		promptName:  p.Name,
	}
}

func promptToolDescription(p *mcp.Prompt) string {
	if p == nil || strings.TrimSpace(p.Description) == "" {
		return "MCP prompt " + p.Name
	}
	return p.Description
}

func (t *mcpPromptTool) Name() string        { return t.name }
func (t *mcpPromptTool) Description() string { return t.description }
func (t *mcpPromptTool) Schema() *JSONSchema { return t.schema }

func (t *mcpPromptTool) Execute(ctx context.Context, params map[string]interface{}) (*ToolResult, error) {
	if t.session == nil {
		return nil, fmt.Errorf("mcp session is nil")
	}
	args := map[string]string{}
	for k, v := range params {
		switch val := v.(type) {
		case string:
			args[k] = val
		default:
			data, err := json.Marshal(val)
			if err != nil {
				return nil, fmt.Errorf("prompt argument %s: %w", k, err)
			}
			args[k] = string(data)
		}
	}
	res, err := t.session.GetPrompt(ctx, &mcp.GetPromptParams{
		Name:      t.promptName,
		Arguments: args,
	})
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, fmt.Errorf("MCP prompt returned nil result")
	}
	return &ToolResult{
		Success: true,
		Output:  promptMessagesToText(res.Messages),
		Data:    res.Messages,
	}, nil
}

// promptMessagesToText 把 prompts/get 的消息序列渲染成角色标注的可读文本
// （官方 prompt 消息是 role+content 序列，工具输出需回给模型可读）。
func promptMessagesToText(messages []*mcp.PromptMessage) string {
	var b strings.Builder
	for i, msg := range messages {
		if msg == nil {
			continue
		}
		if i > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(fmt.Sprintf("[%s]\n%s", msg.Role, promptContentText(msg.Content)))
	}
	return b.String()
}

func promptContentText(content mcp.Content) string {
	switch c := content.(type) {
	case *mcp.TextContent:
		return c.Text
	default:
		data, err := json.Marshal(content)
		if err != nil {
			return ""
		}
		return string(data)
	}
}

// mcpListResourcesTool 列出 server 的资源清单（URI/名称/描述/MIME），供模型
// 先发现再按 URI 读取。
type mcpListResourcesTool struct {
	name        string
	description string
	session     *mcp.ClientSession
}

func newMCPListResourcesTool(session *mcp.ClientSession, name string, _ []*mcp.Resource) *mcpListResourcesTool {
	return &mcpListResourcesTool{
		name:        name,
		description: "List resources exposed by the MCP server (uri, name, description, mimeType). Read one with read_resource.",
		session:     session,
	}
}

func (t *mcpListResourcesTool) Name() string        { return t.name }
func (t *mcpListResourcesTool) Description() string { return t.description }
func (t *mcpListResourcesTool) Schema() *JSONSchema { return nil }

func (t *mcpListResourcesTool) Execute(ctx context.Context, _ map[string]interface{}) (*ToolResult, error) {
	if t.session == nil {
		return nil, fmt.Errorf("mcp session is nil")
	}
	type entry struct {
		URI         string `json:"uri"`
		Name        string `json:"name,omitempty"`
		Description string `json:"description,omitempty"`
		MIMEType    string `json:"mimeType,omitempty"`
	}
	entries := []entry{}
	for res, iterErr := range t.session.Resources(ctx, nil) {
		if iterErr != nil {
			return nil, fmt.Errorf("list MCP resources: %w", iterErr)
		}
		if res == nil {
			continue
		}
		entries = append(entries, entry{
			URI: res.URI, Name: res.Name, Description: res.Description, MIMEType: res.MIMEType,
		})
	}
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return nil, err
	}
	return &ToolResult{Success: true, Output: string(data), Data: entries}, nil
}

// mcpReadResourceTool 按 URI 读取资源内容（resources/read），文本内容直接
// 回传，二进制内容以 base64 回传（保留官方语义，不加解码猜测）。
type mcpReadResourceTool struct {
	name        string
	description string
	schema      *JSONSchema
	session     *mcp.ClientSession
	timeout     time.Duration
}

func newMCPReadResourceTool(session *mcp.ClientSession, name string, timeout time.Duration) *mcpReadResourceTool {
	return &mcpReadResourceTool{
		name:        name,
		description: "Read a resource by URI from the MCP server. Pass the uri from list_resources output.",
		schema: &JSONSchema{
			Type: "object",
			Properties: map[string]interface{}{
				"uri": map[string]interface{}{
					"type":        "string",
					"description": "Resource URI (from list_resources)",
				},
			},
			Required: []string{"uri"},
		},
		session: session,
		timeout: timeout,
	}
}

func (t *mcpReadResourceTool) Name() string        { return t.name }
func (t *mcpReadResourceTool) Description() string { return t.description }
func (t *mcpReadResourceTool) Schema() *JSONSchema { return t.schema }

func (t *mcpReadResourceTool) Execute(ctx context.Context, params map[string]interface{}) (*ToolResult, error) {
	if t.session == nil {
		return nil, fmt.Errorf("mcp session is nil")
	}
	raw, ok := params["uri"].(string)
	if !ok || strings.TrimSpace(raw) == "" {
		return nil, fmt.Errorf("uri is required")
	}
	callCtx := ctx
	if t.timeout > 0 {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(ctx, t.timeout)
		defer cancel()
	}
	res, err := t.session.ReadResource(callCtx, &mcp.ReadResourceParams{URI: raw})
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, fmt.Errorf("MCP resource read returned nil result")
	}
	return &ToolResult{
		Success: true,
		Output:  resourceContentsToText(res.Contents),
		Data:    res.Contents,
	}, nil
}

// mcpListResourceTemplatesTool 列出 server 的 resource templates（票 04，
// 最小面：URI template/名称/描述/MIME），供模型发现后按 template 构造 URI 读取。
type mcpListResourceTemplatesTool struct {
	name        string
	description string
	session     *mcp.ClientSession
}

func newMCPListResourceTemplatesTool(session *mcp.ClientSession, name string) *mcpListResourceTemplatesTool {
	return &mcpListResourceTemplatesTool{
		name:        name,
		description: "List resource templates exposed by the MCP server (uriTemplate, name, description, mimeType). Read one by building a concrete URI and passing it to read_resource_template.",
		session:     session,
	}
}

func (t *mcpListResourceTemplatesTool) Name() string        { return t.name }
func (t *mcpListResourceTemplatesTool) Description() string { return t.description }
func (t *mcpListResourceTemplatesTool) Schema() *JSONSchema { return nil }

func (t *mcpListResourceTemplatesTool) Execute(ctx context.Context, _ map[string]interface{}) (*ToolResult, error) {
	if t.session == nil {
		return nil, fmt.Errorf("mcp session is nil")
	}
	type entry struct {
		URITemplate string `json:"uriTemplate"`
		Name        string `json:"name,omitempty"`
		Description string `json:"description,omitempty"`
		MIMEType    string `json:"mimeType,omitempty"`
	}
	entries := []entry{}
	for tpl, iterErr := range t.session.ResourceTemplates(ctx, nil) {
		if iterErr != nil {
			return nil, fmt.Errorf("list MCP resource templates: %w", iterErr)
		}
		if tpl == nil {
			continue
		}
		entries = append(entries, entry{
			URITemplate: tpl.URITemplate, Name: tpl.Name, Description: tpl.Description, MIMEType: tpl.MIMEType,
		})
	}
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return nil, err
	}
	return &ToolResult{Success: true, Output: string(data), Data: entries}, nil
}

// mcpReadResourceTemplateTool 按 template 渲染出的具体 URI 读取资源（票 04
// 最小面：不做模板变量展开引擎，uri 参数即完整具体 URI，转发 resources/read）。
type mcpReadResourceTemplateTool struct {
	*mcpReadResourceTool
}

func newMCPReadResourceTemplateTool(session *mcp.ClientSession, name string, timeout time.Duration) *mcpReadResourceTemplateTool {
	base := newMCPReadResourceTool(session, name, timeout)
	base.description = "Read a resource matched by a resource template from the MCP server. Pass the concrete URI (template with variables filled in) as uri."
	return &mcpReadResourceTemplateTool{mcpReadResourceTool: base}
}

func resourceContentsToText(contents []*mcp.ResourceContents) string {
	var b strings.Builder
	for i, c := range contents {
		if c == nil {
			continue
		}
		if i > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(fmt.Sprintf("[resource %s]\n", c.URI))
		if c.MIMEType != "" {
			b.WriteString(fmt.Sprintf("[mime %s]\n", c.MIMEType))
		}
		if c.Text != "" {
			b.WriteString(c.Text)
		} else if c.Blob != nil {
			b.WriteString(fmt.Sprintf("[binary %d bytes]", len(c.Blob)))
		}
	}
	return b.String()
}
