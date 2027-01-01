package toolbuiltin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 验收（票 05）：模型按旧描述写环视/反向引用时，应得到含「不支持，改用 …」
// 提示的编译错误，而不是裸 regexp 错误——意图是让模型立刻知道 RE2 语义边界。
func TestGrepExecuteUnsupportedRegexHint(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tool := NewGrepToolWithRoot(dir)
	cases := map[string]string{
		`foo(?=bar)`: `(?=`,
		`(?<=foo)bar`: `(?<=`,
		`(a)\1`:      `\1`,
	}
	for pattern, want := range cases {
		_, err := tool.Execute(context.Background(), map[string]any{"pattern": pattern, "path": dir})
		if err == nil {
			t.Errorf("pattern %q: expected error", pattern)
			continue
		}
		if !strings.Contains(err.Error(), "不支持") || !strings.Contains(err.Error(), "RE2") || !strings.Contains(err.Error(), want) {
			t.Errorf("pattern %q: error %q missing RE2 unsupported hint", pattern, err.Error())
		}
	}
}
