package toolbuiltin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

func TestReadToolCatFormatting(t *testing.T) {
	skipIfWindows(t)
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "sample.txt")
	content := "alpha\nbeta\n\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	tool := NewReadToolWithRoot(dir)

	res, err := tool.Execute(context.Background(), map[string]any{"file_path": path})
	if err != nil {
		t.Fatalf("read execute failed: %v", err)
	}
	if !strings.Contains(res.Output, "     1\talpha") {
		t.Fatalf("missing numbered output: %q", res.Output)
	}
	if !strings.Contains(res.Output, "     2\tbeta") {
		t.Fatalf("missing second line: %q", res.Output)
	}
	if !strings.Contains(res.Output, "     3\t") {
		t.Fatalf("missing blank line entry: %q", res.Output)
	}
	data := res.Data.(map[string]any)
	if data["returned_lines"].(int) != 4 {
		t.Fatalf("expected 4 returned lines, got %#v", data["returned_lines"])
	}
	if data["truncated"].(bool) {
		t.Fatalf("unexpected truncation flag")
	}
}

func TestReadToolOffsetLimitAndTruncation(t *testing.T) {
	skipIfWindows(t)
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "long.txt")
	lines := []string{"one", "two", "three", strings.Repeat("x", readMaxLineLength+10)}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	tool := NewReadToolWithRoot(dir)

	params := map[string]any{
		"file_path": path,
		"offset":    json.Number("3"),
		"limit":     uint32(2),
	}
	res, err := tool.Execute(context.Background(), params)
	if err != nil {
		t.Fatalf("read execute failed: %v", err)
	}
	if strings.Contains(res.Output, "one") || strings.Contains(res.Output, "two") || !strings.Contains(res.Output, "three") {
		t.Fatalf("unexpected output subset: %q", res.Output)
	}
	if !strings.Contains(res.Output, "...(truncated)") {
		t.Fatalf("expected truncation suffix: %q", res.Output)
	}
	// 截断的读必须附带"未读全"提示行：让模型在 edit 被前置守卫拒绝之前
	// 就知道补救路径（一次整读 / 超长行文件走 bash）。
	if !strings.Contains(res.Output, "[note] partial read: showing lines 3-4 of 4") {
		t.Fatalf("expected partial-read note: %q", res.Output)
	}
	data := res.Data.(map[string]any)
	if !data["truncated"].(bool) {
		t.Fatalf("expected truncated flag for limited read")
	}
	if data["line_truncations"].(int) == 0 {
		t.Fatalf("expected at least one truncated line")
	}
}

func TestReadToolOffsetOutOfRange(t *testing.T) {
	skipIfWindows(t)
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "short.txt")
	if err := os.WriteFile(path, []byte("only\nline"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	tool := NewReadToolWithRoot(dir)

	res, err := tool.Execute(context.Background(), map[string]any{
		"file_path": path,
		"offset":    99,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(res.Output, "no content") {
		t.Fatalf("expected range warning, got %q", res.Output)
	}
	data := res.Data.(map[string]any)
	if !data["range_out_of_file"].(bool) {
		t.Fatalf("expected range_out_of_file flag")
	}
}

func TestReadToolValidationErrors(t *testing.T) {
	skipIfWindows(t)
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "data.txt")
	if err := os.WriteFile(path, []byte("hello"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	tool := NewReadToolWithRoot(dir)

	cases := []struct {
		name    string
		params  map[string]any
		message string
	}{
		{"missing path", map[string]any{}, "file_path"},
		{"invalid offset type", map[string]any{"file_path": path, "offset": []int{1}}, "offset"},
		{"negative offset", map[string]any{"file_path": path, "offset": -1}, "offset"},
		{"non integer limit", map[string]any{"file_path": path, "limit": 1.5}, "limit"},
		{"sandbox escape", map[string]any{"file_path": filepath.Join(dir, "..", "escape.txt")}, "path denied"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tool.Execute(context.Background(), tc.params)
			if err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("expected error containing %q, got %v", tc.message, err)
			}
		})
	}

	if _, err := tool.Execute(nil, map[string]any{"file_path": path}); err == nil {
		t.Fatalf("expected nil context error")
	}
	var uninitialised ReadTool
	if _, err := uninitialised.Execute(context.Background(), map[string]any{"file_path": path}); err == nil {
		t.Fatalf("expected not initialised error")
	}
	if _, err := tool.Execute(context.Background(), nil); err == nil {
		t.Fatalf("expected params nil error")
	}
}

func TestReadToolRejectsBinaryFiles(t *testing.T) {
	skipIfWindows(t)
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "binary.bin")
	if err := os.WriteFile(path, []byte{0x00, 0x01, 0x02}, 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	tool := NewReadToolWithRoot(dir)

	_, err := tool.Execute(context.Background(), map[string]any{"file_path": path})
	if err == nil || !strings.Contains(err.Error(), "binary file") {
		t.Fatalf("expected binary file error, got %v", err)
	}
}

func TestReadToolExecute_RespectsContextCancel(t *testing.T) {
	skipIfWindows(t)
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "data.txt")
	if err := os.WriteFile(path, []byte("hello"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	tool := NewReadToolWithRoot(dir)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := tool.Execute(ctx, map[string]any{"file_path": path})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context canceled, got %v", err)
	}
}

func TestReadToolMetadataAndHelpers(t *testing.T) {
	tool := NewReadTool()
	if tool.Name() != "read" {
		t.Fatalf("unexpected name %q", tool.Name())
	}
	if tool.Description() == "" || tool.Schema() == nil {
		t.Fatalf("metadata should not be empty")
	}
	if got := splitFileLines(""); got != nil {
		t.Fatalf("expected nil lines for empty content")
	}
	if got := splitFileLines("a\nb"); len(got) != 2 {
		t.Fatalf("expected two lines got %v", got)
	}

	cases := []struct {
		name    string
		value   interface{}
		want    int
		wantErr bool
	}{
		{"int", int(3), 3, false},
		{"int8", int8(2), 2, false},
		{"int16", int16(-2), -2, false},
		{"int32", int32(4), 4, false},
		{"int64", int64(-5), -5, false},
		{"uint", uint(6), 6, false},
		{"uint8", uint8(7), 7, false},
		{"uint16", uint16(8), 8, false},
		{"uint32", uint32(9), 9, false},
		{"uint64", uint64(10), 10, false},
		{"uint64 overflow", uint64(math.MaxInt64) + 1, 0, true},
		{"float32 ok", float32(11), 11, false},
		{"float32 frac", float32(11.5), 0, true},
		{"float64 ok", float64(12), 12, false},
		{"float64 negative", float64(-3), -3, false},
		{"float64 frac", float64(12.25), 0, true},
		{"json number int", json.Number("13"), 13, false},
		{"json number float", json.Number("13.1"), 0, true},
		{"json number invalid", json.Number("abc"), 0, true},
		{"json number overflow", json.Number(strconv.FormatInt(math.MaxInt64, 10) + "9"), 0, true},
		{"json number float int", json.Number("20.0"), 20, false},
		{"json number float invalid", json.Number("1.2.3"), 0, true},
		{"string ok", "14", 14, false},
		{"string empty", "  ", 0, true},
		{"string invalid", "nope", 0, true},
		{"unsupported", []byte("15"), 0, true},
	}

	if strconv.IntSize == 64 {
		next := uint64(math.MaxInt)
		next++
		cases = append(cases, struct {
			name    string
			value   interface{}
			want    int
			wantErr bool
		}{"uint overflow", uint(next), 0, true})
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			got, err := coerceInt(tc.value)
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
				t.Fatalf("expected %d got %d", tc.want, got)
			}
		})
	}

	if val, err := parseLineNumber(nil, "offset"); err != nil || val != 0 {
		t.Fatalf("expected zero for nil params")
	}
	if val, err := parseLineNumber(map[string]any{"offset": nil}, "offset"); err != nil || val != 0 {
		t.Fatalf("expected zero for nil value, got %d err %v", val, err)
	}

	tool.maxLineLength = 0
	if got, truncated := tool.applyLineTruncation("short"); got != "short" || truncated {
		t.Fatalf("expected passthrough for zero max length")
	}
	tool.maxLineLength = 5
	if got, truncated := tool.applyLineTruncation("0123456789"); !truncated || !strings.Contains(got, "...(truncated)") {
		t.Fatalf("expected truncation suffix, got %q truncated=%v", got, truncated)
	}

	if formatted, returned, _, _ := tool.formatLines(nil, 1, 1); formatted != "" || returned != 0 {
		t.Fatalf("expected empty formatLines result")
	}
	if formatted, returned, _, _ := tool.formatLines([]string{"x", "y"}, 0, 1); formatted == "" || returned != 1 {
		t.Fatalf("expected offset clamped result, got %q returned=%d", formatted, returned)
	}
}

// ---------- 票 01：Read 输出 token 预算（25K 单次上限 + 12K 默认页）----------

// writeCJKFile 写一个 lines 行、每行 cjkPerLine 个汉字的 UTF-8 fixture 并返回
// 路径。注意 sandbox 有 1MiB 文件上限，fixture 总字节数必须留有余量。
func writeCJKFile(t *testing.T, dir, name string, lines, cjkPerLine int) string {
	t.Helper()
	line := strings.Repeat("汉", cjkPerLine)
	return writeFixtureLines(t, dir, name, lines, func(int) string {
		return line
	})
}

// tailOf 取字符串尾部用于错误信息展示（可能切在多字节中间，仅用于人读）。
func tailOf(s string) string {
	if len(s) > 300 {
		return s[len(s)-300:]
	}
	return s
}

func TestReadToolTokenEstimator(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		text string
		want int
	}{
		{"empty", "", 0},
		{"ascii four", "abcd", 1},
		{"ascii five", "abcde", 2},
		{"cjk one", "中", 1},
		{"cjk four", "中文字符", 4},
		{"mixed", "ab中cd", 2},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			if got := estimateTokens(tc.text); got != tc.want {
				t.Fatalf("estimateTokens(%q) = %d, want %d", tc.text, got, tc.want)
			}
		})
	}
}

// 默认调用（未传 limit）必须按 12K token 页收缩：2000 行 × 150 汉字的中文
// 重文件不再整读 2000 行，而是返回页预算内的行数；note 必须说明整文件无法
// 一次读全（token 超限）并给出可直接照抄的续读参数，照抄调用能成功推进。
func TestReadToolDefaultPageTokenBudget(t *testing.T) {
	t.Parallel()

	dir := cleanTempDir(t)
	// 每行 150 个汉字（UTF-8 450B × 2000 行 = 900KB，低于 sandbox 1MiB 上限）：
	// 每行估算 150 + ceil(8/4) = 152 token，12000 页预算 → 78 行。
	path := writeCJKFile(t, dir, "chinese.txt", 2000, 150)
	tool := NewReadToolWithRoot(dir)

	res, err := tool.Execute(context.Background(), map[string]any{"file_path": path})
	if err != nil {
		t.Fatalf("read execute failed: %v", err)
	}
	data := res.Data.(map[string]any)
	returned := data["returned_lines"].(int)
	if returned != 78 {
		t.Fatalf("expected 78 lines in 12000-token page, got %d", returned)
	}
	est := data["output_tokens_estimate"].(int)
	if est <= 0 || est > readDefaultPageTokens {
		t.Fatalf("expected output token estimate within %d-token page, got %d", readDefaultPageTokens, est)
	}
	if !data["truncated"].(bool) {
		t.Fatalf("expected truncated flag for token-bounded page")
	}
	if !strings.Contains(res.Output, "[note] partial read: showing lines 1-78 of 2001") {
		t.Fatalf("expected partial-read note: %q", tailOf(res.Output))
	}
	// 整文件估算远超 25K 上限，note 必须明说无法一次读全，而不是引导整读撞限。
	if !strings.Contains(res.Output, "cannot be read in one call") {
		t.Fatalf("expected whole-file-too-large hint in note: %q", tailOf(res.Output))
	}

	// 续读参数照抄可用：从 note 提取 offset/limit 再调一次，必须成功且能推进。
	m := regexp.MustCompile(`offset=(\d+), limit=(\d+)`).FindStringSubmatch(res.Output)
	if m == nil {
		t.Fatalf("expected copy-paste continuation params in note: %q", tailOf(res.Output))
	}
	nextOffset, convErr := strconv.Atoi(m[1])
	if convErr != nil {
		t.Fatalf("bad offset param: %v", convErr)
	}
	nextLimit, convErr := strconv.Atoi(m[2])
	if convErr != nil {
		t.Fatalf("bad limit param: %v", convErr)
	}
	if nextOffset != returned+1 || nextLimit != returned {
		t.Fatalf("expected continuation params offset=%d limit=%d, got offset=%d limit=%d", returned+1, returned, nextOffset, nextLimit)
	}
	resume, err := tool.Execute(context.Background(), map[string]any{"file_path": path, "offset": nextOffset, "limit": nextLimit})
	if err != nil {
		t.Fatalf("continuation call failed: %v", err)
	}
	resumeData := resume.Data.(map[string]any)
	if resumeData["returned_lines"].(int) != nextLimit {
		t.Fatalf("expected continuation to return %d lines, got %v", nextLimit, resumeData["returned_lines"])
	}
	if !strings.Contains(resume.Output, fmt.Sprintf("%6d\t", nextOffset)) {
		t.Fatalf("expected continuation to resume at line %d", nextOffset)
	}
	if est2 := resumeData["output_tokens_estimate"].(int); est2 <= 0 || est2 > readDefaultPageTokens {
		t.Fatalf("expected continuation within page budget, got %d", est2)
	}
}

// 显式 limit 且估算输出超 25K：不发任何内容，返回 error（nil result），
// 错误携带按 12K 页预算倒推的建议行数，照抄（offset=1, limit=建议值）
// 重试必须成功。
func TestReadToolOutputTooLargeExplicitLimit(t *testing.T) {
	t.Parallel()

	dir := cleanTempDir(t)
	path := writeCJKFile(t, dir, "chinese.txt", 2000, 150)
	tool := NewReadToolWithRoot(dir)

	res, err := tool.Execute(context.Background(), map[string]any{"file_path": path, "limit": 2000})
	if res != nil || err == nil {
		t.Fatalf("expected output-too-large error with nil result, got res=%v err=%v", res, err)
	}
	if !strings.Contains(err.Error(), "output too large") || !strings.Contains(err.Error(), "25000") {
		t.Fatalf("unexpected error message: %v", err)
	}
	m := regexp.MustCompile(`limit=(\d+)`).FindStringSubmatch(err.Error())
	if m == nil {
		t.Fatalf("expected suggested limit in error: %v", err)
	}
	suggested, convErr := strconv.Atoi(m[1])
	if convErr != nil {
		t.Fatalf("suggested limit not a number: %v", err)
	}
	if suggested <= 0 || suggested >= 2000 {
		t.Fatalf("expected a sane suggested limit, got %d", suggested)
	}
	retry, err := tool.Execute(context.Background(), map[string]any{"file_path": path, "offset": 1, "limit": suggested})
	if err != nil {
		t.Fatalf("suggested-limit retry failed: %v", err)
	}
	retryData := retry.Data.(map[string]any)
	if retryData["returned_lines"].(int) != suggested {
		t.Fatalf("expected retry to return %d lines, got %v", suggested, retryData["returned_lines"])
	}
}

// 英文小文件（页预算内）常规读取行为与现状一致：整文件返回、无 note、
// 行号格式不变形，仅新增 token 估算字段。
func TestReadToolSmallEnglishFileUnchanged(t *testing.T) {
	t.Parallel()

	dir := cleanTempDir(t)
	path := filepath.Join(dir, "small.txt")
	var sb strings.Builder
	for i := 1; i <= 100; i++ {
		fmt.Fprintf(&sb, "line-%03d content\n", i)
	}
	if err := os.WriteFile(path, []byte(sb.String()), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	tool := NewReadToolWithRoot(dir)

	res, err := tool.Execute(context.Background(), map[string]any{"file_path": path})
	if err != nil {
		t.Fatalf("read execute failed: %v", err)
	}
	if !strings.Contains(res.Output, "     1\tline-001 content") {
		t.Fatalf("missing numbered first line: %q", res.Output)
	}
	if !strings.Contains(res.Output, "   100\tline-100 content") {
		t.Fatalf("missing numbered last line: %q", res.Output)
	}
	if strings.Contains(res.Output, "[note]") {
		t.Fatalf("unexpected note for small file: %q", res.Output)
	}
	data := res.Data.(map[string]any)
	if data["truncated"].(bool) {
		t.Fatalf("unexpected truncation flag")
	}
	// 100 行内容 + 尾部换行按 \n 切分多出的空条目 = 101，与现状语义一致。
	if data["returned_lines"].(int) != 101 {
		t.Fatalf("expected all lines, got %v", data["returned_lines"])
	}
	if data["output_tokens_estimate"].(int) <= 0 {
		t.Fatalf("expected positive output token estimate")
	}
}

// ---------- 票 02：Read 复用桩（重复读未变文件返回一行桩，不重发全文）----------

// 同参数重复读未变文件：第一次返回全文，第二次命中复用桩——Output 是一行
// 指向早前 tool_result 的提示、不含文件内容（重复内容正是本票要省的重复
// 计费），Data.reused_previous_result=true 供 UI/测试识别。
func TestReadReuseStubHitSameParams(t *testing.T) {
	t.Parallel()

	dir := cleanTempDir(t)
	path := filepath.Join(dir, "note.txt")
	if err := os.WriteFile(path, []byte("alpha\nbeta\ngamma\n"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	rd := NewReadToolWithRoot(dir)
	state := tool.NewFileState()
	ctx := tool.WithFileState(context.Background(), state)

	first, err := rd.Execute(ctx, map[string]any{"file_path": path})
	if err != nil {
		t.Fatalf("first read failed: %v", err)
	}
	if strings.Contains(first.Output, "Wasted call") {
		t.Fatalf("first read must return real content, got stub: %q", first.Output)
	}

	second, err := rd.Execute(ctx, map[string]any{"file_path": path})
	if err != nil {
		t.Fatalf("second read failed: %v", err)
	}
	if !strings.Contains(second.Output, "Wasted call") {
		t.Fatalf("expected reuse stub on unchanged repeat read, got: %q", second.Output)
	}
	if strings.Contains(second.Output, "alpha") || strings.Contains(second.Output, "beta") {
		t.Fatalf("stub must not repeat file content: %q", second.Output)
	}
	data := second.Data.(map[string]any)
	if data["reused_previous_result"] != true {
		t.Fatalf("expected reused_previous_result=true, got %#v", data["reused_previous_result"])
	}
}

// Edit 改动后同参数再读：文件已变，必须返回改动后的真实全文，不命中桩。
func TestReadReuseStubMissAfterEdit(t *testing.T) {
	t.Parallel()

	dir := cleanTempDir(t)
	path := filepath.Join(dir, "note.txt")
	if err := os.WriteFile(path, []byte("alpha\nbeta\ngamma\n"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	rd := NewReadToolWithRoot(dir)
	ed := NewEditToolWithRoot(dir)
	state := tool.NewFileState()
	ctx := tool.WithFileState(context.Background(), state)

	if _, err := rd.Execute(ctx, map[string]any{"file_path": path}); err != nil {
		t.Fatalf("first read failed: %v", err)
	}
	if _, err := ed.Execute(ctx, map[string]any{"file_path": path, "old_string": "beta", "new_string": "BETA"}); err != nil {
		t.Fatalf("edit failed: %v", err)
	}
	res, err := rd.Execute(ctx, map[string]any{"file_path": path})
	if err != nil {
		t.Fatalf("post-edit read failed: %v", err)
	}
	if strings.Contains(res.Output, "Wasted call") {
		t.Fatalf("post-edit read must return fresh content, got stub: %q", res.Output)
	}
	if !strings.Contains(res.Output, "BETA") {
		t.Fatalf("expected edited content in output: %q", res.Output)
	}
}

// 换 offset 再读：视图与上次不同，返回真实内容（从请求行起的内容）。
func TestReadReuseStubMissOnDifferentOffset(t *testing.T) {
	t.Parallel()

	dir := cleanTempDir(t)
	path := filepath.Join(dir, "note.txt")
	if err := os.WriteFile(path, []byte("alpha\nbeta\ngamma\ndelta\n"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	rd := NewReadToolWithRoot(dir)
	ctx := tool.WithFileState(context.Background(), tool.NewFileState())

	if _, err := rd.Execute(ctx, map[string]any{"file_path": path}); err != nil {
		t.Fatalf("first read failed: %v", err)
	}
	res, err := rd.Execute(ctx, map[string]any{"file_path": path, "offset": 2})
	if err != nil {
		t.Fatalf("offset read failed: %v", err)
	}
	if strings.Contains(res.Output, "Wasted call") {
		t.Fatalf("different offset must bypass stub, got: %q", res.Output)
	}
	if !strings.Contains(res.Output, "beta") || strings.Contains(res.Output, "alpha") {
		t.Fatalf("expected real content starting at line 2: %q", res.Output)
	}
}

// 换 limit 再读：默认页（未传 limit）与显式 limit 是不同视图，互相不命中，
// 均返回真实内容。
func TestReadReuseStubMissOnDifferentLimit(t *testing.T) {
	t.Parallel()

	dir := cleanTempDir(t)
	path := filepath.Join(dir, "note.txt")
	if err := os.WriteFile(path, []byte("alpha\nbeta\ngamma\n"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	rd := NewReadToolWithRoot(dir)

	// 默认页读全后换显式 limit=2（部分视图）：真实内容。
	ctx := tool.WithFileState(context.Background(), tool.NewFileState())
	if _, err := rd.Execute(ctx, map[string]any{"file_path": path}); err != nil {
		t.Fatalf("default read failed: %v", err)
	}
	res, err := rd.Execute(ctx, map[string]any{"file_path": path, "limit": 2})
	if err != nil {
		t.Fatalf("limited read failed: %v", err)
	}
	if strings.Contains(res.Output, "Wasted call") {
		t.Fatalf("explicit limit after default page must bypass stub, got: %q", res.Output)
	}
	if !strings.Contains(res.Output, "beta") || strings.Contains(res.Output, "gamma") {
		t.Fatalf("expected real content limited to 2 lines: %q", res.Output)
	}

	// 反向：显式 limit 读全（limit >= 总行数）后换默认页：真实内容。
	ctx2 := tool.WithFileState(context.Background(), tool.NewFileState())
	if _, err := rd.Execute(ctx2, map[string]any{"file_path": path, "limit": 10}); err != nil {
		t.Fatalf("explicit full read failed: %v", err)
	}
	res2, err := rd.Execute(ctx2, map[string]any{"file_path": path})
	if err != nil {
		t.Fatalf("default read after explicit failed: %v", err)
	}
	if strings.Contains(res2.Output, "Wasted call") {
		t.Fatalf("default page after explicit full read must bypass stub, got: %q", res2.Output)
	}
	if !strings.Contains(res2.Output, "gamma") {
		t.Fatalf("expected full content from default page: %q", res2.Output)
	}
}

// 部分读（显式 limit 截断视图）重复读不命中桩：模型没看全，桩会骗它
// "已看过"（fullRead=false 不参与去重），必须返回真实内容。
func TestReadReuseStubMissOnPartialRead(t *testing.T) {
	t.Parallel()

	dir := cleanTempDir(t)
	path := filepath.Join(dir, "note.txt")
	if err := os.WriteFile(path, []byte("alpha\nbeta\ngamma\ndelta\n"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	rd := NewReadToolWithRoot(dir)
	ctx := tool.WithFileState(context.Background(), tool.NewFileState())

	if _, err := rd.Execute(ctx, map[string]any{"file_path": path, "limit": 2}); err != nil {
		t.Fatalf("first partial read failed: %v", err)
	}
	res, err := rd.Execute(ctx, map[string]any{"file_path": path, "limit": 2})
	if err != nil {
		t.Fatalf("repeat partial read failed: %v", err)
	}
	if strings.Contains(res.Output, "Wasted call") {
		t.Fatalf("partial view must never hit stub, got: %q", res.Output)
	}
	if !strings.Contains(res.Output, "alpha") || !strings.Contains(res.Output, "beta") {
		t.Fatalf("expected real content on repeat partial read: %q", res.Output)
	}
}

// 跨会话（新 FileState 注入新 ctx）首次读：新会话没有任何视图记录，
// 必须返回全文，不命中上一会话的桩。
func TestReadReuseStubMissOnNewSession(t *testing.T) {
	t.Parallel()

	dir := cleanTempDir(t)
	path := filepath.Join(dir, "note.txt")
	if err := os.WriteFile(path, []byte("alpha\nbeta\ngamma\n"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	rd := NewReadToolWithRoot(dir)

	sessionA := tool.WithFileState(context.Background(), tool.NewFileState())
	if _, err := rd.Execute(sessionA, map[string]any{"file_path": path}); err != nil {
		t.Fatalf("session A read failed: %v", err)
	}

	sessionB := tool.WithFileState(context.Background(), tool.NewFileState())
	res, err := rd.Execute(sessionB, map[string]any{"file_path": path})
	if err != nil {
		t.Fatalf("session B read failed: %v", err)
	}
	if strings.Contains(res.Output, "Wasted call") {
		t.Fatalf("new session must not hit stub, got: %q", res.Output)
	}
	if !strings.Contains(res.Output, "alpha") {
		t.Fatalf("expected full content in new session: %q", res.Output)
	}
}

// 桩不写 live 状态：命中桩后状态表仍是首次读留下的指纹，外部改文件后
// Edit 必须被 stale 守卫拒绝（验证桩路径没有把状态表写坏）。
func TestReadReuseStubKeepsGuardIntact(t *testing.T) {
	t.Parallel()

	dir := cleanTempDir(t)
	path := filepath.Join(dir, "note.txt")
	if err := os.WriteFile(path, []byte("original content"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	rd := NewReadToolWithRoot(dir)
	ed := NewEditToolWithRoot(dir)
	state := tool.NewFileState()
	ctx := tool.WithFileState(context.Background(), state)

	if _, err := rd.Execute(ctx, map[string]any{"file_path": path}); err != nil {
		t.Fatalf("first read failed: %v", err)
	}
	stub, err := rd.Execute(ctx, map[string]any{"file_path": path})
	if err != nil {
		t.Fatalf("repeat read failed: %v", err)
	}
	if !strings.Contains(stub.Output, "Wasted call") {
		t.Fatalf("expected stub on repeat read, got: %q", stub.Output)
	}
	// 桩之后外部改动（linter/用户）：Edit 必须被 stale 拒绝。
	if err := os.WriteFile(path, []byte("externally modified content"), 0o600); err != nil {
		t.Fatalf("external write: %v", err)
	}
	_, err = ed.Execute(ctx, map[string]any{"file_path": path, "old_string": "content", "new_string": "CONTENT"})
	if err == nil || !strings.Contains(err.Error(), "modified since read") {
		t.Fatalf("expected stale rejection after stub + external write, got %v", err)
	}
}

// 未注入 FileState 的调用方：行为与历史版本一致，重复读两次都返回全文
// （向后兼容）。
func TestReadReuseStubBackwardCompatWithoutState(t *testing.T) {
	t.Parallel()

	dir := cleanTempDir(t)
	path := filepath.Join(dir, "note.txt")
	if err := os.WriteFile(path, []byte("alpha\nbeta\ngamma\n"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	rd := NewReadToolWithRoot(dir)

	for i := 1; i <= 2; i++ {
		res, err := rd.Execute(context.Background(), map[string]any{"file_path": path})
		if err != nil {
			t.Fatalf("read #%d failed: %v", i, err)
		}
		if strings.Contains(res.Output, "Wasted call") {
			t.Fatalf("read #%d must return full content without FileState, got stub", i)
		}
		if !strings.Contains(res.Output, "alpha") {
			t.Fatalf("read #%d expected full content: %q", i, res.Output)
		}
	}
}

// 行内截断与 token 预算叠加：先按 2000 字节做行内截断，再按截断后的实际
// 输出内容估算 token 决定页行数。用 ASCII 行保证截断算术确定（每行截到
// 1985 字节 + 15 字节后缀，每行估算 2008/4 = 502 token，12000 预算 → 23 行；
// 若顺序颠倒（先 token 后截断）每行 2500/4 = 625 token，只会返回 19 行）。
// CJK 宽字符的估算路径由 TestReadToolDefaultPageTokenBudget 覆盖。
func TestReadToolInlineTruncationWithTokenBudget(t *testing.T) {
	t.Parallel()

	dir := cleanTempDir(t)
	path := filepath.Join(dir, "wide.txt")
	var sb strings.Builder
	for i := 0; i < 100; i++ {
		sb.WriteString(strings.Repeat("x", 2500))
		sb.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(sb.String()), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	tool := NewReadToolWithRoot(dir)

	res, err := tool.Execute(context.Background(), map[string]any{"file_path": path})
	if err != nil {
		t.Fatalf("read execute failed: %v", err)
	}
	data := res.Data.(map[string]any)
	returned := data["returned_lines"].(int)
	if returned != 23 {
		t.Fatalf("expected 23 inline-truncated lines in page, got %d", returned)
	}
	if data["line_truncations"].(int) != returned {
		t.Fatalf("expected every returned line inline-truncated, got %v of %d", data["line_truncations"], returned)
	}
	est := data["output_tokens_estimate"].(int)
	if est <= 0 || est > readDefaultPageTokens {
		t.Fatalf("expected estimate within page budget, got %d", est)
	}
	if !strings.Contains(res.Output, "...(truncated)") {
		t.Fatalf("expected inline truncation suffix: %q", tailOf(res.Output))
	}
	if strings.Contains(res.Output, strings.Repeat("x", 2500)) {
		t.Fatalf("expected inline truncation to run before token budgeting")
	}
}
