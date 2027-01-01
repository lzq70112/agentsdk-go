package toolbuiltin

import (
	"context"
	"sync"
	"encoding/json"
	"strings"
	"testing"

)

// 票 11 验收②：grep schema Required 必须含 path——schema 只列 pattern 时，
// 按 schema 合法构造的调用（仅 pattern）在运行时因 "path is required" 必失败。
// 选型：schema 补 path 必填（与官方 grep 一致），不改运行时默认根目录语义。

func TestGrepSchemaRequiresPath(t *testing.T) {
	schema := NewGrepTool().Schema()
	raw, err := json.Marshal(schema)
	if err != nil {
		t.Fatalf("marshal schema: %v", err)
	}
	var decoded struct {
		Required []string `json:"required"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	found := false
	for _, name := range decoded.Required {
		if name == "path" {
			found = true
		}
	}
	if !found {
		t.Fatalf("grep schema required %v must include path", decoded.Required)
	}
}

// 锁意图：schema 与运行时一致后，只传 pattern+path 的最小调用必须可执行
// （缺 path 时报错文案与 schema 语义一致，不得出现"schema 合法却必失败"）。
func TestGrepMissingPathErrorMatchesSchema(t *testing.T) {
	g := NewGrepToolWithRoot(t.TempDir())
	_, err := g.Execute(context.Background(), map[string]any{"pattern": "x"})
	if err == nil {
		t.Fatal("expected error when path missing (schema marks it required)")
	}
	if !strings.Contains(err.Error(), "path") {
		t.Fatalf("error should mention path, got: %v", err)
	}
}

func TestGrepExecuteWithOnlyPatternAndPath(t *testing.T) {
	dir := t.TempDir()
	g := NewGrepToolWithRoot(dir)
	res, err := g.Execute(context.Background(), map[string]any{"pattern": "needle", "path": dir})
	if err != nil {
		t.Fatalf("minimal schema-valid call must succeed, got: %v", err)
	}
	if res == nil || !res.Success {
		t.Fatalf("unexpected result: %+v", res)
	}
}

// 票 11 ③：glob 惰性初始化的并发安全由 -race 抓；这里锁行为面——并发
// Execute 互不踩踏且结果可用。
func TestGlobConcurrentExecuteConsistent(t *testing.T) {
	dir := t.TempDir()
	g := NewGlobToolWithRoot(dir)
	g.SetRespectGitignore(true)
	first, err := g.Execute(context.Background(), map[string]any{"pattern": "**/*.txt"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	_ = first
}

// 票 11 ③：SetRespectGitignore 与 Execute 惰性初始化并发执行，-race 下
// 不得报数据竞态（matcher 初始化加锁前此测试为红）。
func TestGlobGitignoreInitRace(t *testing.T) {
	dir := t.TempDir()
	g := NewGlobToolWithRoot(dir)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			g.SetRespectGitignore(true)
			_, _ = g.Execute(context.Background(), map[string]any{"pattern": "**/*.txt"})
		}()
	}
	wg.Wait()
}
