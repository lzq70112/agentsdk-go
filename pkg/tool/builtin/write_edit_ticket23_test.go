package toolbuiltin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// T23 #66：覆盖已有非 UTF-8 文件时结果附警告（不阻断写入）。
func TestWriteOverwriteNonUTF8Warns(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gbk.txt")
	if err := os.WriteFile(path, []byte{0xC4, 0xE3, 0xBA, 0xC3}, 0o644); err != nil {
		t.Fatal(err)
	}
	w := NewWriteToolWithRoot(dir)
	res, err := w.Execute(context.Background(), map[string]interface{}{
		"file_path": path,
		"content":   "hello",
	})
	if err != nil {
		t.Fatalf("write should not be blocked: %v", err)
	}
	if !strings.Contains(res.Output, "UTF-8") {
		t.Fatalf("expected non-UTF-8 warning in output: %s", res.Output)
	}
}

// T23 #66：Write 路径不受 1MiB maxBytes 限制（官方 Write 无此限；读路径上限保留）。
func TestWriteExceeds1MiBSucceeds(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "big.txt")
	content := strings.Repeat("a", 1<<20+1024)
	w := NewWriteToolWithRoot(dir)
	if _, err := w.Execute(context.Background(), map[string]interface{}{
		"file_path": path,
		"content":   content,
	}); err != nil {
		t.Fatalf("write >1MiB should succeed: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Size() != int64(len(content)) {
		t.Fatalf("size mismatch: %v %v", info, err)
	}
}

// T23 #67：混合换行文件 edit 后，未被替换行保持原换行字节（逐行精确匹配）。
func TestEditMixedLineEndingsPreserved(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mixed.txt")
	// 行1 CRLF，行2 LF，行3 CRLF。
	original := "line1\r\nline2\nline3\r\n"
	if err := os.WriteFile(path, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	e := NewEditToolWithRoot(dir)
	if _, err := e.Execute(context.Background(), map[string]interface{}{
		"file_path":  path,
		"old_string": "line2",
		"new_string": "replaced",
	}); err != nil {
		t.Fatalf("edit failed: %v", err)
	}
	got, _ := os.ReadFile(path)
	want := "line1\r\nreplaced\nline3\r\n"
	if string(got) != want {
		t.Fatalf("mixed line endings not preserved:\n got %q\nwant %q", got, want)
	}
}

// T23 #68：.xlsx 命中二进制黑名单。
func TestBinaryDenylistXlsx(t *testing.T) {
	for _, ext := range []string{".xlsx", ".docx", ".pptx"} {
		if !isBinaryExtension("a" + ext) {
			t.Fatalf("%s not in denylist", ext)
		}
	}
}
