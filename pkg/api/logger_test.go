package api

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestNewAPILoggerCreatesLogFile(t *testing.T) {
	dir := t.TempDir()
	cfg, err := newAPILogConfig(dir, false)
	if err != nil {
		t.Fatalf("newAPILogConfig: %v", err)
	}
	l := &apiLogger{}
	l.cfg.Store(cfg)
	l.printf("hello %s", "world")
	l.warnf("warning %d", 42)

	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(files) != 1 {
		t.Fatalf("expected one log file, got %d", len(files))
	}
	path := filepath.Join(dir, files[0].Name())
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	content := string(data)
	if !strings.Contains(content, "hello world") {
		t.Errorf("log missing printf message: %s", content)
	}
	if !strings.Contains(content, "warning 42") {
		t.Errorf("log missing warnf message: %s", content)
	}
}

func TestNewAPILoggerEmptyDir(t *testing.T) {
	cfg, err := newAPILogConfig("", false)
	if err != nil {
		t.Fatalf("newAPILogConfig: %v", err)
	}
	l := &apiLogger{}
	l.cfg.Store(cfg)
	l.printf("no file")
	l.warnf("still no file")
}

// TestInitRuntimeLogger_ConcurrentSwapIsRaceFree：并发 initRuntimeLogger
// 重配全局 logger（多 Runtime 并发构建的常态，-race 下必须干净）同时并发
// printf/warnf 读日志配置（对应票 2026-12-20-runtime-efficiency-15：
// logger.go 全局 race 治理）。语义契约保持「最后 init 获胜」。
func TestInitRuntimeLogger_ConcurrentSwapIsRaceFree(t *testing.T) {
	const goroutines = 8
	dirs := make([]string, goroutines)
	for i := range dirs {
		dirs[i] = t.TempDir()
	}

	var wg sync.WaitGroup
	for i := 0; i < goroutines; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				initRuntimeLogger(dirs[i], j%2 == 0)
			}
		}(i)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				runtimeLogger.printf("concurrent printf %d", j)
				runtimeLogger.warnf("concurrent warnf %d", j)
			}
		}()
	}
	wg.Wait()
}

// TestInitRuntimeLogger_LastInitWins：串行两次 init 指向不同目录，后一次
// 生效（锁定「最后写入者获胜」契约在治理后不回退）；init 失败（dir 非法）
// 时保留上一次成功配置（锁定失败路径不吞日志 sink）。
func TestInitRuntimeLogger_LastInitWins(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()

	initRuntimeLogger(dirA, false)
	runtimeLogger.printf("first in A")
	initRuntimeLogger(dirB, false)
	runtimeLogger.printf("second in B")

	assertLogFileContains(t, dirA, "first in A")
	assertLogFileContains(t, dirB, "second in B")
	// 最后 init 获胜：B 生效后 A 不再接收新日志。
	runtimeLogger.printf("third only in B")
	assertLogFileContains(t, dirB, "third only in B")

	// 失败路径：用已存在的普通文件当 dir 触发 MkdirAll 失败，保留 B 配置。
	blocker := filepath.Join(dirB, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	initRuntimeLogger(blocker, false)
	runtimeLogger.printf("kept in B after failed init")
	assertLogFileContains(t, dirB, "kept in B after failed init")
}

// assertLogFileContains 断言 dir 下当日日志文件包含 want（不存在即失败）。
func assertLogFileContains(t *testing.T, dir, want string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", dir, err)
	}
	var content string
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".log") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		content += string(data)
	}
	if !strings.Contains(content, want) {
		t.Errorf("log in %s missing %q, got: %s", dir, want, content)
	}
}

func TestSummarize(t *testing.T) {
	if got := summarize("body", "hi", 10); !strings.Contains(got, "body=2") {
		t.Errorf("unexpected summary for short text: %s", got)
	}
	long := strings.Repeat("a", 100)
	if got := summarize("body", long, 10); !strings.Contains(got, "body=100") {
		t.Errorf("unexpected summary for long text: %s", got)
	}
	if got := summarize("body", long, 10); strings.Contains(got, long) {
		t.Errorf("long text should be truncated: %s", got)
	}
}
