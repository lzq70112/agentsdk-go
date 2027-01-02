package toolbuiltin

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

const (
	// MemorySaveToolName 是 memory_save 工具的注册名（builtinOrder 与
	// 宿主 EnabledBuiltinTools 白名单按此名启用）。
	MemorySaveToolName = "memory_save"
	// memorySaveMaxName 记忆主题名（即文件名主干）的最大长度。
	memorySaveMaxName = 80
	// memorySaveMaxDescription frontmatter 单行 description 的最大长度。
	memorySaveMaxDescription = 200
	// memorySaveMaxContent 记忆正文的最大字节数。
	memorySaveMaxContent = 64 * 1024
)

// memorySaveToolDesc 描述工具用途与边界：经存储路径直接落一条主题记忆，
// 无需 read/write/edit（协调者等断手会话也可用）；同主题名覆盖更新，永不删除。
const memorySaveToolDesc = `
Save one memory entry to the current session's memory bucket as a topic
markdown file, without using read/write/edit (available to sessions whose
file tools are restricted, e.g. coordinator sessions).
Use it when the user asks to remember something, states a durable
preference, or shares a convention worth persisting. Entries are recalled
automatically in later turns of sessions sharing the same bucket.
Provide a short name (it becomes the filename; kebab-case or natural
words are both fine), a one-line description (the recall key - keep it
specific), the full content, and a type (user, feedback, project, or
reference). An existing entry with the same name is updated in place;
this tool never deletes anything.
`

var memorySaveSchema = &tool.JSONSchema{
	Type: "object",
	Properties: map[string]interface{}{
		"name": map[string]interface{}{
			"type":        "string",
			"description": "Short topic name; becomes the filename (sanitized to letters, digits and hyphens). Truncated to at most 80 characters if longer.",
		},
		"description": map[string]interface{}{
			"type":        "string",
			"description": "One-line recall key, specific enough to match future tasks. Truncated to at most 200 characters if longer.",
		},
		"content": map[string]interface{}{
			"type":        "string",
			"description": "Full memory body in markdown.",
		},
		"type": map[string]interface{}{
			"type":        "string",
			"enum":        []string{"user", "feedback", "project", "reference"},
			"description": "Memory kind; feedback/project bodies should carry Why/How-to-apply lines.",
		},
	},
	Required: []string{"name", "description", "content"},
}

// MemorySaveTool 把一条主题记忆直接写进当前会话的记忆桶：文件名由 name 归一化
// 生成（防路径逃逸），frontmatter 按存储契约组装，同主题名覆盖更新、永不删除。
// bucketDir 由宿主（runtime 装配侧）注入：从 ctx 解析当前会话并返回其记忆桶
// 绝对路径；Memory 禁用时为 nil，此时工具不注册（与 memory_review 同款）。
type MemorySaveTool struct {
	bucketDir func(ctx context.Context) (string, error)
}

// NewMemorySaveTool 构造 memory_save 工具。bucketDir 在每次 Execute 时以
// 当前 ctx 调用（会话 ID 经 runtime 注入 ctx，由装配侧闭包解析成桶目录）。
func NewMemorySaveTool(bucketDir func(ctx context.Context) (string, error)) *MemorySaveTool {
	return &MemorySaveTool{bucketDir: bucketDir}
}

func (t *MemorySaveTool) Name() string        { return MemorySaveToolName }
func (t *MemorySaveTool) Description() string { return memorySaveToolDesc }
func (t *MemorySaveTool) Schema() *tool.JSONSchema {
	return memorySaveSchema
}
func (t *MemorySaveTool) Metadata() tool.Metadata {
	return tool.Metadata{IsReadOnly: false, IsConcurrencySafe: false}
}

func (t *MemorySaveTool) Execute(ctx context.Context, params map[string]interface{}) (*tool.ToolResult, error) {
	if ctx == nil {
		return nil, errors.New("context is nil")
	}
	if t == nil || t.bucketDir == nil {
		return nil, errors.New("memory save is not available: memory is disabled")
	}
	dir, err := t.bucketDir(ctx)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("memory save: memory directory is not configured")
	}

	name := sanitizeMemorySlug(stringParam(params, "name"))
	if name == "" {
		return nil, errors.New("memory save: name must contain at least one letter or digit")
	}
	if len([]rune(name)) > memorySaveMaxName {
		name = truncateRunes(name, memorySaveMaxName)
	}
	memoryType := strings.ToLower(strings.TrimSpace(stringParam(params, "type")))
	if memoryType == "" {
		memoryType = "reference"
	}
	switch memoryType {
	case "user", "feedback", "project", "reference":
	default:
		return nil, fmt.Errorf("memory save: type must be one of user/feedback/project/reference, got %q", memoryType)
	}
	description := strings.Join(strings.Fields(stringParam(params, "description")), " ")
	if description == "" {
		return nil, errors.New("memory save: description is required")
	}
	if len([]rune(description)) > memorySaveMaxDescription {
		description = truncateRunes(description, memorySaveMaxDescription)
	}
	content := stringParam(params, "content")
	if strings.TrimSpace(content) == "" {
		return nil, errors.New("memory save: content is required")
	}
	if len(content) > memorySaveMaxContent {
		return nil, fmt.Errorf("memory save: content exceeds %d bytes", memorySaveMaxContent)
	}
	// 票 12：写域并入密钥扫描（与 api 侧记忆写守卫共享规则集）——密钥样本
	// 不落盘；错误只报规则名，不回显明文。
	if err := tool.ScanSecrets(content); err != nil {
		return nil, fmt.Errorf("memory save: %v", err)
	}

	var b strings.Builder
	b.WriteString("---\n")
	fmt.Fprintf(&b, "name: %s\n", name)
	fmt.Fprintf(&b, "description: %s\n", description)
	fmt.Fprintf(&b, "type: %s\n", memoryType)
	b.WriteString("---\n\n")
	b.WriteString(content)
	if !strings.HasSuffix(content, "\n") {
		b.WriteString("\n")
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("memory save: create bucket %s: %w", dir, err)
	}
	path := filepath.Join(dir, name+".md")
	_, statErr := os.Stat(path)
	updated := statErr == nil
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		return nil, fmt.Errorf("memory save: write %s: %w", path, err)
	}

	verb := "saved"
	if updated {
		verb = "updated"
	}
	output := fmt.Sprintf("memory %s: %s (type=%s, %d bytes)", verb, path, memoryType, len(b.String()))
	return &tool.ToolResult{
		Success: true,
		Output:  output,
		Data: map[string]interface{}{
			"path":    path,
			"name":    name,
			"type":    memoryType,
			"updated": updated,
		},
	}, nil
}

// sanitizeMemorySlug 把主题名归一成安全文件名主干：空白与下划线折叠为连字符，
// 仅保留字母/数字/连字符（Unicode 字母含中文），去掉其余符号——不含路径
// 分隔符与点，杜绝逃逸与扩展名注入。归一化后为空即拒绝。
func sanitizeMemorySlug(raw string) string {
	slug := strings.Map(func(r rune) rune {
		switch {
		case r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '_' || r == '\\' || r == '/':
			return '-'
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-':
			return unicode.ToLower(r)
		default:
			return -1
		}
	}, strings.TrimSpace(raw))
	for strings.Contains(slug, "--") {
		slug = strings.ReplaceAll(slug, "--", "-")
	}
	return strings.Trim(slug, "-")
}

// truncateRunes 按字符（rune）数截断到 max，保证不切断半个 rune、截断结果
// 仍是合法 UTF-8（票 24 #70：此前按字节截断会把中文切成残缺字节）。
func truncateRunes(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max])
}

func stringParam(params map[string]interface{}, key string) string {
	if params == nil {
		return ""
	}
	if v, ok := params[key].(string); ok {
		return v
	}
	return ""
}
