package toolbuiltin

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

const editDescription = `Performs exact string replacements within the configured sandbox (old_string must be unique unless replace_all).
Usage:
- old_string must match the file content exactly; read-line-number prefixes and straight/curly quote differences are tolerated as fallbacks.
- old_string must be unique in the file unless replace_all is true; keep it minimal but include enough surrounding context to be unique.
- To create a new file, pass old_string as an empty string and the full content in new_string (existing non-empty files reject an empty old_string).`

var editSchema = &tool.JSONSchema{
	Type: "object",
	Properties: map[string]interface{}{
		"file_path": map[string]interface{}{
			"type":        "string",
			"description": "Path to the file to modify (absolute or relative to the sandbox root).",
		},
		"old_string": map[string]interface{}{
			"type":        "string",
			"description": "The text to replace (empty string creates a new file)",
		},
		"new_string": map[string]interface{}{
			"type":        "string",
			"description": "The text to replace it with (must be different from old_string)",
		},
		"replace_all": map[string]interface{}{
			"type":        "boolean",
			"default":     false,
			"description": "Replace all occurences of old_string (default false)",
		},
	},
	Required: []string{"file_path", "old_string", "new_string"},
}

// EditTool applies safe in-place replacements.
type EditTool struct {
	base *fileSandbox
}

// NewEditTool builds an EditTool rooted at the current directory.
func NewEditTool() *EditTool {
	return NewEditToolWithRoot("")
}

// NewEditToolWithRoot builds an EditTool rooted at the provided directory.
func NewEditToolWithRoot(root string) *EditTool {
	return &EditTool{base: newFileSandbox(root)}
}

// NewEditToolWithSandbox builds an EditTool using a custom sandbox.
func NewEditToolWithSandbox(root string, policy sandbox.FileSystemPolicy) *EditTool {
	return &EditTool{base: newFileSandboxWithSandbox(root, policy)}
}

func (e *EditTool) Name() string { return "edit" }

func (e *EditTool) Description() string { return editDescription }

func (e *EditTool) Schema() *tool.JSONSchema { return editSchema }

func (e *EditTool) Metadata() tool.Metadata {
	return tool.Metadata{}
}

func (e *EditTool) Execute(ctx context.Context, params map[string]interface{}) (*tool.ToolResult, error) {
	if ctx == nil {
		return nil, errors.New("context is nil")
	}
	if e == nil || e.base == nil {
		return nil, errors.New("edit tool is not initialised")
	}
	path, err := e.resolveFilePath(params)
	if err != nil {
		return nil, err
	}
	oldString, err := e.parseRequiredString(params, "old_string")
	if err != nil {
		return nil, err
	}
	newString, err := e.parseRequiredString(params, "new_string")
	if err != nil {
		return nil, err
	}
	if oldString == newString {
		return nil, errors.New("new_string must differ from old_string")
	}
	replaceAll, err := e.parseReplaceAll(params)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	state := tool.FileStateFromContext(ctx)
	var result *tool.ToolResult
	apply := func() error {
		var applyErr error
		result, applyErr = e.applyEdit(path, oldString, newString, replaceAll, state)
		return applyErr
	}
	// 会话状态表存在时，"校验前置→替换→写回→更新指纹"整体在 per-path 锁内
	// 执行，避免并发写同一文件时指纹判定互踩；未注入状态表时行为与历史版本一致。
	if state != nil {
		if err := state.WithLock(path, apply); err != nil {
			return nil, err
		}
	} else if err := apply(); err != nil {
		return nil, err
	}
	return result, nil
}

// applyEdit 在 per-path 锁内完成一次替换：前置校验 → 多级匹配降级 → 原子写 →
// 记录新指纹。
func (e *EditTool) applyEdit(path, oldString, newString string, replaceAll bool, state *tool.FileState) (*tool.ToolResult, error) {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) && oldString == "" {
			return e.createNewFile(path, newString, state)
		}
		return nil, fmt.Errorf("stat file: %w", err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("%s is a directory", path)
	}
	if oldString == "" {
		return e.fillEmptyFile(path, info, newString, state)
	}
	if state != nil {
		if err := state.Guard(path); err != nil {
			return nil, err
		}
	}

	content, err := e.base.readFile(path)
	if err != nil {
		return nil, err
	}

	// 匹配统一在 LF 归一形态上进行；new_string 同步归一，写回前按原文件风格恢复 CRLF。
	working := normalizeLineEndings(content)
	oldNorm := normalizeLineEndings(oldString)
	newNorm := normalizeLineEndings(newString)

	strategy := matchExact
	ranges := matchRanges(working, oldNorm)
	if len(ranges) == 0 {
		// 降级 1：模型把 read 输出的行号前缀原样带回了 old_string。
		if stripped := stripReadLineNumberPrefixes(oldNorm); stripped != "" {
			if r := matchRanges(working, stripped); len(r) > 0 {
				ranges, strategy = r, matchLineNumber
			}
		}
	}
	if len(ranges) == 0 {
		// 降级 2：引号风格差异（弯引号 ↔ 直引号）。
		if r := buildRuneText(working).findNormalizedRanges(oldNorm); len(r) > 0 {
			ranges, strategy = r, matchQuoteNorm
		}
	}
	if len(ranges) == 0 {
		return nil, fmt.Errorf("old_string not found in %s", displayPath(path, e.base.root))
	}
	if !replaceAll && len(ranges) > 1 {
		return nil, ambiguousEditError(working, ranges, len(ranges))
	}

	useRanges := ranges
	replacements := len(ranges)
	if !replaceAll {
		useRanges = ranges[:1]
		replacements = 1
	}
	var updated string
	if strategy == matchQuoteNorm {
		// 文件里是弯引号时，new_string 写回保持弯引号（开/闭按上下文）。
		updated, _ = replaceRanges(working, useRanges, func(actual string) string {
			return preserveQuoteStyle(actual, newNorm)
		})
	} else {
		updated, _ = replaceRanges(working, useRanges, func(string) string { return newNorm })
	}
	if detectCRLFStyle(content) {
		updated = strings.ReplaceAll(updated, "\n", "\r\n")
	}

	if e.base.maxBytes > 0 && int64(len(updated)) > e.base.maxBytes {
		return nil, fmt.Errorf("edited content exceeds %d bytes limit", e.base.maxBytes)
	}
	if err := e.base.writeFile(path, updated, info.Mode()); err != nil {
		return nil, err
	}
	if state != nil {
		if newInfo, statErr := os.Stat(path); statErr == nil {
			state.Observe(path, tool.FingerprintFromFileInfo(newInfo), true)
		}
	}

	return &tool.ToolResult{
		Success: true,
		Output:  fmt.Sprintf("applied %d replacement(s)", replacements),
		Data: map[string]interface{}{
			"path":        displayPath(path, e.base.root),
			"matches":     len(ranges),
			"replaced":    replacements,
			"replace_all": replaceAll,
			"strategy":    string(strategy),
		},
	}, nil
}

// createNewFile 处理 old_string 为空且文件不存在的情形（edit 兼作建新文件）。
func (e *EditTool) createNewFile(path, newString string, state *tool.FileState) (*tool.ToolResult, error) {
	if err := e.base.writeFile(path, newString, 0); err != nil {
		return nil, err
	}
	if state != nil {
		if info, statErr := os.Stat(path); statErr == nil {
			state.Observe(path, tool.FingerprintFromFileInfo(info), true)
		}
	}
	return &tool.ToolResult{
		Success: true,
		Output:  "created file",
		Data: map[string]interface{}{
			"path":    displayPath(path, e.base.root),
			"created": true,
		},
	}, nil
}

// fillEmptyFile 处理 old_string 为空且文件存在的情形：仅允许填充实空文件，
// 非空文件必须给出真实的 old_string（防止模型用空 old_string 绕过前置）。
func (e *EditTool) fillEmptyFile(path string, info os.FileInfo, newString string, state *tool.FileState) (*tool.ToolResult, error) {
	if info.Size() > 0 {
		return nil, fmt.Errorf("old_string is empty but %s already exists with content; read the file first and pass the text to replace in old_string", displayPath(path, e.base.root))
	}
	if state != nil {
		if err := state.Guard(path); err != nil {
			return nil, err
		}
	}
	if err := e.base.writeFile(path, newString, info.Mode()); err != nil {
		return nil, err
	}
	if state != nil {
		if newInfo, statErr := os.Stat(path); statErr == nil {
			state.Observe(path, tool.FingerprintFromFileInfo(newInfo), true)
		}
	}
	return &tool.ToolResult{
		Success: true,
		Output:  "filled empty file",
		Data: map[string]interface{}{
			"path":    displayPath(path, e.base.root),
			"created": false,
		},
	}, nil
}

func (e *EditTool) resolveFilePath(params map[string]interface{}) (string, error) {
	if params == nil {
		return "", errors.New("params is nil")
	}
	raw, ok := params["file_path"]
	if !ok {
		return "", errors.New("file_path is required")
	}
	return e.base.resolvePath(raw)
}

func (e *EditTool) parseRequiredString(params map[string]interface{}, key string) (string, error) {
	if params == nil {
		return "", errors.New("params is nil")
	}
	raw, ok := params[key]
	if !ok {
		return "", fmt.Errorf("%s is required", key)
	}
	value, err := coerceString(raw)
	if err != nil {
		return "", fmt.Errorf("%s must be string: %w", key, err)
	}
	return value, nil
}

func (e *EditTool) parseReplaceAll(params map[string]interface{}) (bool, error) {
	if params == nil {
		return false, nil
	}
	raw, ok := params["replace_all"]
	if !ok || raw == nil {
		return false, nil
	}
	value, err := coerceBool(raw)
	if err != nil {
		return false, fmt.Errorf("replace_all must be boolean: %w", err)
	}
	return value, nil
}

func coerceBool(value interface{}) (bool, error) {
	switch v := value.(type) {
	case bool:
		return v, nil
	case string:
		trimmed := strings.TrimSpace(strings.ToLower(v))
		switch trimmed {
		case "true", "1", "yes", "y":
			return true, nil
		case "false", "0", "no", "n":
			return false, nil
		case "":
			return false, errors.New("empty string")
		default:
			return false, fmt.Errorf("invalid boolean value %q", v)
		}
	case int:
		return v != 0, nil
	case int32:
		return v != 0, nil
	case int64:
		return v != 0, nil
	case uint:
		return v != 0, nil
	case uint32:
		return v != 0, nil
	case uint64:
		return v != 0, nil
	default:
		return false, fmt.Errorf("unsupported bool type %T", value)
	}
}
