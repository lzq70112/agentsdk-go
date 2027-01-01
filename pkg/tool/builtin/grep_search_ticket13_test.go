package toolbuiltin

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// 票 13 GA-S3-04：目录搜索中单个文件读失败（无权限等）此前让整个 WalkDir
// 直接终止（walkErr 上抛 → 整次搜索报错），一个坏文件毁掉全部结果。修后：
// 非根文件的读错误记 skip 计数继续走完目录，结果里透出 skipped 计数。
// （Windows 上 chmod 0000 不拦读，POSIX-only。）
func TestGrepDirectorySearchSkipsUnreadableFile(t *testing.T) {
	skipIfWindows(t)
	dir := cleanTempDir(t)
	if err := os.WriteFile(filepath.Join(dir, "good.txt"), []byte("needle-here"), 0o600); err != nil {
		t.Fatalf("write good: %v", err)
	}
	blocked := filepath.Join(dir, "blocked.txt")
	if err := os.WriteFile(blocked, []byte("needle-here"), 0o600); err != nil {
		t.Fatalf("write blocked: %v", err)
	}
	if err := os.Chmod(blocked, 0o000); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(blocked, 0o600) })

	tool := NewGrepToolWithRoot(dir)
	res, err := tool.Execute(context.Background(), map[string]any{
		"pattern": "needle",
		"path":    dir,
	})
	if err != nil {
		t.Fatalf("one unreadable file must not fail the whole search: %v", err)
	}
	if !res.Success {
		t.Fatalf("search should succeed with skip, got %+v", res)
	}
	data := res.Data.(map[string]any)
	if !strings.Contains(res.Output, "good.txt") {
		t.Fatalf("good.txt match missing from output: %q", res.Output)
	}
	if skipped, ok := data["skipped_files"].(int); !ok || skipped < 1 {
		t.Fatalf("expected skipped_files >= 1, got %#v", data["skipped_files"])
	}
}

// 票 13 GA-S3-05：深度超限剪枝是静默的（SkipDir 不带任何标记），模型拿到
// "无结果"会以为目录里真的没有，去别处乱找。修后：发生过深度剪枝时结果
// 透出 depth_truncated（true），模型才知道结果不完整。
func TestGrepDepthPruneSurfacesTruncation(t *testing.T) {
	dir := t.TempDir()
	nested := filepath.Join(dir, "l1", "l2")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "top.txt"), []byte("hit"), 0o600); err != nil {
		t.Fatalf("write top: %v", err)
	}
	if err := os.WriteFile(filepath.Join(nested, "deep.txt"), []byte("hit"), 0o600); err != nil {
		t.Fatalf("write deep: %v", err)
	}
	tool := NewGrepToolWithRoot(dir)
	tool.maxDepth = 1
	res, err := tool.Execute(context.Background(), map[string]any{"pattern": "hit", "path": dir})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	data := res.Data.(map[string]any)
	if ms, ok := data["files"].([]string); !ok || len(ms) != 1 || ms[0] != "top.txt" {
		t.Fatalf("expected only top-level match, got %#v", data["files"])
	}
	if dt, ok := data["depth_truncated"].(bool); !ok || !dt {
		t.Fatalf("depth prune happened but was not surfaced, data=%#v", data)
	}
}

// 票 13 GA-S3-03：大文本文件限幅 + 二进制文件不进内存管道。10MB 级 NUL 文件
// 必须在读取前被嗅探跳过（skip 计数），不发生 ReadFile 全量进内存；大文本
// 只读限幅前缀。
func TestGrepSearchFileCapsSizeAndSkipsBinary(t *testing.T) {
	dir := t.TempDir()
	tool := NewGrepToolWithRoot(dir)

	// 二进制（NUL 嗅探命中）：不进 grep 内存管道，跳过不报错。
	bin := filepath.Join(dir, "blob.bin")
	if err := os.WriteFile(bin, append([]byte("needle\x00"), make([]byte, 64)...), 0o600); err != nil {
		t.Fatalf("write bin: %v", err)
	}
	var matches []GrepMatch
	opts := grepSearchOptions{}
	_, _, err := tool.searchFile(context.Background(), bin, regexp.MustCompile("needle"), opts, &matches)
	if err != nil {
		t.Fatalf("binary file must be skipped, not error: %v", err)
	}
	if len(matches) != 0 {
		t.Fatalf("binary file must yield no matches, got %d matches", len(matches))
	}
	var capped bool
	big := filepath.Join(dir, "big.log")
	var bld strings.Builder
	bld.WriteString("needle at start\n")
	for len(bld.String()) < grepFileReadCap+(1<<20) {
		bld.WriteString(strings.Repeat("x", 4096))
		bld.WriteByte('\n')
	}
	if err := os.WriteFile(big, []byte(bld.String()), 0o600); err != nil {
		t.Fatalf("write big: %v", err)
	}
	matches = nil
	_, capped, err = tool.searchFile(context.Background(), big, regexp.MustCompile("needle"), opts, &matches)
	if err != nil {
		t.Fatalf("oversize text must be capped not failed: %v", err)
	}
	if len(matches) != 1 || matches[0].Line != 1 {
		t.Fatalf("expected first-line match from capped prefix, got %#v capped=%v", matches, capped)
	}
	if !capped {
		t.Fatalf("oversize text must be reported as size-capped (size=%d cap=%d)", bld.Len(), grepFileReadCap)
	}
}
