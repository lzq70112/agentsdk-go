package checkpoint

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 票 T27/#75：isBinary 不再只看前 8KB——文本头部无 NUL 但中部（第 100KB）
// 有 NUL 的文件必须判二进制（采样覆盖前 1MiB 或全文件较小者）。
func TestIsBinaryDetectsNulBeyondFirst8KB(t *testing.T) {
	data := make([]byte, 100*1024+1)
	for i := range data {
		data[i] = 'A'
	}
	data[100*1024] = 0x00
	if !isBinary(data) {
		t.Fatal("第 100KB 处含 NUL 的文件应判二进制（原实现只扫前 8KB 会漏判）")
	}
	// 纯文本（无 NUL、合法 UTF-8）不误判。
	text := bytes.Repeat([]byte("hello 你好\n"), 20*1024)
	if isBinary(text) {
		t.Fatal("纯文本不应误判为二进制")
	}
}

// 票 T27/#75：目录型传入路径不再静默 skipped——Create 结果中必须留有明确
// 提示（Skipped 标注 dir:），rewind 侧消费方据此可见「目录未回滚」。
func TestCreateMarksDirectoryPathNotSilent(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManagerWithWorkdir(dir, dir)
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(target, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	snap, err := mgr.Create("s1", []string{target, sub}, "turn-1")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	found := false
	for _, s := range snap.Skipped {
		if strings.Contains(s, sub) && strings.Contains(strings.ToLower(s), "dir") {
			found = true
		}
	}
	if !found {
		t.Fatalf("目录路径应带 dir 标注进 Skipped（不得静默）: %v", snap.Skipped)
	}
}
