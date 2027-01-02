package api

import (
	"context"
	"sync"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// gap-fix 回归修复：sessionAllowRulesFor 的惰性初始化（session_perm.go）在
// 并行工具批次下存在预存 data race——withoutHistory 克隆共享 sessionAllowMemo
// 指针字段，多 goroutine 并发执行「nil 检查 + 赋值」无同步。本测试在 -race
// 下复现修复前的竞态（多 goroutine 经共享克隆并发调 Execute → matchAllow
// 评估点 → sessionAllowRulesFor），并锁定修复后语义：memo 缓存结果一致
//（reloader 只读一次）。
func TestSessionAllowRulesForConcurrentNoRace(t *testing.T) {
	rel := &stubAllowReloader{comp: compileAllowForTest(t, []string{"Echo"})}
	reg := tool.NewRegistry()
	if err := reg.Register(&statelessEchoTool{}); err != nil {
		t.Fatal(err)
	}
	base := &runtimeToolExecutor{
		executor:              tool.NewExecutor(reg, nil),
		history:               message.NewHistory(),
		sessionID:             "s-race",
		root:                  t.TempDir(),
		host:                  "localhost",
		settingsAllowReloadFn: rel.currentAllowRules,
	}
	// withoutHistory 克隆共享 memo 指针（与 tool_concurrency 并行批次同构）。
	shared := base.withoutHistory()
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 8; j++ {
				call := model.ToolCall{ID: "c-race", Name: "echo", Arguments: map[string]any{"text": "hi"}}
				if _, err := shared.Execute(context.Background(), call); err != nil {
					t.Errorf("concurrent execute: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if got := rel.reads.Load(); got != 1 {
		t.Fatalf("同回合并发调用磁盘 allow 面必须只读 1 次（memo 语义不变），got %d", got)
	}
}

// memo 结果一致性：并发调用后与单线程首次计算结果一致。
func TestSessionAllowMemoConcurrentResultConsistent(t *testing.T) {
	rel := &stubAllowReloader{comp: compileAllowForTest(t, []string{"Echo"})}
	base := &runtimeToolExecutor{
		history:               message.NewHistory(),
		sessionID:             "s-race2",
		settingsAllowReloadFn: rel.currentAllowRules,
	}
	want, _ := base.sessionAllowRulesFor()
	shared := base.withoutHistory()
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, _ := shared.sessionAllowRulesFor()
			if len(got) != len(want) {
				t.Errorf("memo result inconsistent: got %d rules, want %d", len(got), len(want))
			}
		}()
	}
	wg.Wait()
	if got := rel.reads.Load(); got != 1 {
		t.Fatalf("reloader must be read exactly once, got %d", got)
	}
}

// statelessEchoTool 是无状态桩工具（nonReadOnlyTool.calls 自增计数在并发下
// 本身是 data race，不能用于 race 测试）：非只读元数据使 default 档下走
// 审批分支被拒，但 memo 评估点在 mode 之前已被并发触达，足以覆盖本测试目标。
type statelessEchoTool struct{}

func (t *statelessEchoTool) Name() string        { return "echo" }
func (t *statelessEchoTool) Description() string { return "stateless echo stub" }
func (t *statelessEchoTool) Schema() *tool.JSONSchema {
	return &tool.JSONSchema{Type: "object"}
}
func (t *statelessEchoTool) Metadata() tool.Metadata {
	return tool.Metadata{IsReadOnly: false}
}
func (t *statelessEchoTool) Execute(ctx context.Context, params map[string]interface{}) (*tool.ToolResult, error) {
	return &tool.ToolResult{Output: "ok"}, nil
}
