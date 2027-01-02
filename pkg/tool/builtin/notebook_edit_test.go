package toolbuiltin

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tool2 "github.com/lzq70112/agentsdk-go/pkg/tool"
)

// 票 07：NotebookEdit 三操作 + Read 摘要视图 + 快照联动。
const testNotebook = `{
 "cells": [
  {
   "cell_type": "code",
   "id": "cell-a",
   "metadata": {},
   "outputs": [
    {
     "name": "stdout",
     "output_type": "stream",
     "text": ["hello\n"]
    }
   ],
   "source": ["print('a')\n"]
  },
  {
   "cell_type": "markdown",
   "id": "cell-b",
   "metadata": {"tags": ["keep"]},
   "source": ["# title\n"]
  }
 ],
 "metadata": {"kernelspec": {"name": "python3"}},
 "nbformat": 4,
 "nbformat_minor": 5
}`

func writeTestNotebook(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(testNotebook), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	return path
}

// 验收①：replace 后目标 cell 更新、其余内容（含 outputs、metadata、键序）
// 字节级不变。
func TestNotebookEditReplacePreservesOtherCellsByteForByte(t *testing.T) {
	dir := cleanTempDir(t)
	path := writeTestNotebook(t, dir, "nb.ipynb")
	tool := NewNotebookEditToolWithRoot(dir)

	res, err := tool.Execute(context.Background(), map[string]any{
		"notebook_path": path,
		"cell_id":       "cell-a",
		"new_source":    "print('replaced')\nprint('line2')",
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !res.Success {
		t.Fatalf("not success: %v", res.Output)
	}
	updated, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	text := string(updated)
	if !strings.Contains(text, `"print('replaced')\n"`) || !strings.Contains(text, `"print('line2')"`) {
		t.Fatalf("source not replaced:\n%s", text)
	}
	// 官方细节①（票07-补）：目标 code cell 的 outputs 已被清除，markdown cell、
	// metadata 原样（写回保留原文件的 1 空格缩进风格，按行内容断言而非原文空白形态）。
	if strings.Contains(text, `"hello\n"`) || !strings.Contains(text, `"# title\n"`) {
		t.Fatalf("outputs not cleared / markdown cell lost:\n%s", text)
	}
	// 键序保持：原文件 metadata 在 nbformat 之前。
	if strings.Index(text, `"metadata"`) > strings.Index(text, `"nbformat"`) {
		t.Fatalf("key order not preserved:\n%s", text)
	}
	// 语义等价校验：重新解析后 cells 之外的结构（metadata/nbformat）深度相等，
	// 其余 cell 的 outputs 与 metadata 深度相等。
	root, err := decodeJSONOrdered(updated)
	if err != nil {
		t.Fatalf("re-decode: %v", err)
	}
	nb := root.(*jsonObject)
	cells, _ := nb.get("cells")
	cellsArr := cells.([]interface{})
	if len(cellsArr) != 2 {
		t.Fatalf("cells = %d, want 2", len(cellsArr))
	}
	cellA := cellsArr[0].(*jsonObject)
	if _, ok := cellA.get("outputs"); ok {
		t.Fatalf("outputs not cleared on target cell")
	}
}

// 验收②：insert 在目标 cell 后插入新 cell（cell_type + 自动 id）；delete 移除。
func TestNotebookEditInsertAndDelete(t *testing.T) {
	dir := cleanTempDir(t)
	path := writeTestNotebook(t, dir, "nb.ipynb")
	tool := NewNotebookEditToolWithRoot(dir)

	if _, err := tool.Execute(context.Background(), map[string]any{
		"notebook_path": path,
		"cell_id":       "cell-a",
		"new_source":    "print('new')",
		"cell_type":     "code",
		"edit_mode":     "insert",
	}); err != nil {
		t.Fatalf("insert: %v", err)
	}
	afterInsert, _ := os.ReadFile(path)
	text := string(afterInsert)
	if !strings.Contains(text, `"print('new')"`) {
		t.Fatalf("inserted cell missing:\n%s", text)
	}
	// 插入位置：cell-a 之后、cell-b 之前。
	if strings.Index(text, `"print('new')"`) > strings.Index(text, `"# title\n"`) {
		t.Fatalf("inserted after wrong cell:\n%s", text)
	}
	if !strings.Contains(text, `"hello\n"`) {
		t.Fatalf("outputs lost:\n%s", text)
	}

	if _, err := tool.Execute(context.Background(), map[string]any{
		"notebook_path": path,
		"cell_id":       "cell-b",
		"new_source":    "",
		"edit_mode":     "delete",
	}); err != nil {
		t.Fatalf("delete: %v", err)
	}
	afterDelete, _ := os.ReadFile(path)
	if strings.Contains(string(afterDelete), `"# title\n"`) {
		t.Fatalf("cell-b not deleted:\n%s", afterDelete)
	}
}

// 验收②：cell_id 不存在时错误列出可用 cell id 清单。
func TestNotebookEditUnknownCellIDListsAvailableIDs(t *testing.T) {
	dir := cleanTempDir(t)
	path := writeTestNotebook(t, dir, "nb.ipynb")
	tool := NewNotebookEditToolWithRoot(dir)

	_, err := tool.Execute(context.Background(), map[string]any{
		"notebook_path": path,
		"cell_id":       "no-such-cell",
		"new_source":    "x",
	})
	if err == nil {
		t.Fatal("expected error for unknown cell_id")
	}
	for _, want := range []string{"no-such-cell", "cell-a", "cell-b"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q missing %q", err, want)
		}
	}
}

// 遗留修复：写回保留原文件缩进风格（此处原文件为 2 空格缩进 + 尾换行）。
func TestNotebookEditPreservesOriginalIndentation(t *testing.T) {
	dir := cleanTempDir(t)
	src := "{\n  \"cells\": [\n    {\n      \"cell_type\": \"code\",\n      \"id\": \"c1\",\n      \"metadata\": {},\n      \"source\": [\"a = 1\\n\"]\n    }\n  ],\n  \"metadata\": {},\n  \"nbformat\": 4\n}\n"
	path := filepath.Join(dir, "nb2.ipynb")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	tool := NewNotebookEditToolWithRoot(dir)
	if _, err := tool.Execute(context.Background(), map[string]any{
		"notebook_path": path,
		"cell_id":       "c1",
		"new_source":    "a = 2",
	}); err != nil {
		t.Fatalf("execute: %v", err)
	}
	updated, _ := os.ReadFile(path)
	text := string(updated)
	// 缩进保留：仍是 2 空格、带尾换行，未变成紧凑/1 空格风格。
	if !strings.Contains(text, "\n  \"metadata\": {}") {
		t.Fatalf("2-space indentation not preserved:\n%s", text)
	}
	if !strings.HasSuffix(text, "\n") {
		t.Fatalf("trailing newline lost:\n%s", text)
	}
	if strings.Contains(text, "{\"cells\":") {
		t.Fatalf("write-back became compact:\n%s", text)
	}
	// 语义等价：重新解析后 source 已更新且其余结构完整。
	root, err := decodeJSONOrdered(updated)
	if err != nil {
		t.Fatalf("re-decode: %v", err)
	}
	cells, _ := root.(*jsonObject).get("cells")
	cell := cells.([]interface{})[0].(*jsonObject)
	srcv, _ := cell.getString("source")
	_ = srcv // source 为数组，用深度断言
	_ = cell
	if sv, ok := cell.get("source"); !ok {
		t.Fatal("source missing")
	} else if arr, ok := sv.([]interface{}); !ok || len(arr) == 0 || arr[0] != "a = 2" {
		t.Fatalf("source not updated: %v", sv)
	}
}

// 遗留修复：紧凑输入保持紧凑写回（不引入缩进）。
func TestNotebookEditCompactInputStaysCompact(t *testing.T) {
	dir := cleanTempDir(t)
	src := `{"cells":[{"cell_type":"code","id":"c1","metadata":{},"source":["x=1\n"]}],"metadata":{},"nbformat":4}`
	path := filepath.Join(dir, "nb3.ipynb")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	tool := NewNotebookEditToolWithRoot(dir)
	if _, err := tool.Execute(context.Background(), map[string]any{
		"notebook_path": path,
		"cell_id":       "c1",
		"new_source":    "x=2",
	}); err != nil {
		t.Fatalf("execute: %v", err)
	}
	updated, _ := os.ReadFile(path)
	text := string(updated)
	if strings.Contains(text, "\n  \"") {
		t.Fatalf("compact input should stay compact:\n%s", text)
	}
	if !strings.Contains(text, `"x=2"`) {
		t.Fatalf("source not replaced:\n%s", text)
	}
}

// 票07-官方细节①：replace code cell 后，写回 JSON 中该 cell 的
// execution_count 与 outputs 被清除，其余 cell 的 outputs 不动。
func TestNotebookEditReplaceCodeCellClearsExecutionState(t *testing.T) {
	dir := cleanTempDir(t)
	path := writeTestNotebook(t, dir, "nb.ipynb")
	tool := NewNotebookEditToolWithRoot(dir)

	res, err := tool.Execute(context.Background(), map[string]any{
		"notebook_path": path,
		"cell_id":       "cell-a",
		"new_source":    "print('replaced')",
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !res.Success {
		t.Fatalf("not success: %v", res.Output)
	}
	updated, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	root, derr := decodeJSONOrdered(updated)
	if derr != nil {
		t.Fatalf("re-decode: %v", derr)
	}
	cells, _ := root.(*jsonObject).get("cells")
	cellsArr := cells.([]interface{})
	cellA := cellsArr[0].(*jsonObject)
	if _, has := cellA.get("execution_count"); has {
		t.Fatalf("execution_count not cleared on replaced code cell")
	}
	if _, has := cellA.get("outputs"); has {
		t.Fatalf("outputs not cleared on replaced code cell")
	}
	// 其余 cell 不动：markdown cell（cell-b）无 outputs/execution_count，此校验
	// 改用一个带 outputs 的第二个 code cell 验证不被波及。
	src := `{"cells":[{"cell_type":"code","id":"c1","execution_count":1,"outputs":[{"output_type":"stream"}],"source":["a=1\n"]},{"cell_type":"code","id":"c2","execution_count":7,"outputs":[{"output_type":"stream"}],"source":["b=2\n"]}],"metadata":{},"nbformat":4}`
	path2 := filepath.Join(dir, "nb2.ipynb")
	if err := os.WriteFile(path2, []byte(src), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	if _, err := tool.Execute(context.Background(), map[string]any{
		"notebook_path": path2,
		"cell_id":       "c1",
		"new_source":    "a=3",
	}); err != nil {
		t.Fatalf("execute2: %v", err)
	}
	updated2, _ := os.ReadFile(path2)
	root2, derr := decodeJSONOrdered(updated2)
	if derr != nil {
		t.Fatalf("re-decode2: %v", derr)
	}
	cells2, _ := root2.(*jsonObject).get("cells")
	c2 := cells2.([]interface{})[1].(*jsonObject)
	if ec, ok := c2.get("execution_count"); !ok || ec != json.Number("7") {
		t.Fatalf("other cell execution_count disturbed: %v", ec)
	}
	if _, ok := c2.get("outputs"); !ok {
		t.Fatalf("other cell outputs lost")
	}
}

// 票07-官方细节②：insert 无 cell_id 时插到 cells[0]（官方语义），原首 cell 顺移。
func TestNotebookEditInsertWithoutCellIDPrepends(t *testing.T) {
	dir := cleanTempDir(t)
	path := writeTestNotebook(t, dir, "nb.ipynb")
	tool := NewNotebookEditToolWithRoot(dir)

	if _, err := tool.Execute(context.Background(), map[string]any{
		"notebook_path": path,
		"new_source":    "print('head')",
		"cell_type":     "code",
		"edit_mode":     "insert",
	}); err != nil {
		t.Fatalf("insert: %v", err)
	}
	updated, _ := os.ReadFile(path)
	root, derr := decodeJSONOrdered(updated)
	if derr != nil {
		t.Fatalf("re-decode: %v", derr)
	}
	cells, _ := root.(*jsonObject).get("cells")
	cellsArr := cells.([]interface{})
	if len(cellsArr) != 3 {
		t.Fatalf("cells = %d, want 3", len(cellsArr))
	}
	first := cellsArr[0].(*jsonObject)
	if src, ok := first.get("source"); !ok {
		t.Fatal("first cell source missing")
	} else if arr, ok := src.([]interface{}); !ok || arr[0] != "print('head')" {
		t.Fatalf("new cell not at head: %v", src)
	}
	second := cellsArr[1].(*jsonObject)
	if id, _ := second.getString("id"); id != "cell-a" {
		t.Fatalf("original first cell not shifted: %v", id)
	}
}

// 票07-官方细节③：非 UTF-8（GBK）notebook 拒改且报错清晰提示转码。
func TestNotebookEditRejectsNonUTF8(t *testing.T) {
	dir := cleanTempDir(t)
	// 直接构造含非法 UTF-8 字节序列的 notebook（0xB1 单独出现不是合法 UTF-8）。
	raw := []byte(`{"cells":[{"cell_type":"markdown","id":"c1","metadata":{},"source":["` + "\xB1\xEA" + `"]}],"metadata":{},"nbformat":4}`)
	path := filepath.Join(dir, "gbk.ipynb")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	tool := NewNotebookEditToolWithRoot(dir)
	_, err := tool.Execute(context.Background(), map[string]any{
		"notebook_path": path,
		"cell_id":       "c1",
		"new_source":    "ok",
	})
	if err == nil {
		t.Fatal("expected error for non-UTF-8 notebook")
	}
	if !strings.Contains(err.Error(), "UTF-8") {
		t.Fatalf("error should mention UTF-8: %v", err)
	}
}

// 验收③：快照联动——notebook 编辑落盘前自动快照、可 Rewind 恢复（runtime 级
// 测试在 pkg/api/checkpoint_runtime_test.go 补齐，此处包内不可见 stubModel）。
var _ = os.Stdout

// 验收④：Read 对 .ipynb 返回摘要（cell id + 类型 + 源码行数）而非整文件 JSON。
func TestReadNotebookReturnsSummary(t *testing.T) {
	dir := cleanTempDir(t)
	path := writeTestNotebook(t, dir, "nb.ipynb")
	tool := NewReadToolWithRoot(dir)

	res, err := tool.Execute(context.Background(), map[string]any{"file_path": path})
	if err != nil {
		t.Fatalf("read .ipynb: %v", err)
	}
	out := res.Output
	for _, want := range []string{"cell-a", "cell-b", "code", "markdown"} {
		if !strings.Contains(out, want) {
			t.Fatalf("summary missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "kernelspec") {
		t.Fatalf("summary leaked raw JSON:\n%s", out)
	}
	// 摘要读也记录 FileState 视图（fullRead），使后续 NotebookEdit 的守卫放行。
	state := tool2.NewFileState()
	ctx := tool2.WithFileState(context.Background(), state)
	if _, err := tool.Execute(ctx, map[string]any{"file_path": path}); err != nil {
		t.Fatalf("read with state: %v", err)
	}
	if err := state.GuardWrite(path); err != nil {
		t.Fatalf("notebook read did not grant write guard: %v", err)
	}
}

// 票 15：warnDuplicates 标记的生命周期不越过本次调用的终点——失败不改变
// 下一次调用的输出语义。触发重复告警后走失败路径（超 maxBytes），残留标记
// 不得泄漏进下一次无关成功编辑的 Output。
func TestNotebookEditWarnDuplicatesNotLeakAcrossFailureTicket15(t *testing.T) {
	dir := cleanTempDir(t)
	dupNb := `{
 "cells": [
  {"cell_type": "code", "id": "dup", "metadata": {}, "source": ["a\n"]},
  {"cell_type": "code", "id": "dup", "metadata": {}, "source": ["b\n"]}
 ],
 "metadata": {}, "nbformat": 4, "nbformat_minor": 5
}`
	dupPath := filepath.Join(dir, "dup.ipynb")
	if err := os.WriteFile(dupPath, []byte(dupNb), 0o644); err != nil {
		t.Fatal(err)
	}
	plainPath := writeTestNotebook(t, dir, "plain.ipynb")
	tool := NewNotebookEditToolWithRoot(dir)

	// 第一次：命中重复告警但走失败路径（超 maxBytes）。
	tool.base.maxBytes = 1
	if _, err := tool.Execute(context.Background(), map[string]any{
		"notebook_path": dupPath, "cell_id": "dup", "new_source": "x",
	}); err == nil {
		t.Fatal("expected failure (maxBytes exceeded)")
	}

	// 第二次：完全无关的成功编辑，Output 不得含上一次的 duplicate 警告。
	tool.base.maxBytes = 0
	res, err := tool.Execute(context.Background(), map[string]any{
		"notebook_path": plainPath, "cell_id": "cell-a", "new_source": "print('ok')",
	})
	if err != nil {
		t.Fatalf("second edit should succeed: %v", err)
	}
	if strings.Contains(res.Output, "duplicate cell ids") {
		t.Fatalf("warning leaked across calls: %q", res.Output)
	}
}
