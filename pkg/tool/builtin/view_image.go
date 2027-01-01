package toolbuiltin

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/lzq70112/agentsdk-go/pkg/media"
	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

const (
	viewImageName = "view_image"
	// viewImageMaxBytes 是原始图片文件的读入上限（防呆，避免把超大文件读进
	// 内存）；规整后的体积约束由 media.Process 保证。
	viewImageMaxBytes = 25 << 20
	// viewImageVisionDisabledMsg 是模型不支持多模态输入时的固定拒绝文案：
	// 一次说清不可用且不得重试，终止模型的循环尝试。
	viewImageVisionDisabledMsg = "view_image is not allowed because the current model does not support image inputs. Do not retry with this tool; continue based on textual information only."
	// pdfMaxBytes 是 Read PDF 直读分支的原始文件读入上限（防呆）：PDF 文本
	// 层抽取在内存里整读整解析，远大于该体积的 PDF 不适合直接 read。
	pdfMaxBytes = 25 << 20
)

const viewImageDescription = `Views an image file from the local filesystem within the configured sandbox.
Compatibility alias: read now has the same image semantics (official parity); prefer read.
Usage:
- path can be absolute or relative to the sandbox root.
- Accepts PNG / JPEG / GIF / WEBP; the format is detected from file content, not the extension.
- Large images are automatically resized to model input limits (long edge 1568px, 3.75MB).
- The image is injected into the conversation: you will see its content on your next turn.
- Directories, non-image binary files and unsupported formats are rejected.
- For text files use read.`

var viewImageSchema = &tool.JSONSchema{
	Type: "object",
	Properties: map[string]interface{}{
		"path": map[string]interface{}{
			"type":        "string",
			"description": "Path to the image file (absolute or relative to the sandbox root).",
		},
	},
	Required: []string{"path"},
}

// ViewImageTool 读取磁盘上的图片文件并注入对话，让模型能"看"图片
// （生成物验证、截图检查等场景）。路径约束与 read 共用 fileSandbox。
type ViewImageTool struct {
	base          *fileSandbox
	visionEnabled bool
}

// NewViewImageTool builds a ViewImageTool rooted at the current directory
// with vision enabled.
func NewViewImageTool() *ViewImageTool {
	return NewViewImageToolWithRoot("", true)
}

// NewViewImageToolWithRoot builds a ViewImageTool rooted at the provided
// directory; visionEnabled=false 时调用返回固定拒绝文案。
func NewViewImageToolWithRoot(root string, visionEnabled bool) *ViewImageTool {
	return &ViewImageTool{
		base:          newFileSandbox(root),
		visionEnabled: visionEnabled,
	}
}

// NewViewImageToolWithSandbox builds a ViewImageTool using a custom sandbox.
func NewViewImageToolWithSandbox(root string, policy sandbox.FileSystemPolicy, visionEnabled bool) *ViewImageTool {
	return &ViewImageTool{
		base:          newFileSandboxWithSandbox(root, policy),
		visionEnabled: visionEnabled,
	}
}

func (v *ViewImageTool) Name() string { return viewImageName }

func (v *ViewImageTool) Description() string { return viewImageDescription }

func (v *ViewImageTool) Schema() *tool.JSONSchema { return viewImageSchema }

func (v *ViewImageTool) Metadata() tool.Metadata {
	return tool.Metadata{IsReadOnly: true, IsConcurrencySafe: true}
}

func (v *ViewImageTool) Execute(ctx context.Context, params map[string]interface{}) (*tool.ToolResult, error) {
	if ctx == nil {
		return nil, errors.New("context is nil")
	}
	if v == nil || v.base == nil {
		return nil, errors.New("view_image tool is not initialised")
	}
	if !v.visionEnabled {
		return &tool.ToolResult{Success: false, Output: viewImageVisionDisabledMsg}, nil
	}
	raw, ok := params["path"]
	if !ok {
		return nil, errors.New("path is required")
	}
	path, err := v.base.resolvePath(ctx, raw)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var data []byte
	// 票 02-b：句柄化读取（OpenValidated 原子打开）；旧策略回落 os.ReadFile。
	if op, ok := v.base.SandboxPolicy().(sandbox.OpenValidatedPolicy); ok {
		fh, herr := op.OpenValidated(path, false)
		if herr != nil {
			return nil, herr
		}
		info, serr := fh.Stat()
		if serr != nil {
			fh.Close()
			return nil, fmt.Errorf("stat image: %w", serr)
		}
		if info.IsDir() {
			fh.Close()
			return nil, fmt.Errorf("%s is a directory", path)
		}
		if info.Size() > viewImageMaxBytes {
			fh.Close()
			return nil, fmt.Errorf("image exceeds %d bytes limit", viewImageMaxBytes)
		}
		data, serr = io.ReadAll(fh)
		fh.Close()
		if serr != nil {
			return nil, fmt.Errorf("read image: %w", serr)
		}
	} else {
		info, err := os.Stat(path)
		if err != nil {
			return nil, fmt.Errorf("stat image: %w", err)
		}
		if info.IsDir() {
			return nil, fmt.Errorf("%s is a directory", path)
		}
		if info.Size() > viewImageMaxBytes {
			return nil, fmt.Errorf("image exceeds %d bytes limit", viewImageMaxBytes)
		}
		d, rerr := os.ReadFile(path)
		if rerr != nil {
			return nil, fmt.Errorf("read image: %w", rerr)
		}
		data = d
	}
	processed, err := media.Process(data)
	if err != nil {
		return nil, err
	}
	return &tool.ToolResult{
		Success: true,
		Output: fmt.Sprintf("已加载图片 %s（%d×%d，%s，规整后 %d KB）——图片已注入对话，下一轮即可看到内容。",
			path, processed.Width, processed.Height, processed.MediaType, len(processed.Data)/1024),
		Data: map[string]interface{}{
			"path":       displayPath(path, v.base.root),
			"media_type": processed.MediaType,
			"width":      processed.Width,
			"height":     processed.Height,
			"bytes":      len(processed.Data),
		},
		Images: []tool.ImageArtifact{{
			Data:      base64.StdEncoding.EncodeToString(processed.Data),
			MediaType: processed.MediaType,
		}},
	}, nil
}
