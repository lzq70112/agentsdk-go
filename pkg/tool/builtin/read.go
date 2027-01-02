package toolbuiltin

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lzq70112/agentsdk-go/pkg/media"
	"github.com/lzq70112/agentsdk-go/pkg/pdfextract"
	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

const (
	readMaxLineLength     = 2000
	readMaxOutputTokens   = 25000
	readDefaultPageTokens = 12000
	// readVisionDisabledMsg 是模型不支持多模态时 Read 图片直读的固定拒绝文案
	// （票 04，与 view_image 文案口径一致换主语）。
	readVisionDisabledMsg = "read is not allowed for image files because the current model does not support image inputs. Do not retry; continue based on textual information only."
	readDescription       = `Reads a text file from the local filesystem within the configured sandbox.
Usage:
- file_path can be absolute or relative to the sandbox root.
- By default, returns lines from the beginning of the file up to a ~12000-token page budget (line count adapts to line width and charset).
- A single read emits at most ~25000 tokens; requests whose output would exceed that fail with an output-too-large error that includes a suggested limit to retry with.
- For large files, read in segments with offset/limit; each partial read includes ready-to-use offset/limit parameters for the next segment.
- Lines longer than 2000 characters are truncated.
- Images (PNG/JPEG/GIF/WEBP) are detected by content and injected into the conversation; vision-incapable models get a fixed rejection.
- PDF files: text-layer pages are extracted as numbered text; scanned PDFs without a text layer return a diagnostic message. Optional "pages" parameter (e.g. "1-3,5") reads specific physical pages; out-of-range values are rejected with the total page count.
- For images use read directly (view_image remains as a compatibility alias with the same image semantics).
- Directories are rejected.`
)

const is32Bit = ^uint(0)>>32 == 0

var readSchema = &tool.JSONSchema{
	Type: "object",
	Properties: map[string]interface{}{
		"file_path": map[string]interface{}{
			"type":        "string",
			"description": "Path to the file to read (absolute or relative to the sandbox root).",
		},
		"offset": map[string]interface{}{
			"type":        "number",
			"description": "The line number to start reading from. Only provide if the file is too large to read at once",
		},
		"limit": map[string]interface{}{
			"type":        "number",
			"description": "The number of lines to read. Only provide if the file is too large to read at once. Requests whose output would exceed ~25000 tokens are rejected with a suggested limit to retry with.",
		},
		"pages": map[string]interface{}{
			"type":        "string",
			"description": "PDF only: physical page range to read, e.g. \"1-3,5\" (1-based, inclusive). Out-of-range values are rejected with the total page count.",
		},
	},
	Required: []string{"file_path"},
}

// ReadTool streams files with strict sandbox boundaries.
type ReadTool struct {
	base          *fileSandbox
	maxLineLength int
	// lazyClaudeMD 是 CLAUDE.md 家族子目录懒加载钩子（票 08）：读文件成功后
	// 以文件所在目录调用；返回 ok=true 时把附带的说明文本追加到输出尾部。
	// nil = 未接线（旧行为）。
	lazyClaudeMD func(dir string) (note string, ok bool)
	// visionEnabled 控制图片直读分支：false 时 Read 命中图片返回固定拒绝文案
	// （与 view_image 同文案口径，提示模型不要重试）。nil 指针安全。
	visionEnabled bool
}

// SetVisionEnabled 接线模型 vision 能力（票 04）：默认 true；宿主探测到
// 模型不支持多模态时置 false，Read 图片走固定拒绝文案。
func (r *ReadTool) SetVisionEnabled(enabled bool) {
	if r == nil {
		return
	}
	r.visionEnabled = enabled
}

// NewReadTool builds a ReadTool rooted at the current directory.
func NewReadTool() *ReadTool {
	return NewReadToolWithRoot("")
}

// NewReadToolWithRoot builds a ReadTool rooted at the provided directory.
func NewReadToolWithRoot(root string) *ReadTool {
	return &ReadTool{
		base:          newFileSandbox(root),
		maxLineLength: readMaxLineLength,
		visionEnabled: true,
	}
}

// NewReadToolWithSandbox builds a ReadTool using a custom sandbox.
func NewReadToolWithSandbox(root string, policy sandbox.FileSystemPolicy) *ReadTool {
	return &ReadTool{
		base:          newFileSandboxWithSandbox(root, policy),
		maxLineLength: readMaxLineLength,
		visionEnabled: true,
	}
}

// SetLazyClaudeMD 注入 CLAUDE.md 子目录懒加载钩子（票 08）。
func (r *ReadTool) SetLazyClaudeMD(fn func(dir string) (note string, ok bool)) {
	if r == nil {
		return
	}
	r.lazyClaudeMD = fn
}

func (r *ReadTool) Name() string { return "read" }

func (r *ReadTool) Description() string { return readDescription }

func (r *ReadTool) Schema() *tool.JSONSchema { return readSchema }

func (r *ReadTool) Metadata() tool.Metadata {
	return tool.Metadata{IsReadOnly: true, IsConcurrencySafe: true}
}

func (r *ReadTool) Execute(ctx context.Context, params map[string]interface{}) (*tool.ToolResult, error) {
	if ctx == nil {
		return nil, errors.New("context is nil")
	}
	if r == nil || r.base == nil {
		return nil, errors.New("read tool is not initialised")
	}
	path, err := r.resolveFilePath(ctx, params)
	if err != nil {
		return nil, err
	}
	offset, err := r.parseOffset(params)
	if err != nil {
		return nil, err
	}
	limit, explicitLimit, err := r.parseLimit(params)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// 多模态直读（票 04）：按扩展名路由到图片/PDF 分支，处理失败回落原文本
	// 读路径（错误口径不变）。票 07：.ipynb 走 notebook 摘要视图。
	state := tool.FileStateFromContext(ctx)
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp":
		return r.readImage(path)
	case ".pdf":
		pagesSpec := ""
		if raw, ok := params["pages"]; ok && raw != nil {
			s, err := coerceString(raw)
			if err != nil {
				return nil, fmt.Errorf("pages must be string: %w", err)
			}
			pagesSpec = s
		}
		return r.readPDF(path, pagesSpec, offset, limit, explicitLimit)
	case ".ipynb":
		return r.readNotebook(path, state)
	}

	// 票 02 复用桩：同参数重复读未变文件返回一行桩，不重发全文。stat 一次
	// 同时供去重判定与读后 Observe 使用（避免同一请求重复 stat）；未注入
	// FileState 时跳过（向后兼容），stat 失败走正常读路径（readFile 自会报错）。
	var info os.FileInfo
	if state != nil {
		if statInfo, statErr := os.Stat(path); statErr == nil {
			info = statInfo
			if state.ReadReuseHit(path, tool.FingerprintFromFileInfo(statInfo), offset, limit) {
				return r.reuseStubResult(path, offset, limit), nil
			}
		}
	}

	content, err := r.base.readFile(path)
	if err != nil {
		return nil, err
	}

	lines := splitFileLines(content)
	totalLines := len(lines)
	// 行数上限二选一：显式传了 limit 用之（由 25K token 输出上限兜底校验）；
	// 未传（或 <=0）按 12K token 页预算倒推本次返回的行数——中文重文件不再
	// 固定整读 2000 行，行数随行宽/字符集浮动。
	maxLines := limit
	if explicitLimit {
		if err := r.enforceOutputTokenCap(lines, offset, limit); err != nil {
			return nil, err
		}
	} else {
		maxLines = r.pageLineCount(lines, offset, readDefaultPageTokens)
	}
	formatted, returned, truncatedLineCount, truncated := r.formatLines(lines, offset, maxLines)
	// 会话状态表记录本次观察（票 02/票 03）：fullRead = 完整读到文末（truncated /
	// 空范围都算部分视图），空文件无更多内容可读视为读全。本次返回的行区间
	// （returned==0 为空区间：不并入也不冲掉既有区间）并入已读区间集合，分段
	// 读的编辑资格可累加。视图参数（offset/limit 归一值）一并记录，供复用桩
	// 判定"同视图"；指纹复用读前 stat 的结果，避免同一请求重复 stat。未注入
	// 状态表时跳过（向后兼容）。
	if state != nil && info != nil {
		fullRead := !truncated && (returned > 0 || totalLines == 0)
		state.ObserveRead(path, tool.FingerprintFromFileInfo(info), fullRead, offset, limit, offset, offset+returned-1, totalLines)
	}
	if returned == 0 {
		message := fmt.Sprintf("no content in requested range (file has %d lines)", totalLines)
		return &tool.ToolResult{
			Success: true,
			Output:  message,
			Data: map[string]interface{}{
				"path":                   displayPath(path, r.base.root),
				"offset":                 offset,
				"limit":                  maxLines,
				"total_lines":            totalLines,
				"returned_lines":         returned,
				"line_truncations":       truncatedLineCount,
				"truncated":              true,
				"range_out_of_file":      true,
				"output_tokens_estimate": 0,
			},
		}, nil
	}

	// output_tokens_estimate 估算本次实际输出的文件内容 token（不含尾部提示行）。
	tokens := estimateTokens(formatted)
	// 截断时在输出尾部提示"未读全"及其补救路径：整读可行时保留原引导并附上
	// 可照抄的续读参数；整读不可行（token 超限）时明说量级，引导分段续读，
	// 让模型在 edit 被前置守卫拒绝之前就知道可行路径。
	if truncated {
		formatted += "\n" + r.partialReadNote(lines, offset, returned, totalLines)
	}
	// CLAUDE.md 家族子目录懒加载（票 08）：读到某目录下的文件且该目录存在
	// 启动期未注入的 CLAUDE.md 时，尾部附其内容——子目录指令按需进上下文，
	// 不预载全树。钩子未接线或返回 ok=false 时不附加。
	if r.lazyClaudeMD != nil {
		if note, ok := r.lazyClaudeMD(filepath.Dir(path)); ok && strings.TrimSpace(note) != "" {
			formatted += "\n" + note
		}
	}

	return &tool.ToolResult{
		Success: true,
		Output:  formatted,
		Data: map[string]interface{}{
			"path":                   displayPath(path, r.base.root),
			"offset":                 offset,
			"limit":                  maxLines,
			"total_lines":            totalLines,
			"returned_lines":         returned,
			"line_truncations":       truncatedLineCount,
			"truncated":              truncated,
			"output_tokens_estimate": tokens,
		},
	}, nil
}

// readImage 图片直读分支（票 04）：复用 view_image 的处理链（media.Process
// 规整 + base64 注入），拒绝文案同 view_image 口径。处理失败回落文本读路径
// 由调用方 switch 处（此处直接返回 media 错误——扩展名命中但内容不是图片属
// 用户输入边界错误，不静默回落）。
func (r *ReadTool) readImage(path string) (*tool.ToolResult, error) {
	if !r.visionEnabled {
		return &tool.ToolResult{Success: false, Output: readVisionDisabledMsg}, nil
	}
	data, err := r.readRawFile(path, viewImageMaxBytes)
	if err != nil {
		return nil, err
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
			"path":       displayPath(path, r.base.root),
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

// readPDF PDF 直读分支（票 04）：按页抽取文本层，页序号标注输出；扫描版
// （无文本层）返回可诊断提示。offset/limit 行参数与文本文件同口径：页头
// [PDF page N] 行计入总行数参与分页——页头只在落入读取窗口时输出，且显式
// limit 超出 25K token 输出上限同样报错并给可照抄的续读参数（遗留补齐：
// 票 04 原实现对 PDF 整文档一次返回、不分页）。
func (r *ReadTool) readPDF(path, pagesSpec string, offset, limit int, explicitLimit bool) (*tool.ToolResult, error) {
	data, err := r.readRawFile(path, pdfMaxBytes)
	if err != nil {
		return nil, err
	}
	pages, err := pdfextract.Extract(data)
	if err != nil {
		return nil, err
	}
	// 票 05 子项 1：pages 物理页区间过滤（"1-3,5"），越界/非法由 pdfextract
	// 报错并附总页数；未传或空串 = 整文档（旧行为）。
	if strings.TrimSpace(pagesSpec) != "" {
		pages, err = pdfextract.SelectPages(pages, pagesSpec)
		if err != nil {
			return nil, err
		}
	}
	var allLines []string
	for _, page := range pages {
		allLines = append(allLines, fmt.Sprintf("[PDF page %d]", page.Number))
		allLines = append(allLines, page.Lines...)
	}
	totalLines := len(allLines)
	if explicitLimit {
		if err := r.enforceOutputTokenCap(allLines, offset, limit); err != nil {
			return nil, err
		}
	}
	maxLines := limit
	if !explicitLimit {
		maxLines = r.pageLineCount(allLines, offset, readDefaultPageTokens)
	}
	formatted, returned, truncatedLineCount, truncated := r.formatLines(allLines, offset, maxLines)
	if returned == 0 {
		message := fmt.Sprintf("no content in requested range (PDF has %d text lines)", totalLines)
		return &tool.ToolResult{
			Success: true,
			Output:  message,
			Data: map[string]interface{}{
				"path":              displayPath(path, r.base.root),
				"pdf_pages":         len(pages),
				"total_lines":       totalLines,
				"returned_lines":    0,
				"range_out_of_file": true,
				"content_kind":      "pdf_text",
			},
		}, nil
	}
	if truncated {
		formatted += "\n" + r.partialReadNote(allLines, offset, returned, totalLines)
	}
	return &tool.ToolResult{
		Success: true,
		Output:  formatted,
		Data: map[string]interface{}{
			"path":                   displayPath(path, r.base.root),
			"pdf_pages":              len(pages),
			"total_lines":            totalLines,
			"returned_lines":         returned,
			"line_truncations":       truncatedLineCount,
			"truncated":              truncated,
			"offset":                 offset,
			"limit":                  maxLines,
			"output_tokens_estimate": estimateTokens(formatted),
			"content_kind":           "pdf_text",
			"pages_with_text":        len(pages) - countEmptyPages(pages),
		},
	}, nil
}

func countEmptyPages(pages []pdfextract.Page) int {
	n := 0
	for _, p := range pages {
		if len(p.Lines) == 0 {
			n++
		}
	}
	return n
}

// readNotebook .ipynb 摘要视图（票 07）：逐 cell 输出 id + 类型 + 源码行数
// （+ outputs 行数），避免整文件 JSON 轰炸上下文——官方 Read 对 notebook 同为
// 摘要形态。摘要读以 fullRead 记入 FileState（摘要即该工具的完整视图），
// NotebookEdit 的整文件覆盖写守卫据此放行。
func (r *ReadTool) readNotebook(path string, state *tool.FileState) (*tool.ToolResult, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("stat file: %w", err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("%s is a directory", path)
	}
	// 票 #8：notebook 与主文本路径一样设读入上限。矩阵 A-19 声明 256KB，
	// 超限报错文案与主文本路径（file exceeds N bytes limit）风格一致。
	const maxNotebookBytes = 256 * 1024
	if info.Size() > maxNotebookBytes {
		return nil, fmt.Errorf("file exceeds %d bytes limit", maxNotebookBytes)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read file: %w", err)
	}
	root, derr := decodeJSONOrdered(data)
	if derr != nil {
		return nil, fmt.Errorf("%s is not a valid notebook (invalid JSON): %v", displayPath(path, r.base.root), derr)
	}
	nb, ok := root.(*jsonObject)
	if !ok {
		return nil, fmt.Errorf("%s is not a valid notebook: top level must be an object", displayPath(path, r.base.root))
	}
	cellsVal, ok := nb.get("cells")
	cells, _ := cellsVal.([]interface{})
	if !ok {
		return nil, fmt.Errorf("%s is not a valid notebook: missing cells array", displayPath(path, r.base.root))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Notebook %s: %d cell(s)\n", displayPath(path, r.base.root), len(cells))
	for i, c := range cells {
		cell, ok := c.(*jsonObject)
		if !ok {
			continue
		}
		cellType, _ := cell.getString("cell_type")
		id, _ := cell.getString("id")
		sourceLines := 0
		if src, ok := cell.get("source"); ok {
			switch v := src.(type) {
			case []interface{}:
				sourceLines = len(v)
			case string:
				sourceLines = lineCountLF(v)
			}
		}
		outputLines := 0
		if outs, ok := cell.get("outputs"); ok {
			if arr, ok := outs.([]interface{}); ok && len(arr) > 0 {
				var buf bytes.Buffer
				if err := encodeValue(arr, &buf); err == nil {
					outputLines = lineCountLF(buf.String())
				}
			}
		}
		fmt.Fprintf(&b, "%3d. id=%s type=%-8s source=%d line(s)", i+1, id, cellType, sourceLines)
		if outputLines > 0 {
			fmt.Fprintf(&b, " outputs=%d line(s)", outputLines)
		}
		b.WriteByte('\n')
	}
	b.WriteString("[note] notebook summary view: edit cells via NotebookEdit (cell_id locates the cell).")
	if state != nil && info != nil {
		// 摘要读即 notebook 工具面的完整视图：以 fullRead 记入状态表，让
		// NotebookEdit 的整文件覆盖写守卫放行（复用桩按 sourceTool=read
		// + 指纹 + 视图参数去重，同参数重复读返回桩）。
		state.ObserveRead(path, tool.FingerprintFromFileInfo(info), true, 1, 0, 1, 1, 1)
	}
	return &tool.ToolResult{
		Success: true,
		Output:  strings.TrimRight(b.String(), "\n"),
		Data: map[string]interface{}{
			"path":         displayPath(path, r.base.root),
			"content_kind": "notebook_summary",
			"cells":        len(cells),
		},
	}, nil
}

// readRawFile 多模态分支共用的原始字节读取：目录拒绝、大小防呆（与文本读
// 的 1MiB 上限独立——图片/PDF 有各自的模型输入约束）。
func (r *ReadTool) readRawFile(path string, maxBytes int64) ([]byte, error) {
	// 票 02-b：句柄化读取（OpenValidated 原子打开，W1/W2 消除）；旧策略回落
	// 路径级 os.ReadFile。
	if op, ok := r.base.SandboxPolicy().(sandbox.OpenValidatedPolicy); ok {
		fh, herr := op.OpenValidated(path, false)
		if herr != nil {
			return nil, herr
		}
		defer fh.Close()
		info, err := fh.Stat()
		if err != nil {
			return nil, fmt.Errorf("stat file: %w", err)
		}
		if info.IsDir() {
			return nil, fmt.Errorf("%s is a directory", path)
		}
		if info.Size() > maxBytes {
			return nil, fmt.Errorf("file exceeds %d bytes limit", maxBytes)
		}
		data, err := io.ReadAll(fh)
		if err != nil {
			return nil, fmt.Errorf("read file: %w", err)
		}
		return data, nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("stat file: %w", err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("%s is a directory", path)
	}
	if info.Size() > maxBytes {
		return nil, fmt.Errorf("file exceeds %d bytes limit", maxBytes)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read file: %w", err)
	}
	return data, nil
}

// readReuseStubMessage 复用桩文案：一行指向早前 tool_result 的提示（对齐
// zcode READ_FILE_UNCHANGED_STUB），不重发全文。
const readReuseStubMessage = "Wasted call — file unchanged since your last Read. Refer to that earlier tool_result instead."

// reuseStubResult 构造复用桩 ToolResult（票 02）：Data 带
// reused_previous_result 供 UI/测试识别，offset/limit 为本次请求的归一值
// （与去重键同口径）。桩不是一次新的内容观察，调用方不得在桩路径上写状态表
// （不 Observe，避免刷新 live 状态）。
func (r *ReadTool) reuseStubResult(path string, offset, limit int) *tool.ToolResult {
	return &tool.ToolResult{
		Success: true,
		Output:  readReuseStubMessage,
		Data: map[string]interface{}{
			"reused_previous_result": true,
			"path":                   displayPath(path, r.base.root),
			"offset":                 offset,
			"limit":                  limit,
		},
	}
}

func (r *ReadTool) resolveFilePath(ctx context.Context, params map[string]interface{}) (string, error) {
	if params == nil {
		return "", errors.New("params is nil")
	}
	raw, ok := params["file_path"]
	if !ok {
		return "", errors.New("file_path is required")
	}
	return r.base.resolvePath(ctx, raw)
}

func (r *ReadTool) parseOffset(params map[string]interface{}) (int, error) {
	value, err := parseLineNumber(params, "offset")
	if err != nil {
		return 0, err
	}
	if value == 0 {
		return 1, nil
	}
	if value < 0 {
		return 0, errors.New("offset must be >= 1")
	}
	return value, nil
}

// parseLimit 解析显式传入的行数上限：未传 limit（或值为 nil / <=0）时返回
// (0, false)，表示不设行数上限、走默认 token 页预算；显式传正数则返回
// (value, true)，由 25K token 输出上限兜底校验。
func (r *ReadTool) parseLimit(params map[string]interface{}) (int, bool, error) {
	value, err := parseLineNumber(params, "limit")
	if err != nil {
		return 0, false, err
	}
	if value <= 0 {
		return 0, false, nil
	}
	return value, true, nil
}

func (r *ReadTool) formatLines(lines []string, offset, limit int) (string, int, int, bool) {
	if len(lines) == 0 {
		return "", 0, 0, false
	}
	start := offset - 1
	if start < 0 {
		start = 0
	}
	if start >= len(lines) {
		return "", 0, 0, false
	}
	if limit <= 0 || limit > len(lines)-start {
		limit = len(lines) - start
	}

	var b strings.Builder
	returned := 0
	truncatedLines := 0
	truncated := start > 0 || start+limit < len(lines)

	for i := start; i < start+limit; i++ {
		lineNumber := i + 1
		formatted, lineTruncated := r.applyLineTruncation(strings.TrimRight(lines[i], "\r"))
		if lineTruncated {
			// 行内截断只计数，不置视图 truncated（票 18 GA-S4-09）：视图区间
			// 已覆盖该行全文（超长行编辑走 bash，与视图是否读全无关），置
			// truncated 会把「末尾行有行内截断」的整读降级为部分视图，模型
			// 重复读烧上下文。行内截断经 line_truncations 与 ...(truncated)
			// 后缀透出，模型可感知。
			truncatedLines++
		}
		b.WriteString(formatNumberedLine(lineNumber, formatted))
		returned++
		if i < start+limit-1 {
			b.WriteByte('\n')
		}
	}
	return b.String(), returned, truncatedLines, truncated
}

// formatNumberedLine 统一 "行号\t内容" 输出格式，供输出装填与 token 估算
// 共用，避免两处格式漂移。
func formatNumberedLine(lineNumber int, content string) string {
	return fmt.Sprintf("%6d\t%s", lineNumber, content)
}

// estimateTokens 用确定性启发估算文本的 token 数（不引入 tokenizer 依赖）：
// CJK/全角等宽区（rune >= 0x1100）按 1 rune ≈ 1 token，其余字符按
// 4 rune ≈ 1 token 向上取整。仅用于 Read 输出预算的粗估，非精确计数。
// 注意与 pkg/message.NaiveCounter（字节/4）口径不同属有意选择：这里要对
// CJK 重文件的输出页行数精确计页，勿合并两处口径。
func estimateTokens(text string) int {
	wide, narrow := 0, 0
	for _, r := range text {
		if r >= 0x1100 {
			wide++
		} else {
			narrow++
		}
	}
	return wide + (narrow+3)/4
}

// lineTokenCost 估算单行格式化输出（行号前缀 + 行内截断后的内容 + 换行）
// 的 token 数。行内截断先行，token 预算按截断后的实际输出计。
func (r *ReadTool) lineTokenCost(lineNumber int, line string) int {
	formatted, _ := r.applyLineTruncation(strings.TrimRight(line, "\r"))
	return estimateTokens(formatNumberedLine(lineNumber, formatted) + "\n")
}

// pageLineCount 计算从 offset 开始、估算输出不超过 maxTokens 的最大行数。
// 只要有剩余行就至少容纳 1 行（行内截断已把单行压到 2000 字符，正常不会
// 触发），保证分段续读总能推进；无剩余行返回 0。
func (r *ReadTool) pageLineCount(lines []string, offset, maxTokens int) int {
	start := offset - 1
	if start < 0 {
		start = 0
	}
	if start >= len(lines) {
		return 0
	}
	used, count := 0, 0
	for i := start; i < len(lines); i++ {
		cost := r.lineTokenCost(i+1, lines[i])
		if count > 0 && used+cost > maxTokens {
			break
		}
		used += cost
		count++
	}
	return count
}

// rangeTokenEstimate 估算从 offset 起最多 limit 行（limit<=0 表示读到文末）
// 实际将输出的 token 数，含行号前缀与行内截断后的内容。调用方需保证 limit
// 已按剩余行数收敛。
func (r *ReadTool) rangeTokenEstimate(lines []string, offset, limit int) int {
	start := offset - 1
	if start < 0 {
		start = 0
	}
	end := len(lines)
	if limit > 0 && start+limit < end {
		end = start + limit
	}
	used := 0
	for i := start; i < end; i++ {
		used += r.lineTokenCost(i+1, lines[i])
	}
	return used
}

// enforceOutputTokenCap 显式 limit 时校验该范围输出的 token 估算：超过 25K
// 单次上限则不发任何内容，报错并携带按 12K 页预算倒推的建议行数（可直接
// 照抄重试）。
func (r *ReadTool) enforceOutputTokenCap(lines []string, offset, limit int) error {
	remaining := len(lines) - (offset - 1)
	if limit > remaining {
		limit = remaining
	}
	if limit <= 0 {
		return nil
	}
	est := r.rangeTokenEstimate(lines, offset, limit)
	if est <= readMaxOutputTokens {
		return nil
	}
	suggested := r.pageLineCount(lines, offset, readDefaultPageTokens)
	retry := fmt.Sprintf("limit=%d", suggested)
	if offset > 1 {
		retry = fmt.Sprintf("offset=%d, limit=%d", offset, suggested)
	}
	return fmt.Errorf("output too large: reading %d lines would emit ~%d tokens (limit %d). Re-read with %s or use offset/limit to read in segments",
		limit, est, readMaxOutputTokens, retry)
}

// partialReadNote 构造部分读提示：说明本次窗口、已获编辑资格（区间语义，
// 票 03）与续读参数。分段读大文件的编辑资格可累加——已读区间内的位置可以
// 直接 edit，无需读全。
func (r *ReadTool) partialReadNote(lines []string, offset, returned, totalLines int) string {
	note := fmt.Sprintf("[note] partial read: showing lines %d-%d of %d.", offset, offset+returned-1, totalLines)
	note += " edit/write is enabled for the line ranges you have read; read the target range before editing it."
	if whole := r.rangeTokenEstimate(lines, 1, totalLines); whole <= readMaxOutputTokens {
		// 整文件一次读得全（估算 <= 25K）：附整读参数，想一次拿全时可用。
		note += fmt.Sprintf(" To read the whole file in ONE call, pass limit >= %d with no offset.", totalLines)
	} else {
		// 整文件一次读不全：明说 token 量级，引导分段续读而非反复整读撞限。
		note += fmt.Sprintf(" The whole file is ~%d tokens, above the %d-token single-call output limit, so it cannot be read in one call.", whole, readMaxOutputTokens)
	}
	if next := offset + returned; next <= totalLines {
		note += fmt.Sprintf(" To continue reading, call again with offset=%d, limit=%d.", next, returned)
	}
	note += fmt.Sprintf(" Files containing lines longer than %d characters can never be fully read - edit those via bash instead.", r.maxLineLength)
	return note
}

func (r *ReadTool) applyLineTruncation(line string) (string, bool) {
	if r.maxLineLength <= 0 || len(line) <= r.maxLineLength {
		return line, false
	}
	suffix := " ...(truncated)"
	cutoff := r.maxLineLength - len(suffix)
	if cutoff < 0 {
		cutoff = 0
	}
	// 按字节切会在 CJK 等多字节字符中间断开，产生半个 UTF-8 字符的乱码并
	// 带偏 token 估算（票 13 GA-S3-06）：截断点回退到 rune 边界。
	for cutoff > 0 && !utf8.RuneStart(line[cutoff]) {
		cutoff--
	}
	return line[:cutoff] + suffix, true
}

func splitFileLines(content string) []string {
	if content == "" {
		return nil
	}
	return strings.Split(content, "\n")
}

func parseLineNumber(params map[string]interface{}, key string) (int, error) {
	if params == nil {
		return 0, nil
	}
	raw, ok := params[key]
	if !ok || raw == nil {
		return 0, nil
	}
	value, err := coerceInt(raw)
	if err != nil {
		return 0, fmt.Errorf("%s must be a number: %w", key, err)
	}
	return value, nil
}

func coerceInt(value interface{}) (int, error) {
	switch v := value.(type) {
	case int:
		return v, nil
	case int8:
		return int(v), nil
	case int16:
		return int(v), nil
	case int32:
		return int(v), nil
	case int64:
		if is32Bit && (v > math.MaxInt32 || v < math.MinInt32) {
			return 0, fmt.Errorf("value %d out of int range", v)
		}
		return int(v), nil
	case uint:
		if uint64(v) > uint64(math.MaxInt) {
			return 0, fmt.Errorf("value %d out of int range", v)
		}
		return int(v), nil //nolint:gosec // overflow checked above
	case uint8:
		return int(v), nil
	case uint16:
		return int(v), nil
	case uint32:
		if is32Bit && uint64(v) > uint64(math.MaxInt32) {
			return 0, fmt.Errorf("value %d out of int range", v)
		}
		return int(v), nil
	case uint64:
		if v > uint64(math.MaxInt) {
			return 0, fmt.Errorf("value %d out of int range", v)
		}
		return int(v), nil
	case float32:
		if math.Trunc(float64(v)) != float64(v) {
			return 0, fmt.Errorf("value %v is not an integer", v)
		}
		return int(v), nil
	case float64:
		if math.Trunc(v) != v {
			return 0, fmt.Errorf("value %v is not an integer", v)
		}
		return int(v), nil
	case json.Number:
		if strings.Contains(v.String(), ".") {
			f, err := v.Float64()
			if err != nil {
				return 0, err
			}
			if math.Trunc(f) != f {
				return 0, fmt.Errorf("value %v is not an integer", f)
			}
			return int(f), nil
		}
		i, err := v.Int64()
		if err != nil {
			return 0, err
		}
		return coerceInt(i)
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return 0, errors.New("empty string")
		}
		i, err := strconv.Atoi(trimmed)
		if err != nil {
			return 0, err
		}
		return i, nil
	default:
		return 0, fmt.Errorf("unsupported type %T", value)
	}
}
