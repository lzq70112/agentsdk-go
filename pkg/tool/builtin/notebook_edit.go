package toolbuiltin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	crand "crypto/rand"

	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// NotebookEditTool（票 07）：对 .ipynb 的 cell 级 replace/insert/delete，
// 语义对齐官方 NotebookEdit（cell_id 定位；.ipynb 即 nbformat JSON，直接按
// JSON 结构处理，不引入 notebook 专用库）。写回用保序 JSON 编解码：除目标
// cell 的 source（insert 时另附新 cell）外，其余键序、metadata、outputs
// 语义不变；写回保留原文件缩进风格（紧凑输入保持紧凑，探测不到按 nbformat
// 官方惯例 1 空格）。不做 kernel 执行——官方 NotebookEdit 也不执行。
const notebookEditDescription = `Edits a cell of a Jupyter notebook (.ipynb) within the configured sandbox.
Usage:
- edit_mode: replace (default), insert, or delete.
- replace: replaces the source of the cell identified by cell_id with new_source; for code cells the stored execution_count and outputs are cleared (the cell is marked un-executed, matching the official NotebookEdit).
- insert: inserts a new cell (cell_type + new_source required) AFTER the cell identified by cell_id; if cell_id is omitted the new cell is inserted at the beginning of the notebook.
- delete: removes the cell identified by cell_id.
- cell_id must match an existing cell id; the error lists available ids when it does not.
- The notebook JSON structure (key order, metadata, outputs of other cells) is preserved, and the original indentation style is kept.`

var notebookEditSchema = &tool.JSONSchema{
	Type: "object",
	Properties: map[string]interface{}{
		"notebook_path": map[string]interface{}{
			"type":        "string",
			"description": "Path to the .ipynb file to edit (absolute or relative to the sandbox root).",
		},
		"cell_id": map[string]interface{}{
			"type":        "string",
			"description": "The id of the cell to edit (insert: inserts after this cell; omitted on insert prepends at the beginning).",
		},
		"new_source": map[string]interface{}{
			"type":        "string",
			"description": "The new source for the cell (replace/insert).",
		},
		"cell_type": map[string]interface{}{
			"type":        "string",
			"enum":        []interface{}{"code", "markdown"},
			"description": "The type of the cell (insert only).",
		},
		"edit_mode": map[string]interface{}{
			"type":        "string",
			"enum":        []interface{}{"replace", "insert", "delete"},
			"default":     "replace",
			"description": "The edit operation (default replace).",
		},
	},
	// 票 T14/#37：new_source 只对 replace/insert 必填（delete 可省），schema
	// Required 不再静态含 new_source，按模式校验在 Execute 内分支完成。
	Required: []string{"notebook_path"},
}

// NotebookEditTool applies cell-level edits to .ipynb notebooks.
type NotebookEditTool struct {
	base *fileSandbox

	// warnDuplicates 本轮编辑发现的重复 cell id（逗号分隔）；非空时随结果
	// 透出告警（票 18 GA-S4-13）。工具单实例并发复用，字段仅作提示透出，
	// 不参与判定，竞态无危害。
	warnDuplicates string
}

// NewNotebookEditTool builds a NotebookEditTool rooted at the current directory.
func NewNotebookEditTool() *NotebookEditTool {
	return NewNotebookEditToolWithRoot("")
}

// NewNotebookEditToolWithRoot builds a NotebookEditTool rooted at the provided directory.
func NewNotebookEditToolWithRoot(root string) *NotebookEditTool {
	return &NotebookEditTool{base: newFileSandbox(root)}
}

// NewNotebookEditToolWithSandbox builds a NotebookEditTool using a custom sandbox.
func NewNotebookEditToolWithSandbox(root string, policy sandbox.FileSystemPolicy) *NotebookEditTool {
	return &NotebookEditTool{base: newFileSandboxWithSandbox(root, policy)}
}

func (n *NotebookEditTool) Name() string { return "NotebookEdit" }

func (n *NotebookEditTool) Description() string { return notebookEditDescription }

func (n *NotebookEditTool) Schema() *tool.JSONSchema { return notebookEditSchema }

func (n *NotebookEditTool) Metadata() tool.Metadata {
	return tool.Metadata{}
}

func (n *NotebookEditTool) Execute(ctx context.Context, params map[string]interface{}) (*tool.ToolResult, error) {
	if ctx == nil {
		return nil, errors.New("context is nil")
	}
	if n == nil || n.base == nil {
		return nil, errors.New("notebook edit tool is not initialised")
	}
	path, err := n.resolveNotebookPath(ctx, params)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(filepath.Ext(path), ".ipynb") {
		return nil, fmt.Errorf("%s is not a .ipynb notebook", displayPath(path, n.base.root))
	}
	editMode, err := n.parseEditMode(params)
	if err != nil {
		return nil, err
	}
	cellID, err := parseCellID(params)
	if err != nil {
		return nil, err
	}
	// 票 T14/#37：new_source 仅 replace/insert 必填（官方 delete 可省，带了
	// 忽略）；delete 分支不再走 required 校验。
	var newSource string
	if editMode != notebookEditDelete {
		newSource, err = n.parseRequiredString(params, "new_source")
		if err != nil {
			return nil, err
		}
	}
	cellType := ""
	if editMode == notebookEditInsert {
		cellType, err = n.parseCellType(params)
		if err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	state := tool.FileStateFromContext(ctx)
	var result *tool.ToolResult
	apply := func() error {
		var applyErr error
		result, applyErr = n.applyEdit(path, editMode, cellID, cellType, newSource, state)
		return applyErr
	}
	if state != nil {
		if err := state.WithLock(path, apply); err != nil {
			return nil, err
		}
	} else if err := apply(); err != nil {
		return nil, err
	}
	return result, nil
}

const (
	notebookEditReplace = "replace"
	notebookEditInsert  = "insert"
	notebookEditDelete  = "delete"
)

// applyEdit 在 per-path 锁内完成一次 cell 编辑：读原文 → 解析（保序）→ 定位
// 目标 cell → 应用操作 → 按原文件缩进风格原子写回 → 提交写后状态。整文件
// 覆盖写复用 write 的守卫语义（读过即可，票 03）。
func (n *NotebookEditTool) applyEdit(path, editMode, cellID, cellType, newSource string, state *tool.FileState) (*tool.ToolResult, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("stat file: %w", err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("%s is a directory", path)
	}
	// 票 02-b：句柄化读取（OpenValidated 原子打开）；旧策略回落 os.ReadFile。
	var raw []byte
	if op, ok := n.base.SandboxPolicy().(sandbox.OpenValidatedPolicy); ok {
		fh, herr := op.OpenValidated(path, false)
		if herr != nil {
			return nil, herr
		}
		raw, err = io.ReadAll(fh)
		fh.Close()
		if err != nil {
			return nil, fmt.Errorf("read file: %w", err)
		}
	} else {
		raw, err = os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read file: %w", err)
		}
	}
	// 官方细节③：非 UTF-8 notebook 拒改（错误提示转码）。
	if !utf8.Valid(raw) {
		return nil, fmt.Errorf("%s is not valid UTF-8; convert the notebook to UTF-8 encoding before editing", displayPath(path, n.base.root))
	}
	root, derr := decodeJSONOrdered(raw)
	if derr != nil {
		return nil, fmt.Errorf("%s is not a valid notebook (invalid JSON): %v", displayPath(path, n.base.root), derr)
	}
	nb, ok := root.(*jsonObject)
	if !ok {
		return nil, fmt.Errorf("%s is not a valid notebook: top level must be an object", displayPath(path, n.base.root))
	}
	cellsVal, ok := nb.get("cells")
	if !ok {
		return nil, fmt.Errorf("%s is not a valid notebook: missing cells array", displayPath(path, n.base.root))
	}
	cells, ok := cellsVal.([]interface{})
	if !ok {
		return nil, fmt.Errorf("%s is not a valid notebook: cells is not an array", displayPath(path, n.base.root))
	}

	if state != nil {
		if err := state.GuardWrite(path); err != nil {
			return nil, err
		}
	}

	// 重复 cell id 告警（票 18 GA-S4-13）：两个同名 id 只会命中第一个，
	// 编辑结果可能与模型意图不符——操作前显式列出重复项。
	if dups := duplicateCellIDs(cells); len(dups) > 0 {
		n.warnDuplicates = strings.Join(dups, ", ")
		// 票 15：标记的生命周期只到本次调用终点——错误 return（超 maxBytes、
		// 写盘失败等）不清理会泄漏进下一次无关成功编辑的 Output。
		defer func() { n.warnDuplicates = "" }()
	}

	switch editMode {
	case notebookEditReplace:
		idx, err := findCellIndex(cells, cellID)
		if err != nil {
			return nil, err
		}
		cell := cells[idx].(*jsonObject)
		cell.set("source", sourceLines(newSource))
		// 官方细节①：replace code cell 清执行态——删 execution_count 与
		// outputs，其余键与键序不动（对齐官方 NotebookEdit 标记未执行）。
		if ct, ok := cell.getString("cell_type"); ok && ct == "code" {
			cell.delete("execution_count")
			cell.delete("outputs")
		}
	case notebookEditInsert:
		newCell := &jsonObject{
			keys: []string{"cell_type", "id", "metadata", "source"},
			vals: map[string]interface{}{
				"cell_type": cellType,
				"id":        newCellID(cells),
				"metadata":  &jsonObject{vals: map[string]interface{}{}},
				"source":    sourceLines(newSource),
			},
		}
		if cellID == "" {
			// 官方细节②：无 cell_id 插到开头（行为修正，原实现为追加末尾）。
			cells = append([]interface{}{newCell}, cells...)
		} else {
			idx, err := findCellIndex(cells, cellID)
			if err != nil {
				return nil, err
			}
			cells = append(cells[:idx+1], append([]interface{}{newCell}, cells[idx+1:]...)...)
		}
		nb.set("cells", cells)
	case notebookEditDelete:
		idx, err := findCellIndex(cells, cellID)
		if err != nil {
			return nil, err
		}
		cells = append(cells[:idx], cells[idx+1:]...)
		nb.set("cells", cells)
	default:
		return nil, fmt.Errorf("unsupported edit_mode %q", editMode)
	}

	var buf bytes.Buffer
	indent := detectIndent(raw)
	if err := encodeValueIndented(nb, &buf, indent, 0); err != nil {
		return nil, fmt.Errorf("encode notebook: %w", err)
	}
	updated := buf.String()
	// 原文件以换行结尾则保持结尾换行（nbformat 惯例）。
	if bytes.HasSuffix(raw, []byte("\n")) && !strings.HasSuffix(updated, "\n") {
		updated += "\n"
	}
	if n.base.maxBytes > 0 && int64(len(updated)) > n.base.maxBytes {
		return nil, fmt.Errorf("edited content exceeds %d bytes limit", n.base.maxBytes)
	}
	if err := n.base.writeFile(path, updated, info.Mode()); err != nil {
		return nil, err
	}
	if state != nil {
		if newInfo, statErr := os.Stat(path); statErr == nil {
			state.CommitWrite(path, tool.FingerprintFromFileInfo(newInfo), lineCountLF(updated))
		}
	}
	output := fmt.Sprintf("applied %s to notebook cell", editMode)
	if editMode == notebookEditInsert && cellID == "" {
		// 票 T14/#37：insert 缺 cell_id 按官方语义插到开头，行为保留但在结果
		// 中注明位置，模型可感知而非静默。
		output += " (no cell_id given: new cell inserted at the beginning of the notebook)"
	}
	if n.warnDuplicates != "" {
		// 重复 cell id 告警（票 18 GA-S4-13）：显式列出，模型可改用精确
		// 手段定位目标 cell。
		output += fmt.Sprintf("\n[warning] duplicate cell ids detected: %s (first match was edited)", n.warnDuplicates)
	}
	return &tool.ToolResult{
		Success: true,
		Output:  output,
		Data: map[string]interface{}{
			"path":      displayPath(path, n.base.root),
			"edit_mode": editMode,
			"cell_id":   cellID,
			"bytes":     len(updated),
		},
	}, nil
}

// collectCellIDs 收集全部 cell id（用于重复检测与提示列出）。
func collectCellIDs(cells []interface{}) []string {
	var ids []string
	for _, c := range cells {
		if cell, ok := c.(*jsonObject); ok {
			if id, ok := cell.getString("id"); ok {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

// duplicateCellIDs 返回 notebook 中出现多于一次的 cell id（票 18 GA-S4-13）。
func duplicateCellIDs(cells []interface{}) []string {
	counts := map[string]int{}
	for _, id := range collectCellIDs(cells) {
		counts[id]++
	}
	var dups []string
	for _, id := range collectCellIDs(cells) {
		if counts[id] > 1 {
			dups = append(dups, id)
			counts[id] = 0 // 每个重复 id 只报一次
		}
	}
	return dups
}

// findCellIndex 按 id 定位 cell；未命中时报错并列出全部可用 cell id（票 07）。
// 存在重复 cell id 时告警（写入警告上下文由调用方透出，票 18 GA-S4-13）。
func findCellIndex(cells []interface{}, cellID string) (int, error) {
	if strings.TrimSpace(cellID) == "" {
		return 0, fmt.Errorf("cell_id is required; available cell ids: %s", listCellIDs(cells))
	}
	var available []string
	for i, c := range cells {
		cell, ok := c.(*jsonObject)
		if !ok {
			continue
		}
		if id, ok := cell.getString("id"); ok && id == cellID {
			return i, nil
		}
		if id, ok := cell.getString("id"); ok {
			available = append(available, id)
		}
	}
	return 0, fmt.Errorf("cell_id %q not found in notebook; available cell ids: %s", cellID, strings.Join(available, ", "))
}

func listCellIDs(cells []interface{}) string {
	var ids []string
	for _, c := range cells {
		if cell, ok := c.(*jsonObject); ok {
			if id, ok := cell.getString("id"); ok {
				ids = append(ids, id)
			}
		}
	}
	if len(ids) == 0 {
		return "(none)"
	}
	return strings.Join(ids, ", ")
}

// sourceLines 把 new_source 拆为 nbformat source 数组：每行带尾部 \n（末行除外）。
func sourceLines(source string) []interface{} {
	lines := strings.SplitAfter(source, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	out := make([]interface{}, len(lines))
	for i, l := range lines {
		out[i] = l
	}
	return out
}

// newCellIDMaxRandomAttempts 随机 id 碰撞重试上限，超限后序号兜底。
const newCellIDMaxRandomAttempts = 8

// newCellID 生成不与既有 cell 冲突的 8 位 hex id。
func newCellID(cells []interface{}) string {
	taken := map[string]struct{}{}
	for _, c := range cells {
		if cell, ok := c.(*jsonObject); ok {
			if id, ok := cell.getString("id"); ok {
				taken[id] = struct{}{}
			}
		}
	}
	for attempt := 0; ; attempt++ {
		var id string
		if attempt < newCellIDMaxRandomAttempts {
			var rnd [4]byte
			if _, err := crand.Read(rnd[:]); err != nil {
				// 随机源失败不返回固定 "cell"（票 18 GA-S4-14）：恒值必与
				// 既有 cell 撞 id；退化为按 attempt 序号衍生的确定性 id，
				// 去重循环继续保证不撞。
				id = fmt.Sprintf("cell-r%d-%x", attempt, len(taken))
			} else {
				id = fmt.Sprintf("%x", rnd)
			}
		} else {
			// 随机碰撞超限：序号兜底，循环条件保证不撞 taken。
			id = fmt.Sprintf("cell-%08x-%d", len(taken), attempt)
		}
		if _, clash := taken[id]; !clash {
			return id
		}
	}
}

func (n *NotebookEditTool) resolveNotebookPath(ctx context.Context, params map[string]interface{}) (string, error) {
	if params == nil {
		return "", errors.New("params is nil")
	}
	raw, ok := params["notebook_path"]
	if !ok {
		return "", errors.New("notebook_path is required")
	}
	return n.base.resolvePath(ctx, raw)
}

func (n *NotebookEditTool) parseEditMode(params map[string]interface{}) (string, error) {
	raw, ok := params["edit_mode"]
	if !ok || raw == nil {
		return notebookEditReplace, nil
	}
	value, err := coerceString(raw)
	if err != nil {
		return "", fmt.Errorf("edit_mode must be string: %w", err)
	}
	value = strings.ToLower(strings.TrimSpace(value))
	switch value {
	case notebookEditReplace, notebookEditInsert, notebookEditDelete:
		return value, nil
	case "":
		return notebookEditReplace, nil
	default:
		return "", fmt.Errorf("edit_mode must be one of replace/insert/delete, got %q", value)
	}
}

func (n *NotebookEditTool) parseCellType(params map[string]interface{}) (string, error) {
	raw, ok := params["cell_type"]
	if !ok || raw == nil {
		return "", errors.New("cell_type is required for insert")
	}
	value, err := coerceString(raw)
	if err != nil {
		return "", fmt.Errorf("cell_type must be string: %w", err)
	}
	value = strings.ToLower(strings.TrimSpace(value))
	if value != "code" && value != "markdown" {
		return "", fmt.Errorf("cell_type must be code or markdown, got %q", value)
	}
	return value, nil
}

func (n *NotebookEditTool) parseRequiredString(params map[string]interface{}, key string) (string, error) {	if params == nil {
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

// parseCellID 解析 cell_id（票 T14/#37）：缺参/nil 返回空串（insert 无 cell_id
// 官方语义为插到开头），但类型非字符串（数字、对象等）时显式报错——修复前
// paramStringOrEmpty 静默 coerce 失败为空串，非法 cell_id 被误当省参无从察觉。
func parseCellID(params map[string]interface{}) (string, error) {
	raw, ok := params["cell_id"]
	if !ok || raw == nil {
		return "", nil
	}
	value, err := coerceString(raw)
	if err != nil {
		return "", fmt.Errorf("cell_id must be string: %w", err)
	}
	return value, nil
}

func paramStringOrEmpty(params map[string]interface{}, key string) string {
	raw, ok := params[key]
	if !ok || raw == nil {
		return ""
	}
	value, err := coerceString(raw)
	if err != nil {
		return ""
	}
	return value
}

// jsonObject 是保序 JSON 对象：decode 保留键序，encode 按原序写出——notebook
// 写回只动目标 cell，其余键（含 metadata 内层）语义不变，缩进按原文件风格
// 保留（票 07 及其遗留修复）。
type jsonObject struct {
	keys []string
	vals map[string]interface{}
}

func (o *jsonObject) get(key string) (interface{}, bool) {
	if o == nil {
		return nil, false
	}
	v, ok := o.vals[key]
	return v, ok
}

func (o *jsonObject) set(key string, value interface{}) {
	if _, exists := o.vals[key]; !exists {
		o.keys = append(o.keys, key)
	}
	o.vals[key] = value
}

func (o *jsonObject) getString(key string) (string, bool) {
	v, ok := o.get(key)
	if !ok {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}

// delete 移除键且不破坏其余键序；键不存在时为 no-op。
func (o *jsonObject) delete(key string) {
	if _, exists := o.vals[key]; !exists {
		return
	}
	delete(o.vals, key)
	for i, k := range o.keys {
		if k == key {
			o.keys = append(o.keys[:i], o.keys[i+1:]...)
			break
		}
	}
}

// decodeJSONOrdered 把 JSON 文本解析为保序结构（对象 *jsonObject、数组
// []interface{}、标量原样，数字 json.Number）。
func decodeJSONOrdered(data []byte) (interface{}, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	value, err := decodeOrderedValue(dec)
	if err != nil {
		return nil, err
	}
	// 尾部只允许空白（json.Decoder 首值后残留 token 视为非法 notebook）。
	if _, err := dec.Token(); err == nil {
		return nil, errors.New("unexpected trailing content")
	}
	return value, nil
}

func decodeOrderedValue(dec *json.Decoder) (interface{}, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return tok, nil
	}
	switch delim {
	case '{':
		obj := &jsonObject{vals: map[string]interface{}{}}
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			key, ok := keyTok.(string)
			if !ok {
				return nil, errors.New("invalid object key")
			}
			value, err := decodeOrderedValue(dec)
			if err != nil {
				return nil, err
			}
			obj.set(key, value)
		}
		if _, err := dec.Token(); err != nil { // consume '}'
			return nil, err
		}
		return obj, nil
	case '[':
		var arr []interface{}
		for dec.More() {
			value, err := decodeOrderedValue(dec)
			if err != nil {
				return nil, err
			}
			arr = append(arr, value)
		}
		if _, err := dec.Token(); err != nil { // consume ']'
			return nil, err
		}
		if arr == nil {
			arr = []interface{}{}
		}
		return arr, nil
	default:
		return nil, fmt.Errorf("unexpected delimiter %v", delim)
	}
}

// encodeValue 把 decodeJSONOrdered 的产物写回 JSON 文本（键序保持、json.Number
// 原样输出、字符串经 encoding/json 转义）。
func encodeValue(value interface{}, buf *bytes.Buffer) error {
	switch v := value.(type) {
	case *jsonObject:
		buf.WriteByte('{')
		for i, key := range v.keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			keyJSON, err := json.Marshal(key)
			if err != nil {
				return err
			}
			buf.Write(keyJSON)
			buf.WriteByte(':')
			if err := encodeValue(v.vals[key], buf); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
		return nil
	case []interface{}:
		buf.WriteByte('[')
		for i, item := range v {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := encodeValue(item, buf); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
		return nil
	case string:
		encoded, err := json.Marshal(v)
		if err != nil {
			return err
		}
		buf.Write(encoded)
		return nil
	case json.Number, bool, nil:
		encoded, err := json.Marshal(v)
		if err != nil {
			return err
		}
		buf.Write(encoded)
		return nil
	default:
		encoded, err := json.Marshal(v)
		if err != nil {
			return err
		}
		buf.Write(encoded)
		return nil
	}
}

// detectIndent 从原文件探测缩进风格：取行首空白序列（多行值内部除外，故只认
// 行首为空白且下一非空白字符为 '{'、'['、'"'、'-'、数字等 JSON token 起始的
// 短缩进段）。返回 "" 表示保持紧凑；tab 原样；空格数原样；探测不到时按
// nbformat 官方写盘惯例返回 1 空格。仅当原文件为多行（含换行）时才视为有缩进。
func detectIndent(raw []byte) string {
	s := string(raw)
	if !strings.Contains(s, "\n") {
		return ""
	}
	// 候选缩进频次统计：只统计「整行缩进后紧跟结构 token 起始字符」的行，
	// 避免把多行字符串值内部的空白误判为缩进。
	counts := map[string]int{}
	maxLen := 0
	for _, line := range strings.Split(s, "\n")[1:] {
		trimmed := strings.TrimLeft(line, " \t")
		if trimmed == "" {
			continue
		}
		prefix := line[:len(line)-len(trimmed)]
		if prefix == "" {
			continue
		}
		// 结构 token 起始字符：括号、引号（键/字符串）、标量起始。
		c := trimmed[0]
		if c == '{' || c == '[' || c == '"' || c == '-' || c == 't' || c == 'f' || c == 'n' || (c >= '0' && c <= '9') {
			if len(prefix) <= 16 {
				counts[prefix]++
				if len(prefix) > maxLen {
					maxLen = len(prefix)
				}
			}
		}
	}
	if len(counts) == 0 {
		return ""
	}
	// 最短候选缩进作为基准单元（最外层缩进必然最短；嵌套更深的行是它的整数倍）。
	best := ""
	for k := range counts {
		if best == "" || len(k) < len(best) {
			best = k
		}
	}
	if best == "" {
		return ""
	}
	if strings.Contains(best, "\t") {
		return "\t"
	}
	return best
}

// encodeValueIndented 按 decodeJSONOrdered 的产物写回 JSON 文本，保持键序与
// json.Number 原样输出，并按 indent 缩进（"" = 紧凑）。新增/改动的值与既有
// 值统一用同一缩进风格，保证写回文件风格一致（票 07 遗留修复）。
func encodeValueIndented(value interface{}, buf *bytes.Buffer, indent string, depth int) error {
	if indent == "" {
		return encodeValue(value, buf)
	}
	nl := func(depth int) {
		buf.WriteByte('\n')
		for i := 0; i < depth; i++ {
			buf.WriteString(indent)
		}
	}
	switch v := value.(type) {
	case *jsonObject:
		if len(v.keys) == 0 {
			buf.WriteString("{}")
			return nil
		}
		buf.WriteByte('{')
		for i, key := range v.keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			nl(depth + 1)
			keyJSON, err := json.Marshal(key)
			if err != nil {
				return err
			}
			buf.Write(keyJSON)
			buf.WriteString(": ")
			if err := encodeValueIndented(v.vals[key], buf, indent, depth+1); err != nil {
				return err
			}
		}
		nl(depth)
		buf.WriteByte('}')
		return nil
	case []interface{}:
		if len(v) == 0 {
			buf.WriteString("[]")
			return nil
		}
		buf.WriteByte('[')
		for i, item := range v {
			if i > 0 {
				buf.WriteByte(',')
			}
			nl(depth + 1)
			if err := encodeValueIndented(item, buf, indent, depth+1); err != nil {
				return err
			}
		}
		nl(depth)
		buf.WriteByte(']')
		return nil
	default:
		return encodeValue(value, buf)
	}
}
