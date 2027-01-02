package toolbuiltin

import (
	"context"
	"errors"
	"fmt"
	"os"
	"unicode/utf8"

	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

const writeDescription = `Writes a file within the configured sandbox (overwrites if it exists).`

var writeSchema = &tool.JSONSchema{
	Type: "object",
	Properties: map[string]interface{}{
		"file_path": map[string]interface{}{
			"type":        "string",
			"description": "Path to the file to write (absolute or relative to the sandbox root).",
		},
		"content": map[string]interface{}{
			"type":        "string",
			"description": "The content to write to the file",
		},
	},
	Required: []string{"file_path", "content"},
}

// WriteTool writes files within the sandbox root.
type WriteTool struct {
	base *fileSandbox
}

// NewWriteTool builds a WriteTool rooted at the current directory.
func NewWriteTool() *WriteTool {
	return NewWriteToolWithRoot("")
}

// NewWriteToolWithRoot builds a WriteTool rooted at the provided directory.
func NewWriteToolWithRoot(root string) *WriteTool {
	return &WriteTool{base: newWriteFileSandbox(root)}
}

// NewWriteToolWithSandbox builds a WriteTool using a custom sandbox.
func NewWriteToolWithSandbox(root string, policy sandbox.FileSystemPolicy) *WriteTool {
	base := newFileSandboxWithSandbox(root, policy)
	// 票 23 #66：Write 路径不受 1MiB maxBytes 限制（官方 Write 无此限），
	// 读路径上限保留。
	base.writeExemptMaxBytes = true
	return &WriteTool{base: base}
}

func (w *WriteTool) Name() string { return "write" }

func (w *WriteTool) Description() string { return writeDescription }

func (w *WriteTool) Schema() *tool.JSONSchema { return writeSchema }

func (w *WriteTool) Metadata() tool.Metadata {
	return tool.Metadata{}
}

func (w *WriteTool) Execute(ctx context.Context, params map[string]interface{}) (*tool.ToolResult, error) {
	if ctx == nil {
		return nil, errors.New("context is nil")
	}
	if w == nil || w.base == nil {
		return nil, errors.New("write tool is not initialised")
	}
	path, err := w.resolveFilePath(ctx, params)
	if err != nil {
		return nil, err
	}
	content, err := w.parseContent(params)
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
		result, applyErr = w.applyWrite(path, content, state)
		return applyErr
	}
	// 会话状态表存在时，"覆盖前置校验→原子写→更新指纹"整体在 per-path 锁内执行；
	// 未注入状态表时行为与历史版本一致（无前置校验）。
	if state != nil {
		if err := state.WithLock(path, apply); err != nil {
			return nil, err
		}
	} else if err := apply(); err != nil {
		return nil, err
	}
	return result, nil
}

// applyWrite 在 per-path 锁内完成一次写入：覆盖已存在文件要求先读过（zcode
// 语义；票 03 起只要求读过任意区间且指纹新鲜，不再要求读全——覆盖语义不依赖
// 旧内容全量），新建文件不需要；写回保留原文件权限，成功后提交写后状态。
func (w *WriteTool) applyWrite(path, content string, state *tool.FileState) (*tool.ToolResult, error) {
	mode := os.FileMode(0)
	nonUTF8Overwrite := false
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode()
		// 票 23 #66：覆盖已有非 UTF-8 文件时附警告（不阻断写入，对齐官方
		// 「警告不拦截」口径）；新建文件不涉及。
		if data, rerr := os.ReadFile(path); rerr == nil && !utf8.Valid(data) {
			nonUTF8Overwrite = true
		}
		if state != nil {
			if err := state.GuardWrite(path); err != nil {
				return nil, err
			}
		}
	}
	if err := w.base.writeFile(path, content, mode); err != nil {
		return nil, err
	}
	if state != nil {
		if info, err := os.Stat(path); err == nil {
			// 模型写了全文件 = 知道全文件：已读区间重置为 [1, 写后总行数]。
			state.CommitWrite(path, tool.FingerprintFromFileInfo(info), lineCountLF(content))
		}
	}
	output := fmt.Sprintf("wrote %d bytes to %s", len(content), displayPath(path, w.base.root))
	if nonUTF8Overwrite {
		output += "\nWarning: the overwritten file was not valid UTF-8; new content is written as UTF-8 and the original encoding (e.g. GBK) may be lost."
	}
	return &tool.ToolResult{
		Success: true,
		Output:  output,
		Data: map[string]interface{}{
			"path":  displayPath(path, w.base.root),
			"bytes": len(content),
		},
	}, nil
}

func (w *WriteTool) resolveFilePath(ctx context.Context, params map[string]interface{}) (string, error) {
	if params == nil {
		return "", errors.New("params is nil")
	}
	raw, ok := params["file_path"]
	if !ok {
		return "", errors.New("file_path is required")
	}
	return w.base.resolvePath(ctx, raw)
}

func (w *WriteTool) parseContent(params map[string]interface{}) (string, error) {
	if params == nil {
		return "", errors.New("params is nil")
	}
	raw, ok := params["content"]
	if !ok {
		return "", errors.New("content is required")
	}
	value, err := coerceString(raw)
	if err != nil {
		return "", fmt.Errorf("content must be string: %w", err)
	}
	return value, nil
}
