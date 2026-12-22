package toolbuiltin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

func TestWriteToolCreatesFile(t *testing.T) {
	skipIfWindows(t)
	dir := cleanTempDir(t)
	tool := NewWriteToolWithRoot(dir)

	target := filepath.Join("nested", "note.txt")
	content := "payload"
	res, err := tool.Execute(context.Background(), map[string]any{
		"file_path": target,
		"content":   content,
	})
	if err != nil {
		t.Fatalf("write execute failed: %v", err)
	}
	if !strings.Contains(res.Output, "wrote") {
		t.Fatalf("unexpected output: %q", res.Output)
	}
	abs := filepath.Join(dir, target)
	data, err := os.ReadFile(abs)
	if err != nil {
		t.Fatalf("read back file: %v", err)
	}
	if string(data) != content {
		t.Fatalf("content mismatch: got %q", string(data))
	}
}

func TestWriteToolValidationErrors(t *testing.T) {
	skipIfWindows(t)
	dir := cleanTempDir(t)
	tool := NewWriteToolWithRoot(dir)

	testCases := []struct {
		name    string
		params  map[string]any
		message string
	}{
		{"nil params", nil, "params"},
		{"missing path", map[string]any{"content": "x"}, "file_path"},
		{"missing content", map[string]any{"file_path": "file.txt"}, "content"},
		{"content type", map[string]any{"file_path": "file.txt", "content": 123}, "content must be string"},
		{"sandbox", map[string]any{"file_path": filepath.Join("..", "escape.txt"), "content": "x"}, "path denied"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tool.Execute(context.Background(), tc.params)
			if err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("expected error containing %q, got %v", tc.message, err)
			}
		})
	}

	if _, err := tool.Execute(nil, map[string]any{"file_path": "file.txt", "content": "x"}); err == nil {
		t.Fatalf("expected nil context error")
	}

	var uninitialised WriteTool
	if _, err := uninitialised.Execute(context.Background(), map[string]any{"file_path": "file.txt", "content": "x"}); err == nil {
		t.Fatalf("expected not initialised error")
	}
}

func TestWriteToolSizeLimitAndCancellation(t *testing.T) {
	skipIfWindows(t)
	dir := cleanTempDir(t)
	tool := NewWriteToolWithRoot(dir)
	tool.base.maxBytes = 1

	if _, err := tool.Execute(context.Background(), map[string]any{"file_path": "file.txt", "content": "too long"}); err == nil {
		t.Fatalf("expected size limit error")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := tool.Execute(ctx, map[string]any{"file_path": "file.txt", "content": "x"}); err == nil || !strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("expected cancellation error, got %v", err)
	}
}

func TestWriteToolMetadata(t *testing.T) {
	tool := NewWriteTool()
	if tool.Name() != "write" {
		t.Fatalf("unexpected tool name %q", tool.Name())
	}
	if tool.Description() == "" || tool.Schema() == nil {
		t.Fatalf("metadata should be populated")
	}
}

func TestWriteToolHelperErrors(t *testing.T) {
	tool := NewWriteTool()
	if _, err := tool.parseContent(nil); err == nil {
		t.Fatalf("expected error for nil params")
	}
	if _, err := tool.parseContent(map[string]any{"content": 1}); err == nil {
		t.Fatalf("expected error for non-string content")
	}
}

func TestWriteToolOverwriteRequiresRead(t *testing.T) {
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "note.txt")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	w := NewWriteToolWithRoot(dir)
	state := tool.NewFileState()
	ctx := tool.WithFileState(context.Background(), state)

	// 覆盖已存在文件必须先读过（zcode 语义），防止模型盲写覆盖未知内容。
	_, err := w.Execute(ctx, map[string]any{"file_path": path, "content": "new"})
	if err == nil || !strings.Contains(err.Error(), "has not been read yet") {
		t.Fatalf("expected not-read error, got %v", err)
	}

	// 新建文件不受先读后写约束。
	if _, err := w.Execute(ctx, map[string]any{"file_path": filepath.Join(dir, "new.txt"), "content": "x"}); err != nil {
		t.Fatalf("creating new file should not require read: %v", err)
	}

	// 读过之后可以覆盖，且写完指纹已更新：连续写无需重读。
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	state.CommitWrite(path, tool.FingerprintFromFileInfo(info), 1)
	if _, err := w.Execute(ctx, map[string]any{"file_path": path, "content": "new"}); err != nil {
		t.Fatalf("overwrite after read failed: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(data) != "new" {
		t.Fatalf("unexpected content: %q", string(data))
	}
	if _, err := w.Execute(ctx, map[string]any{"file_path": path, "content": "newer"}); err != nil {
		t.Fatalf("second write without re-read failed: %v", err)
	}
}

func TestWriteToolRejectsStaleOverwrite(t *testing.T) {
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "stale.txt")
	if err := os.WriteFile(path, []byte("original"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	w := NewWriteToolWithRoot(dir)
	state := tool.NewFileState()
	ctx := tool.WithFileState(context.Background(), state)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	state.CommitWrite(path, tool.FingerprintFromFileInfo(info), 1)

	// 读之后文件被外部改动：拒绝覆盖，防止基于过期视图写丢他人修改。
	if err := os.WriteFile(path, []byte("externally modified"), 0o600); err != nil {
		t.Fatalf("external write: %v", err)
	}
	_, err = w.Execute(ctx, map[string]any{"file_path": path, "content": "mine"})
	if err == nil || !strings.Contains(err.Error(), "modified since read") {
		t.Fatalf("expected stale-file error, got %v", err)
	}
}
