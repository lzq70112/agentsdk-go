package toolbuiltin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 票 05 子项 4：官方显式二进制扩展名/魔数黑名单（与既有内容探测取并集，
// 宁严）——扩展名直拒；文本文件不误伤。
func TestBinaryDenylist(t *testing.T) {
	dir := t.TempDir()

	// 扩展名命中黑名单：Read 直拒，与内容无关（宁严）。.png 等图片直读
	// 扩展名与 .pdf 不入黑名单（走 read 多模态/PDF 分支，票 04 特性）。
	if err := os.WriteFile(filepath.Join(dir, "x.zip"), []byte("not really zip"), 0o644); err != nil {
		t.Fatal(err)
	}
	rt := NewReadToolWithRoot(dir)
	_, err := rt.Execute(context.Background(), map[string]interface{}{"file_path": "x.zip"})
	if err == nil || !strings.Contains(err.Error(), "binary") {
		t.Fatalf("expected denylist rejection for .zip, got %v", err)
	}
	for _, name := range []string{"y.zip", "z.exe", "w.so"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("text content"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := rt.Execute(context.Background(), map[string]interface{}{"file_path": name})
		if err == nil || !strings.Contains(err.Error(), "binary") {
			t.Fatalf("expected denylist rejection for %s, got %v", name, err)
		}
	}

	// 文本文件不误伤。
	if err := os.WriteFile(filepath.Join(dir, "ok.txt"), []byte("plain text"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := rt.Execute(context.Background(), map[string]interface{}{"file_path": "ok.txt"})
	if err != nil || res == nil || !res.Success {
		t.Fatalf("plain text should not be rejected: res=%v err=%v", res, err)
	}
}
