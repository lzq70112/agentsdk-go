package tool

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"
)

// 票 17 ④：applyOutputLimit 字节截断不得切断多字节 UTF-8 字符（GA-S4-04）。
func TestApplyOutputLimitTicket17UTF8Boundary(t *testing.T) {
	tool := &stubTool{name: "limited"}
	// "汉" 占 3 字节；limit=4 落在第 2 个汉字中间，旧实现会切出半个字符。
	res := &ToolResult{Output: "汉汉汉"}
	applyOutputLimit(tool, res, 4)
	if !utf8.ValidString(res.Output) {
		t.Fatalf("output truncated mid-rune: %q", res.Output)
	}
	// 前缀应保留完整的前导字节序列（limit=4 → 回退到 3）。
	if !strings.HasPrefix(res.Output, "汉") {
		t.Fatalf("unexpected output prefix: %q", res.Output)
	}
	if !strings.Contains(res.Output, "truncated") {
		t.Fatalf("missing truncation notice: %q", res.Output)
	}
}

// 票 17 ③：ExecuteAll 注释与行为一致性——只有启动前已取消的 ctx 会带
// ctx.Err() 跳过，运行中的调用不被中途取消。这里验证启动前取消路径。
func TestExecuteAllTicket17PreCancelledContext(t *testing.T) {
	exec := NewExecutor(nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	results := exec.ExecuteAll(ctx, []Call{{Name: "noop"}})
	if len(results) != 1 {
		t.Fatalf("len(results)=%d", len(results))
	}
	if results[0].Err == nil || !strings.Contains(results[0].Err.Error(), "canceled") {
		t.Fatalf("expected context canceled error, got %v", results[0].Err)
	}
}
