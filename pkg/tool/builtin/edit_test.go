package toolbuiltin

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

func TestEditToolSingleReplacement(t *testing.T) {
	skipIfWindows(t)
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "sample.txt")
	if err := os.WriteFile(path, []byte("first\nsecond\n"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	tool := NewEditToolWithRoot(dir)

	res, err := tool.Execute(context.Background(), map[string]any{
		"file_path":  path,
		"old_string": "second",
		"new_string": "SECOND",
	})
	if err != nil {
		t.Fatalf("edit execute failed: %v", err)
	}
	data := res.Data.(map[string]any)
	if data["replaced"].(int) != 1 || data["matches"].(int) != 1 {
		t.Fatalf("unexpected replacement counts: %#v", data)
	}
	updated, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back file: %v", err)
	}
	if !strings.Contains(string(updated), "SECOND") {
		t.Fatalf("edit did not apply: %q", string(updated))
	}
}

func TestEditToolReplaceAll(t *testing.T) {
	skipIfWindows(t)
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "multi.txt")
	if err := os.WriteFile(path, []byte("foo bar foo baz"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	tool := NewEditToolWithRoot(dir)

	res, err := tool.Execute(context.Background(), map[string]any{
		"file_path":   path,
		"old_string":  "foo",
		"new_string":  "FOO",
		"replace_all": "true",
	})
	if err != nil {
		t.Fatalf("replace_all edit failed: %v", err)
	}
	data := res.Data.(map[string]any)
	if data["replaced"].(int) != 2 || !data["replace_all"].(bool) {
		t.Fatalf("unexpected replace_all metadata: %#v", data)
	}
	content, _ := os.ReadFile(path)
	if strings.Count(string(content), "FOO") != 2 {
		t.Fatalf("expected two replacements, got %q", string(content))
	}
}

func TestEditToolValidationErrors(t *testing.T) {
	skipIfWindows(t)
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "data.txt")
	if err := os.WriteFile(path, []byte("hello world"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	tool := NewEditToolWithRoot(dir)

	testCases := []struct {
		name    string
		params  map[string]any
		message string
	}{
		{"nil params", nil, "params"},
		{"missing file", map[string]any{"old_string": "a", "new_string": "b"}, "file_path"},
		{"missing old", map[string]any{"file_path": path, "new_string": "b"}, "old_string"},
		{"missing new", map[string]any{"file_path": path, "old_string": "a"}, "new_string"},
		{"empty old", map[string]any{"file_path": path, "old_string": "", "new_string": "x"}, "old_string"},
		{"same strings", map[string]any{"file_path": path, "old_string": "x", "new_string": "x"}, "new_string"},
		{"replace_all type", map[string]any{"file_path": path, "old_string": "x", "new_string": "y", "replace_all": []int{1}}, "replace_all"},
		{"directory path", map[string]any{"file_path": dir, "old_string": "a", "new_string": "b"}, "directory"},
		{"stat error", map[string]any{"file_path": filepath.Join(dir, "missing.txt"), "old_string": "a", "new_string": "b"}, "stat file"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tool.Execute(context.Background(), tc.params)
			if err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("expected error containing %q, got %v", tc.message, err)
			}
		})
	}
}

func TestEditToolRejectsBinaryFiles(t *testing.T) {
	skipIfWindows(t)
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "binary.bin")
	if err := os.WriteFile(path, []byte{0x00, 0x01, 0x02}, 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	tool := NewEditToolWithRoot(dir)

	_, err := tool.Execute(context.Background(), map[string]any{
		"file_path":  path,
		"old_string": "a",
		"new_string": "b",
	})
	if err == nil || !strings.Contains(err.Error(), "binary file") {
		t.Fatalf("expected binary file error, got %v", err)
	}
}

func TestEditToolAtomicWritePreservesMode(t *testing.T) {
	skipIfWindows(t)
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "readonly.txt")
	if err := os.WriteFile(path, []byte("hello world"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	if err := os.Chmod(path, 0o400); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })

	tool := NewEditToolWithRoot(dir)
	// 原子写走 temp+rename：目录可写即可替换只读文件（POSIX rename 语义），
	// 关键约束是替换后权限保持不变、崩溃不留半截文件。
	if _, err := tool.Execute(context.Background(), map[string]any{
		"file_path":  path,
		"old_string": "hello",
		"new_string": "HELLO",
	}); err != nil {
		t.Fatalf("atomic edit of read-only file should succeed: %v", err)
	}
	updated, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back file: %v", err)
	}
	if string(updated) != "HELLO world" {
		t.Fatalf("edit not applied: %q", string(updated))
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat file: %v", err)
	}
	if info.Mode().Perm() != 0o400 {
		t.Fatalf("mode not preserved: %v", info.Mode())
	}
}

func TestEditToolUniquenessAndSizeChecks(t *testing.T) {
	skipIfWindows(t)
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "multi.txt")
	if err := os.WriteFile(path, []byte("foo foo bar"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	tool := NewEditToolWithRoot(dir)

	if _, err := tool.Execute(context.Background(), map[string]any{
		"file_path":  path,
		"old_string": "foo",
		"new_string": "bar",
	}); err == nil || !strings.Contains(err.Error(), "unique") {
		t.Fatalf("expected unique constraint error, got %v", err)
	}

	if _, err := tool.Execute(context.Background(), map[string]any{
		"file_path":  path,
		"old_string": "missing",
		"new_string": "bar",
	}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected not found error, got %v", err)
	}

	tool.base.maxBytes = 1
	if _, err := tool.Execute(context.Background(), map[string]any{
		"file_path":   path,
		"old_string":  "bar",
		"new_string":  "xxxx",
		"replace_all": true,
	}); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected size limit error, got %v", err)
	}
}

func TestEditToolSandboxAndContext(t *testing.T) {
	skipIfWindows(t)
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "note.txt")
	if err := os.WriteFile(path, []byte("a\nb"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	tool := NewEditToolWithRoot(dir)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := tool.Execute(ctx, map[string]any{"file_path": path, "old_string": "a", "new_string": "b"}); err == nil {
		t.Fatalf("expected context cancellation error")
	}

	if _, err := tool.Execute(context.Background(), map[string]any{"file_path": filepath.Join(dir, "..", "escape.txt"), "old_string": "a", "new_string": "b"}); err == nil || !strings.Contains(err.Error(), "sandbox") {
		t.Fatalf("expected sandbox error, got %v", err)
	}

	if _, err := tool.Execute(context.Background(), map[string]any{"file_path": path, "old_string": "a", "new_string": "b", "replace_all": true}); err != nil {
		t.Fatalf("expected valid replace_all bool: %v", err)
	}

	if _, err := tool.Execute(nil, map[string]any{"file_path": path, "old_string": "a", "new_string": "b"}); err == nil {
		t.Fatalf("expected nil context error")
	}

	var uninitialised EditTool
	if _, err := uninitialised.Execute(context.Background(), map[string]any{"file_path": path, "old_string": "a", "new_string": "b"}); err == nil {
		t.Fatalf("expected not initialised error")
	}
}

func TestEditToolMetadataAndBoolParser(t *testing.T) {
	tool := NewEditTool()
	if tool.Name() != "edit" {
		t.Fatalf("unexpected tool name %q", tool.Name())
	}
	if tool.Description() == "" || tool.Schema() == nil {
		t.Fatalf("metadata missing")
	}

	cases := []struct {
		name    string
		value   interface{}
		want    bool
		wantErr bool
	}{
		{"bool true", true, true, false},
		{"bool false", false, false, false},
		{"string yes", "YES", true, false},
		{"string no", "n", false, false},
		{"string invalid", "maybe", false, true},
		{"empty string", " ", false, true},
		{"int", int(1), true, false},
		{"uint zero", uint(0), false, false},
		{"int32", int32(-1), true, false},
		{"int64", int64(0), false, false},
		{"uint32", uint32(5), true, false},
		{"uint64", uint64(0), false, false},
		{"unsupported type", []byte("true"), false, true},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			got, err := coerceBool(tc.value)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q", tc.name)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("expected %v got %v", tc.want, got)
			}
		})
	}
}

func TestEditToolHelperErrors(t *testing.T) {
	tool := NewEditTool()
	if _, err := tool.parseRequiredString(nil, "foo"); err == nil {
		t.Fatalf("expected error for nil params")
	}
	if _, err := tool.parseRequiredString(map[string]any{"foo": 123}, "foo"); err == nil {
		t.Fatalf("expected error for non-string value")
	}
	if val, err := tool.parseReplaceAll(nil); err != nil || val {
		t.Fatalf("nil params should default to false, got %v err %v", val, err)
	}
	if _, err := tool.parseReplaceAll(map[string]any{"replace_all": []int{1}}); err == nil {
		t.Fatalf("expected type error for replace_all helper")
	}
}

func TestEditToolRequiresReadBeforeEdit(t *testing.T) {
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "note.txt")
	if err := os.WriteFile(path, []byte("hello world"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	ed := NewEditToolWithRoot(dir)
	ctx := tool.WithFileState(context.Background(), tool.NewFileState())

	// 未读过就编辑：拒绝——先读后写前置，防止模型盲改文件。
	_, err := ed.Execute(ctx, map[string]any{"file_path": path, "old_string": "hello", "new_string": "HELLO"})
	if err == nil || !strings.Contains(err.Error(), "has not been read yet") {
		t.Fatalf("expected not-read error, got %v", err)
	}
}

func TestEditToolRejectsPartialRead(t *testing.T) {
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "big.txt")
	if err := os.WriteFile(path, []byte("line1\nline2\nline3\n"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	ed := NewEditToolWithRoot(dir)
	state := tool.NewFileState()
	ctx := tool.WithFileState(context.Background(), state)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	// 票 03 区间语义：只读了前 1 行（部分读视图），编辑已读区间外（行 2）的
	// 命中被拒——错误提示命中行号与已读区间列表，而非一刀切的 "partially
	// read"（「部分读永不能 edit」演进为「已读区间内可 edit」）。
	state.ObserveRead(path, tool.FingerprintFromFileInfo(info), false, 1, 1, 1, 1, 4)
	_, err = ed.Execute(ctx, map[string]any{"file_path": path, "old_string": "line2", "new_string": "LINE2"})
	if err == nil || !strings.Contains(err.Error(), "editing line 2") ||
		!strings.Contains(err.Error(), "read ranges are 1-1") {
		t.Fatalf("expected range-guard error, got %v", err)
	}
	// 已读区间内（行 1）的编辑放行。
	if _, err := ed.Execute(ctx, map[string]any{"file_path": path, "old_string": "line1", "new_string": "LINE1"}); err != nil {
		t.Fatalf("edit inside read range must pass: %v", err)
	}
}

func TestEditToolRejectsStaleFile(t *testing.T) {
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "stale.txt")
	if err := os.WriteFile(path, []byte("original content"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	ed := NewEditToolWithRoot(dir)
	state := tool.NewFileState()
	ctx := tool.WithFileState(context.Background(), state)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	state.CommitWrite(path, tool.FingerprintFromFileInfo(info), 1)

	// 读之后文件被外部（用户/linter）改动：拒绝编辑，防止基于过期内容覆盖他人修改。
	if err := os.WriteFile(path, []byte("externally modified content"), 0o600); err != nil {
		t.Fatalf("external write: %v", err)
	}
	_, err = ed.Execute(ctx, map[string]any{"file_path": path, "old_string": "content", "new_string": "CONTENT"})
	if err == nil || !strings.Contains(err.Error(), "modified since read") {
		t.Fatalf("expected stale-file error, got %v", err)
	}
}

func TestEditToolFreshAfterEdit(t *testing.T) {
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "fresh.txt")
	if err := os.WriteFile(path, []byte("a\nb\nc\n"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	ed := NewEditToolWithRoot(dir)
	state := tool.NewFileState()
	ctx := tool.WithFileState(context.Background(), state)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	state.CommitWrite(path, tool.FingerprintFromFileInfo(info), 3)

	if _, err := ed.Execute(ctx, map[string]any{"file_path": path, "old_string": "a", "new_string": "A"}); err != nil {
		t.Fatalf("first edit failed: %v", err)
	}
	// edit 成功后指纹已更新：连续编辑无需重读（freshness 语义）。
	if _, err := ed.Execute(ctx, map[string]any{"file_path": path, "old_string": "b", "new_string": "B"}); err != nil {
		t.Fatalf("second edit without re-read failed: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(data) != "A\nB\nc\n" {
		t.Fatalf("unexpected content: %q", string(data))
	}
}

func TestEditToolEmptyOldStringCreatesNewFile(t *testing.T) {
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "created.txt")
	ed := NewEditToolWithRoot(dir)
	state := tool.NewFileState()
	ctx := tool.WithFileState(context.Background(), state)

	// old_string 为空 + 文件不存在：建新文件（zcode 语义）。
	res, err := ed.Execute(ctx, map[string]any{"file_path": path, "old_string": "", "new_string": "brand new\n"})
	if err != nil {
		t.Fatalf("create via empty old_string failed: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read created file: %v", err)
	}
	if string(data) != "brand new\n" {
		t.Fatalf("unexpected created content: %q", string(data))
	}
	if res.Data.(map[string]any)["created"] != true {
		t.Fatalf("expected created flag: %#v", res.Data)
	}

	// 建好之后再对非空文件传空 old_string：拒绝，防止绕过先读后写。
	_, err = ed.Execute(ctx, map[string]any{"file_path": path, "old_string": "", "new_string": "overwrite"})
	if err == nil || !strings.Contains(err.Error(), "old_string is empty") {
		t.Fatalf("expected empty-old rejection on non-empty file, got %v", err)
	}
}

func TestEditToolEmptyOldStringFillsEmptyFile(t *testing.T) {
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "empty.txt")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	ed := NewEditToolWithRoot(dir)
	state := tool.NewFileState()
	ctx := tool.WithFileState(context.Background(), state)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	// 空文件读过（读一次即完整视图）之后：允许填充（等同于把空文件当作可创建状态）。
	state.CommitWrite(path, tool.FingerprintFromFileInfo(info), 0)
	if _, err := ed.Execute(ctx, map[string]any{"file_path": path, "old_string": "", "new_string": "filled"}); err != nil {
		t.Fatalf("fill empty file failed: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(data) != "filled" {
		t.Fatalf("unexpected content: %q", string(data))
	}
}

func TestEditToolMatchesCRLFAndPreservesStyle(t *testing.T) {
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "crlf.txt")
	if err := os.WriteFile(path, []byte("first\r\nsecond\r\nthird\r\n"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	ed := NewEditToolWithRoot(dir)

	// 模型给的是 LF 形态的 old_string：CRLF 文件也能匹配，且写回保持 CRLF 风格。
	if _, err := ed.Execute(context.Background(), map[string]any{
		"file_path":  path,
		"old_string": "second\nthird",
		"new_string": "SECOND\nTHIRD",
	}); err != nil {
		t.Fatalf("CRLF edit failed: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if want := "first\r\nSECOND\r\nTHIRD\r\n"; string(data) != want {
		t.Fatalf("CRLF style not preserved: got %q want %q", string(data), want)
	}
}

func TestEditToolStripsReadLineNumberPrefixes(t *testing.T) {
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "numbered.txt")
	if err := os.WriteFile(path, []byte("alpha\nbeta\ngamma\n"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	ed := NewEditToolWithRoot(dir)

	// 模型把 read 输出的行号前缀原样带回了 old_string：剥离后仍能匹配。
	old := fmt.Sprintf("%6d\talpha\n%6d\tbeta", 1, 2)
	if _, err := ed.Execute(context.Background(), map[string]any{
		"file_path":  path,
		"old_string": old,
		"new_string": "ALPHA\nBETA",
	}); err != nil {
		t.Fatalf("line-number prefixed edit failed: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(data) != "ALPHA\nBETA\ngamma\n" {
		t.Fatalf("unexpected content: %q", string(data))
	}
}

func TestEditToolQuoteNormalizationKeepsCurlyStyle(t *testing.T) {
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "quotes.txt")
	if err := os.WriteFile(path, []byte("say “hello” now\n"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	ed := NewEditToolWithRoot(dir)

	// 模型给直引号、文件里是弯引号：归一匹配命中，且写回保持弯引号风格。
	if _, err := ed.Execute(context.Background(), map[string]any{
		"file_path":  path,
		"old_string": "say \"hello\" now",
		"new_string": "say \"goodbye\" now",
	}); err != nil {
		t.Fatalf("quote-normalized edit failed: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if want := "say “goodbye” now\n"; string(data) != want {
		t.Fatalf("curly quote style not preserved: got %q want %q", string(data), want)
	}
}

func TestEditToolAmbiguousReportsMatchLines(t *testing.T) {
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "ambiguous.txt")
	if err := os.WriteFile(path, []byte("dup\nmid\ndup\ntail\ndup\n"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	ed := NewEditToolWithRoot(dir)

	// 多匹配且未指定 replace_all：报错带前 5 处行号，模型补上下文后一次改对。
	_, err := ed.Execute(context.Background(), map[string]any{"file_path": path, "old_string": "dup", "new_string": "X"})
	if err == nil || !strings.Contains(err.Error(), "found 3 matches, at lines 1, 3, 5") {
		t.Fatalf("expected ambiguous error with line numbers, got %v", err)
	}
}

// 票 05 子项 2：非 UTF-8（GBK）文件 Edit 拒改且提示转码；UTF-8 文件不受影响。
func TestEditRejectsNonUTF8File(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "gbk.txt")
	if err := os.WriteFile(p, []byte("\xC4\xE3\xBA\xC3 old"), 0o644); err != nil { // GBK "你好"
		t.Fatal(err)
	}
	rt := NewEditToolWithRoot(dir)
	_, err := rt.Execute(context.Background(), map[string]interface{}{
		"file_path": p, "old_string": "old", "new_string": "new",
	})
	if err == nil || !strings.Contains(err.Error(), "not valid UTF-8") || !strings.Contains(err.Error(), "UTF-8") {
		t.Fatalf("expected non-UTF-8 rejection, got %v", err)
	}

	// UTF-8 文件行为不变。
	utf := filepath.Join(dir, "utf.txt")
	if err := os.WriteFile(utf, []byte("hello old world"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := rt.Execute(context.Background(), map[string]interface{}{
		"file_path": utf, "old_string": "old", "new_string": "new",
	})
	if err != nil || res == nil || !res.Success {
		t.Fatalf("utf-8 edit should still work: res=%v err=%v", res, err)
	}
}
