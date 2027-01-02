package toolbuiltin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 票 T18/#29：grep 超 4MiB 文件只搜前缀，结果正文须含内联 skipped 提示
//（不只依赖 data.size_capped_files），data 计数正确。
func TestGrepSizeCappedInlineNote(t *testing.T) {
	dir := t.TempDir()
	big := filepath.Join(dir, "big.txt")
	// >4MiB 的文本文件，目标串放在前缀内确保有命中。
	body := strings.Repeat("needle\n", 10) + strings.Repeat(strings.Repeat("filler", 100)+"\n", 70000)
	if err := os.WriteFile(big, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(big); err != nil || fi.Size() <= grepFileReadCap {
		t.Fatalf("test file must exceed 4MiB cap, got %v err=%v", fi.Size(), err)
	}
	g := NewGrepToolWithRoot(dir)
	res, err := g.Execute(context.Background(), map[string]interface{}{
		"pattern": "needle", "path": big,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Output, "1 file(s) skipped (too large, searched first") {
		t.Fatalf("output should contain inline size-capped note, got: %s", res.Output)
	}
	data, _ := res.Data.(map[string]interface{})
	if n, ok := data["size_capped_files"].(int); !ok || n != 1 {
		t.Fatalf("data.size_capped_files should be 1, got %v", data["size_capped_files"])
	}
	// 常规文件不出现提示。
	small := filepath.Join(dir, "small.txt")
	if err := os.WriteFile(small, []byte("needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res2, err := g.Execute(context.Background(), map[string]interface{}{
		"pattern": "needle", "path": small,
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res2.Output, "skipped (too large") {
		t.Fatalf("small file should not trigger note, got: %s", res2.Output)
	}
}
