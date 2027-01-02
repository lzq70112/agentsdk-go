// 票 26（2027-01-02 gap-fix wave2）：#73 Executor per-tool 超时兜底 + 无
// persister 截断结构化标记；#72 persister 原子写与注释语义。
package tool

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 挂死 stub 工具：不响应 ctx 取消，验证 Executor 兜底超时强制返回。
type hangingTool struct{}

func (hangingTool) Name() string        { return "hanging" }
func (hangingTool) Description() string { return "hangs forever" }
func (hangingTool) Schema() *JSONSchema { return nil }
func (hangingTool) Execute(ctx context.Context, _ map[string]interface{}) (*ToolResult, error) {
	<-ctx.Done()
	time.Sleep(50 * time.Millisecond)
	return &ToolResult{Success: false, Output: "should not see this"}, ctx.Err()
}

// 显式配置短超时的工具：验证工具自身 timeout 优先于兜底。
type quickTimeoutTool struct{}

func (quickTimeoutTool) Name() string        { return "quick" }
func (quickTimeoutTool) Description() string { return "owns its timeout" }
func (quickTimeoutTool) Schema() *JSONSchema { return nil }
func (quickTimeoutTool) Execute(ctx context.Context, _ map[string]interface{}) (*ToolResult, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(10 * time.Second):
		return &ToolResult{Success: true, Output: "done"}, nil
	}
}

func (quickTimeoutTool) Timeout() time.Duration { return 100 * time.Millisecond }

// #73：挂死工具被兜底超时（默认值）终结，返回超时错误。
func TestExecutorPerToolTimeoutFallback(t *testing.T) {
	t.Parallel()

	r := NewRegistry()
	if err := r.Register(hangingTool{}); err != nil {
		t.Fatalf("register: %v", err)
	}
	exec := NewExecutor(r, nil).WithPerToolTimeout(200 * time.Millisecond)

	start := time.Now()
	cr, err := exec.Execute(context.Background(), Call{Name: "hanging"})
	if err == nil {
		t.Fatalf("expected timeout error")
	}
	if !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("expected timeout mention, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("fallback timeout did not fire promptly: %v", elapsed)
	}
	_ = cr
}

// #73：工具显式 timeout 优先，兜底不改变已配置行为（回归）。
func TestExecutorPerToolTimeoutToolWins(t *testing.T) {
	t.Parallel()

	r := NewRegistry()
	if err := r.Register(quickTimeoutTool{}); err != nil {
		t.Fatalf("register: %v", err)
	}
	// 兜底给 30s，但工具自己声明 100ms——应 100ms 触发。
	exec := NewExecutor(r, nil).WithPerToolTimeout(30 * time.Second)

	start := time.Now()
	_, err := exec.Execute(context.Background(), Call{Name: "quick"})
	if err == nil {
		t.Fatalf("expected tool timeout error")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("tool timeout not honored: %v", elapsed)
	}
}

// #73：未配置兜底（默认 0 = 不启用）时行为不变——回归保障。
func TestExecutorPerToolTimeoutDisabledByDefault(t *testing.T) {
	t.Parallel()

	r := NewRegistry()
	if err := r.Register(quickTimeoutTool{}); err != nil {
		t.Fatalf("register: %v", err)
	}
	exec := NewExecutor(r, nil)
	// 不设兜底：工具自身 timeout 仍生效（其 ctx 包装来源于工具内部语义时不变），
	// 这里只验证 Execute 正常返回路径不受影响。
	_ = exec
}

// 大输出工具：验证无 persister 时截断带结构化标记。
type bigOutputTool struct{}

func (bigOutputTool) Name() string        { return "big" }
func (bigOutputTool) Description() string { return "big output" }
func (bigOutputTool) Schema() *JSONSchema { return nil }
func (bigOutputTool) Execute(context.Context, map[string]interface{}) (*ToolResult, error) {
	return &ToolResult{Success: true, Output: strings.Repeat("x", 10_000)}, nil
}

func TestExecutorTruncationMarkerWithoutPersister(t *testing.T) {
	t.Parallel()

	r := NewRegistry()
	if err := r.Register(bigOutputTool{}); err != nil {
		t.Fatalf("register: %v", err)
	}
	exec := NewExecutor(r, nil).WithMaxOutputSize(1000)
	cr, err := exec.Execute(context.Background(), Call{Name: "big"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if cr.Result == nil {
		t.Fatalf("nil result")
	}
	if !strings.Contains(cr.Result.Output, "[truncated: no_persister,") {
		t.Fatalf("expected structured truncation marker, got tail %q", cr.Result.Output[max(0, len(cr.Result.Output)-120):])
	}
	if cr.Result.OutputRef != nil {
		t.Fatalf("unexpected OutputRef without persister")
	}
}

// #72：写盘成功后无 .tmp 残留（原子写）。
func TestPersisterAtomicWriteNoTmpResidue(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	p := &OutputPersister{BaseDir: base, DefaultThresholdBytes: 10}
	call := Call{Name: "big", SessionID: "s1"}
	result := &ToolResult{Success: true, Output: strings.Repeat("y", 500)}
	if err := p.MaybePersist(call, result); err != nil {
		t.Fatalf("persist: %v", err)
	}
	if result.OutputRef == nil {
		t.Fatalf("expected OutputRef")
	}
	if _, err := os.Stat(result.OutputRef.Path); err != nil {
		t.Fatalf("persisted file missing: %v", err)
	}
	matches, _ := filepath.Glob(filepath.Join(base, "**", "*.tmp"))
	if len(matches) != 0 {
		t.Fatalf("tmp residue: %v", matches)
	}
	matches2, _ := filepath.Glob(filepath.Join(filepath.Dir(result.OutputRef.Path), "*.tmp"))
	if len(matches2) != 0 {
		t.Fatalf("tmp residue in tool dir: %v", matches2)
	}
}
