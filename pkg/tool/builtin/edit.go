package toolbuiltin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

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
	path, err := e.resolveFilePath(ctx, params)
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

	// 票 #31：FF FE / FE FF 开头是 UTF-16 BOM。极端 UTF-16 内容（首字节非
	// NUL）可绕过 readFile 的 NUL 嗅探进到这里， readFile 也可能在嗅探层就
	// 拒掉；先读文件头显式检测，两条路径都给专门文案引导先转码。
	if head, herr := readEditFileHead(path, 2); herr == nil && len(head) >= 2 &&
		((head[0] == 0xFF && head[1] == 0xFE) || (head[0] == 0xFE && head[1] == 0xFF)) {
		return nil, fmt.Errorf("%s is a UTF-16 encoded file; convert the file to UTF-8 encoding before editing", displayPath(path, e.base.root))
	}

	content, err := e.base.readFile(path)
	if err != nil {
		return nil, err
	}

	// 票 05 子项 2：非 UTF-8 文件拒改（对齐官方「非 UTF-8 拒改」语义），
	// 错误文案提示先转码；与票 07 notebook_edit 的拒绝语义同构。替换按字节
	// 精确匹配，GBK 内容即使碰巧匹配上也会把乱码字面量写回，故读入后统一拒绝。
	if !utf8.ValidString(content) {
		return nil, fmt.Errorf("%s is not valid UTF-8; convert the file to UTF-8 encoding before editing", displayPath(path, e.base.root))
	}

	// 票 23 #67：混合换行文件改为按行精确匹配（CRLF/LF 逐行原样比较），
	// 不再整体归一后按多数风格重写未替换行。仅当字节级匹配不到、且差异仅
	// 来自换行风格时，才降级到 LF 归一形态匹配（含行号前缀/引号降级）；
	// 降级写回仍沿用下方 detectCRLFStyle 恢复逻辑（归一路径）。
	working := content
	oldNorm := oldString
	newNorm := newString
	if len(matchRanges(content, oldString)) == 0 {
		working = normalizeLineEndings(content)
		oldNorm = normalizeLineEndings(oldString)
		newNorm = normalizeLineEndings(newString)
	}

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

	// 票 03 区间守卫：匹配成功后把每处命中的字节偏移换算为 1 基行号范围，
	// 逐一检查是否完全落在已读区间内（未读文件的错误从"一律 has not been
	// read yet"演进为：匹配不到 → not found；匹配到但未读 → 区间守卫文案，
	// 无 entry 时仍为 has not been read 原文案）。
	var hits []editHit
	if state != nil {
		hits = make([]editHit, len(useRanges))
		for i, r := range useRanges {
			hits[i] = newEditHit(working, r, newNorm)
		}
		for _, h := range hits {
			if err := state.GuardEdit(path, h.startLine, h.endLine); err != nil {
				return nil, err
			}
		}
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
	// 票 23 #67：仅归一降级路径才整体恢复 CRLF；字节级精确路径的未替换行
	// 保持原换行字节，不做整体重写。
	if byteExact := len(matchRanges(content, oldString)) > 0; !byteExact && detectCRLFStyle(content) {
		updated = strings.ReplaceAll(updated, "\n", "\r\n")
	}

	if e.base.maxBytes > 0 && int64(len(updated)) > e.base.maxBytes {
		return nil, fmt.Errorf("edited content exceeds %d bytes limit", e.base.maxBytes)
	}
	if err := e.base.writeFile(path, updated, info.Mode()); err != nil {
		return nil, err
	}
	if state != nil {
		// 提交新状态（票 03）：多命中从最后一个命中往前逐个应用，避免平移
		// 互踩；指纹为写后值（freshness：连续编辑无需重读）。任一命中的接缝
		// 结构变化（尾随 \n 不对称）时区间无法安全平移，整体失效。
		if newInfo, statErr := os.Stat(path); statErr == nil {
			newFp := tool.FingerprintFromFileInfo(newInfo)
			if seamInvalid(hits) {
				state.InvalidateRanges(path, newFp, lineCountLF(updated))
			} else {
				for i := len(hits) - 1; i >= 0; i-- {
					h := hits[i]
					state.CommitEdit(path, newFp, h.startLine, h.endLine, h.newLines)
				}
			}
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

// editHit 记录一处命中在旧文件中的行号范围与替换后的新行数（票 03 区间守卫
// 与状态平移的输入）。
type editHit struct {
	startLine int // 命中起始行（1 基）
	endLine   int // 命中结束行（1 基，含）
	newLines  int // 替换后该处占据的行数
	// seamChanged 表示命中片段与替换内容的尾随换行状态不同（一方以 \n 结尾
	// 另一方不以）：接缝行合并/裂开，行区间平移的映射失真，无法安全平移
	//（票 03「无法安全平移直接失效」条款）。
	seamChanged bool
}

// newEditHit 把 working 上的字节偏移命中区间换算为 1 基行号范围，并推算替换
// 后的新行数：
//   - 起止行号按命中字节边界之前的 \n 计数；命中以 \n 结尾时该 \n 属于命中的
//     最后一行，不额外多算一行；
//   - newLines = 旧跨度 + 行数差，行数差 = newNorm 行数 − 被替换片段行数
//     （lineCountLF 口径；尾随 \n 状态相同时与替换前后总行数变化严格一致）；
//   - new 为空且命中不以 \n 结尾：命中处的行保留为空行（接缝 \n 属上下文），
//     行数差 = −frag 内换行数；
//   - 尾随 \n 状态不同（frag 尾 \n XOR new 尾 \n，空串视为不尾 \n）：接缝
//     结构变化，标记 seamChanged 由调用方整体失效区间。
func newEditHit(working string, r [2]int, newNorm string) editHit {
	startLine := strings.Count(working[:r[0]], "\n") + 1
	endLine := strings.Count(working[:r[1]], "\n") + 1
	if r[1] > r[0] && working[r[1]-1] == '\n' {
		endLine--
	}
	frag := working[r[0]:r[1]]
	fragTail := frag != "" && frag[len(frag)-1] == '\n'
	newTail := newNorm != "" && newNorm[len(newNorm)-1] == '\n'
	newLines := endLine - startLine + 1 + lineCountLF(newNorm) - lineCountLF(frag)
	if newNorm == "" && !fragTail {
		newLines = endLine - startLine + 1 - strings.Count(frag, "\n")
	}
	return editHit{
		startLine:   startLine,
		endLine:     endLine,
		newLines:    newLines,
		seamChanged: fragTail != newTail,
	}
}

// seamInvalid 报告任一命中存在接缝结构变化（replace_all 多命中任一命中即整体失效）。
func seamInvalid(hits []editHit) bool {
	for _, h := range hits {
		if h.seamChanged {
			return true
		}
	}
	return false
}

// lineCountLF 按行计数字符串行数：\n 计数 + 末尾无换行时补 1；空串为 0 行。
func lineCountLF(s string) int {
	if s == "" {
		return 0
	}
	n := strings.Count(s, "\n")
	if s[len(s)-1] != '\n' {
		n++
	}
	return n
}

// createNewFile 处理 old_string 为空且文件不存在的情形（edit 兼作建新文件）。
func (e *EditTool) createNewFile(path, newString string, state *tool.FileState) (*tool.ToolResult, error) {
	if err := e.base.writeFile(path, newString, 0); err != nil {
		return nil, err
	}
	if state != nil {
		if info, statErr := os.Stat(path); statErr == nil {
			// 模型写了全文件 = 知道全文件：区间重置为 [1, 写后总行数]。
			state.CommitWrite(path, tool.FingerprintFromFileInfo(info), lineCountLF(newString))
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
		// 空文件填充无行号语义，走整文件写守卫（票 03：读过即可，不要求读全；
		// 空文件读一次即 fullRead 视图）。
		if err := state.GuardWrite(path); err != nil {
			return nil, err
		}
	}
	if err := e.base.writeFile(path, newString, info.Mode()); err != nil {
		return nil, err
	}
	if state != nil {
		if newInfo, statErr := os.Stat(path); statErr == nil {
			state.CommitWrite(path, tool.FingerprintFromFileInfo(newInfo), lineCountLF(newString))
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

func (e *EditTool) resolveFilePath(ctx context.Context, params map[string]interface{}) (string, error) {
	if params == nil {
		return "", errors.New("params is nil")
	}
	raw, ok := params["file_path"]
	if !ok {
		return "", errors.New("file_path is required")
	}
	return e.base.resolvePath(ctx, raw)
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

// readEditFileHead 读文件前 n 字节（票 #31 UTF-16 BOM 检测），读失败由调用方
// 忽略并回落既有错误链。
func readEditFileHead(path string, n int) ([]byte, error) {
	fh, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	buf := make([]byte, n)
	read, err := io.ReadFull(fh, buf)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return nil, err
	}
	return buf[:read], nil
}
