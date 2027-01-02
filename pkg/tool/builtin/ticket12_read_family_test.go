package toolbuiltin

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// #7：glob 截断丢最新——>maxResults 命中时必须保留最新 maxResults 条
//（官方「最近修改优先」），升序取前 N 条会把最新文件截丢。
func TestGlobToolTruncationKeepsNewest(t *testing.T) {
	dir := cleanTempDir(t)
	for i := 0; i < 120; i++ {
		name := fmt.Sprintf("f%03d.txt", i)
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
		mtime := time.Now().Add(-time.Hour).Add(time.Duration(i) * time.Minute)
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatalf("chtimes: %v", err)
		}
	}
	tool := NewGlobToolWithRoot(dir)
	res, err := tool.Execute(context.Background(), map[string]any{"pattern": "*.txt"})
	if err != nil {
		t.Fatalf("glob execute failed: %v", err)
	}
	data := res.Data.(map[string]any)
	if data["truncated"] != true {
		t.Fatalf("expected truncation for 120 matches")
	}
	matches := data["matches"].([]string)
	if len(matches) != 100 {
		t.Fatalf("expected 100 matches, got %d", len(matches))
	}
	// 最新文件是 f119（mtime 递增到最新），截断后必须仍在结果里。
	// 降序排列（最新在前）时 f119 在头部。
	if matches[0] != "f119.txt" {
		t.Fatalf("newest file should sort first after fix, got first=%s", matches[0])
	}
	// 最旧的 f000 必须被截掉。
	for _, m := range matches {
		if m == "f000.txt" {
			t.Fatalf("oldest file f000.txt should be truncated away")
		}
	}
}

// #8：readNotebook 无上限——>256KB notebook 必须报错，与矩阵 A-19 声明一致。
func TestReadNotebookOversizeRejected(t *testing.T) {
	dir := cleanTempDir(t)
	big := filepath.Join(dir, "big.ipynb")
	cell := `{"cell_type":"code","source":["x=1"],"metadata":{},"id":"c1","outputs":[]}`
	payload := `{"cells":[` + cell + `],"metadata":{},"nbformat":4,"nbformat_minor":5}`
	// 填充 metadata 到 >256KB。
	pad := strings.Repeat("a", 300*1024)
	bigJSON := `{"cells":[],"metadata":{"pad":"` + pad + `"},"nbformat":4}`
	_ = payload
	if err := os.WriteFile(big, []byte(bigJSON), 0o600); err != nil {
		t.Fatalf("write big notebook: %v", err)
	}
	if fi, err := os.Stat(big); err != nil || fi.Size() <= 256*1024 {
		t.Fatalf("fixture must exceed 256KB, got %v %v", fi, err)
	}

	tool := NewReadToolWithRoot(dir)
	_, err := tool.Execute(context.Background(), map[string]any{"file_path": big})
	if err == nil {
		t.Fatalf("expected oversize notebook to be rejected")
	}
	if !strings.Contains(err.Error(), "256") && !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("error should mention size limit, got: %v", err)
	}

	// <256KB 正常。
	small := filepath.Join(dir, "small.ipynb")
	smallJSON := `{"cells":[{"cell_type":"code","source":["x=1"],"metadata":{},"id":"c1","outputs":[]}],"metadata":{},"nbformat":4,"nbformat_minor":5}`
	if err := os.WriteFile(small, []byte(smallJSON), 0o600); err != nil {
		t.Fatalf("write small notebook: %v", err)
	}
	res, err := tool.Execute(context.Background(), map[string]any{"file_path": small})
	if err != nil {
		t.Fatalf("small notebook should read fine: %v", err)
	}
	if !strings.Contains(res.Output, "Notebook") {
		t.Fatalf("unexpected notebook output: %s", res.Output)
	}
}

// #30：postProcessRead 剥 UTF-8 BOM（仅文件开头 EF BB BF）。
func TestPostProcessReadStripsBOM(t *testing.T) {
	fs := newFileSandbox("")
	// 带 BOM。
	bomContent := append([]byte{0xEF, 0xBB, 0xBF}, []byte("hello")...)
	out, err := fs.postProcessRead("bom.txt", bomContent)
	if err != nil {
		t.Fatalf("bom read failed: %v", err)
	}
	if strings.HasPrefix(out, "\uFEFF") || strings.HasPrefix(out, "\xEF") {
		t.Fatalf("BOM not stripped: %q", out)
	}
	if out != "hello" {
		t.Fatalf("unexpected content: %q", out)
	}
	// 无 BOM 不变。
	out2, err := fs.postProcessRead("plain.txt", []byte("plain"))
	if err != nil {
		t.Fatalf("plain read failed: %v", err)
	}
	if out2 != "plain" {
		t.Fatalf("unexpected plain content: %q", out2)
	}
	// BOM 只在文件开头剥，中段不误伤。
	out3, err := fs.postProcessRead("mid.txt", []byte("a\xEF\xBB\xBFb"))
	if err != nil {
		t.Fatalf("mid read failed: %v", err)
	}
	if out3 != "a\xEF\xBB\xBFb" {
		t.Fatalf("mid bytes should be untouched: %q", out3)
	}
}

// #31：edit 对 FF FE / FE FF BOM（UTF-16）文件给专门文案错误。
func TestEditRejectsUTF16WithSpecificMessage(t *testing.T) {
	dir := cleanTempDir(t)
	le := filepath.Join(dir, "utf16le.txt")
	if err := os.WriteFile(le, append([]byte{0xFF, 0xFE}, []byte("h\x00i\x00")...), 0o600); err != nil {
		t.Fatalf("write utf16le: %v", err)
	}
	tool := NewEditToolWithRoot(dir)
	_, err := tool.Execute(context.Background(), map[string]any{
		"file_path":  le,
		"old_string": "hi",
		"new_string": "yo",
	})
	if err == nil {
		t.Fatalf("expected UTF-16 rejection")
	}
	if !strings.Contains(err.Error(), "UTF-16") {
		t.Fatalf("expected UTF-16 specific message, got: %v", err)
	}

	be := filepath.Join(dir, "utf16be.txt")
	if err := os.WriteFile(be, append([]byte{0xFE, 0xFF}, []byte("\x00h\x00i")...), 0o600); err != nil {
		t.Fatalf("write utf16be: %v", err)
	}
	_, err = tool.Execute(context.Background(), map[string]any{
		"file_path":  be,
		"old_string": "hi",
		"new_string": "yo",
	})
	if err == nil || !strings.Contains(err.Error(), "UTF-16") {
		t.Fatalf("expected UTF-16 specific message for BE, got: %v", err)
	}
}
