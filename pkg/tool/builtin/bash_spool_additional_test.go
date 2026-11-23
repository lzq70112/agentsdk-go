package toolbuiltin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestBashOutputSpoolFinalizeCombinedInMemory 小输出读回合并文本、无引用、
// 临时文件删净——直写 fd 重构的核心行为契约。
func TestBashOutputSpoolFinalizeCombinedInMemory(t *testing.T) {
	spool := newBashOutputSpool(50, t.TempDir())
	if spool.initErr != nil {
		t.Fatalf("init: %v", spool.initErr)
	}
	if _, err := spool.stdoutFile.WriteString("hello\n"); err != nil {
		t.Fatalf("write stdout: %v", err)
	}
	if _, err := spool.stderrFile.WriteString("world\n"); err != nil {
		t.Fatalf("write stderr: %v", err)
	}

	out, path, err := spool.Finalize()
	if err != nil {
		t.Fatalf("finalize: %v", err)
	}
	if path != "" {
		t.Fatalf("expected no output file, got %q", path)
	}
	if out != "hello\nworld" {
		t.Fatalf("unexpected output %q", out)
	}
	assertNoTempFiles(t, spool.dir)
}

func TestBashOutputSpoolFinalizePersistsLargeOutput(t *testing.T) {
	spool := newBashOutputSpool(2, t.TempDir())
	if _, err := spool.stdoutFile.WriteString("hello"); err != nil {
		t.Fatalf("write stdout: %v", err)
	}
	if _, err := spool.stderrFile.WriteString("stderr-line\n"); err != nil {
		t.Fatalf("write stderr: %v", err)
	}

	out, path, err := spool.Finalize()
	if err != nil {
		t.Fatalf("finalize: %v", err)
	}
	if path != spool.outputPath {
		t.Fatalf("expected output path %q, got %q", spool.outputPath, path)
	}
	if !strings.Contains(out, "Output saved") {
		t.Fatalf("expected output reference, got %q", out)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	if string(data) != "hello\nstderr-line" {
		t.Fatalf("unexpected combined content %q", string(data))
	}
	assertNoTempFiles(t, spool.dir)
}

func TestBashOutputSpoolFinalizeStderrOnly(t *testing.T) {
	spool := newBashOutputSpool(10, t.TempDir())
	if _, err := spool.stderrFile.WriteString("stderr-line\n"); err != nil {
		t.Fatalf("write stderr: %v", err)
	}

	out, path, err := spool.Finalize()
	if err != nil {
		t.Fatalf("finalize: %v", err)
	}
	if path == "" || !strings.Contains(out, "Output saved") {
		t.Fatalf("expected persisted reference, got out=%q path=%q", out, path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	// stdout 为空时不得有前导分隔符。
	if string(data) != "stderr-line" {
		t.Fatalf("expected stderr-only content, got %q", string(data))
	}
}

func TestBashOutputSpoolFinalizeOverflowPersists(t *testing.T) {
	spool := newBashOutputSpool(10, t.TempDir())
	if _, err := spool.stdoutFile.WriteString("out\n"); err != nil {
		t.Fatalf("write stdout: %v", err)
	}
	spool.overflow.Store(true)

	out, path, err := spool.Finalize()
	if err != nil {
		t.Fatalf("finalize: %v", err)
	}
	if path == "" || !strings.Contains(out, "Output saved") {
		t.Fatalf("expected persisted reference on overflow, got out=%q path=%q", out, path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	if string(data) != "out" {
		t.Fatalf("unexpected content %q", string(data))
	}
}

// initErr 契约：建档失败不报工具错误，Finalize 上抛错误进 data["spool_error"]。
func TestBashOutputSpoolFinalizeInitError(t *testing.T) {
	tmp := t.TempDir()
	blocker := filepath.Join(tmp, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}

	spool := newBashOutputSpool(10, blocker)
	if spool.initErr == nil {
		t.Fatal("expected initErr when session dir is not a directory")
	}
	if spool.stdoutFile != nil || spool.stderrFile != nil {
		t.Fatal("expected no temp files on init error")
	}
	if _, _, err := spool.Finalize(); err == nil {
		t.Fatal("expected finalize error to surface initErr")
	}
}

// Append 供 StreamExecute 逐行写入：直写临时文件，Finalize 语义与直写路径一致。
func TestBashOutputSpoolAppendWritesFiles(t *testing.T) {
	spool := newBashOutputSpool(3, t.TempDir())
	if err := spool.Append("hello", false); err != nil {
		t.Fatalf("append stdout: %v", err)
	}
	if err := spool.Append("oops", true); err != nil {
		t.Fatalf("append stderr: %v", err)
	}

	out, path, err := spool.Finalize()
	if err != nil {
		t.Fatalf("finalize: %v", err)
	}
	if path == "" || !strings.Contains(out, "Output saved") {
		t.Fatalf("expected persisted reference, got out=%q path=%q", out, path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	if string(data) != "hello\noops" {
		t.Fatalf("unexpected content %q", string(data))
	}
}

func assertNoTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") {
			t.Fatalf("temp file left behind: %s", entry.Name())
		}
	}
}
