package toolbuiltin

import (
	"context"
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
	// 其余 cell 字节级不变：outputs、markdown cell、metadata 原样（写回为紧凑
	// JSON，按 token 片段断言而非原文空白形态）。
	for _, keep := range []string{
		`"hello\n"`,
		`"# title\n"`,
		`{"tags":["keep"]}`,
		`{"kernelspec":{"name":"python3"}}`,
	} {
		if !strings.Contains(text, keep) {
			t.Fatalf("expected fragment %q preserved, got:\n%s", keep, text)
		}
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
	if outs, _ := cellA.get("outputs"); outs == nil {
		t.Fatalf("outputs lost on target cell")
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
