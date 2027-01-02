package api

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/hooks"
	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
	toolbuiltin "github.com/lzq70112/agentsdk-go/pkg/tool/builtin"
)

var (
	_ = os.WriteFile
	_ = filepath.Join
	_ = toolbuiltin.NewReadToolWithRoot
	_ = hooks.NewExecutor
)

// 残留收口票 06：sessionAllowRulesFor 回合级 memo（GB-402）+ override 三态
//（B-DEF-20）。意图锁定：memo 锁「回合粒度共享一次解析」（磁盘读/宿主回调
// 每回合恰一次，promote 即时生效语义的粒度就是回合）；override 锁「只紧不
// 松 + deny 永不受 allow 信号影响」。

// stubAllowReloader 是可计数的 settingsAllowReloadFn 桩（真实 reloader 语义
// 已在 settings_bridge 层验证，这里只数读次数）。
type stubAllowReloader struct {
	reads atomic.Int64
	comp  []allowRule
	unenf []string
}

func (s *stubAllowReloader) currentAllowRules() ([]allowRule, []string) {
	s.reads.Add(1)
	return s.comp, s.unenf
}


// nonReadOnlyTool 是非只读桩工具（MetadataProvider：IsReadOnly=false）——
// mode 矩阵下非只读在默认档转审批，allow 未命中即拒，可区分 allow 放行面。
type nonReadOnlyTool struct{ calls int }

func (e *nonReadOnlyTool) Name() string        { return "echo" }
func (e *nonReadOnlyTool) Description() string { return "echo text (non-readonly stub)" }
func (e *nonReadOnlyTool) Schema() *tool.JSONSchema {
	return &tool.JSONSchema{Type: "object"}
}
func (e *nonReadOnlyTool) Metadata() tool.Metadata {
	return tool.Metadata{IsReadOnly: false, IsDestructive: false, IsConcurrencySafe: false}
}
func (e *nonReadOnlyTool) Execute(ctx context.Context, params map[string]interface{}) (*tool.ToolResult, error) {
	e.calls++
	return &tool.ToolResult{Output: "ok"}, nil
}

// memo：同一回合（同一 executor 实例）N 次工具调用，磁盘读与宿主回调各恰
// 一次。修复前每次 execute 都现读磁盘 + 现调回调（红）。
func TestSessionAllowRulesForMemoizedPerTurn(t *testing.T) {
	rel := &stubAllowReloader{comp: compileAllowForTest(t, []string{"Echo"})}
	var hostCalls atomic.Int64
	rtExec := &runtimeToolExecutor{
		executor:              func() *tool.Executor { reg := tool.NewRegistry(); if err := reg.Register(&nonReadOnlyTool{}); err != nil { t.Fatal(err) }; return tool.NewExecutor(reg, nil) }(),
		history:               message.NewHistory(),
		sessionID:             "s-memo",
		root:                  t.TempDir(),
		host:                  "localhost",
		sessionAllowRulesFn:   func(string) []string { hostCalls.Add(1); return nil },
		settingsAllowReloadFn: rel.currentAllowRules,
	}
	for i := 0; i < 5; i++ {
		call := model.ToolCall{ID: "c-memo", Name: "echo", Arguments: map[string]any{"text": "hi"}}
		if _, err := rtExec.Execute(context.Background(), call); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if got := rel.reads.Load(); got != 1 {
		t.Fatalf("同回合5次工具调用磁盘allow面必须只读1次（回合级memo，promote语义粒度=回合），got %d reads", got)
	}
	if got := hostCalls.Load(); got != 1 {
		t.Fatalf("同回合5次工具调用宿主回调必须只调1次，got %d calls", got)
	}
}

// 新回合 = 新 executor 实例（runtime_internal 每 Run 重建），memo 不得跨回合：
// 规则变化下一回合必须重新解析（promote/删规则「下一回合即生效」语义）。
func TestSessionAllowMemoDoesNotSpanTurns(t *testing.T) {
	rel := &stubAllowReloader{comp: compileAllowForTest(t, []string{"Echo"})}
	rtExec := &runtimeToolExecutor{
		executor:              func() *tool.Executor { reg := tool.NewRegistry(); if err := reg.Register(&nonReadOnlyTool{}); err != nil { t.Fatal(err) }; return tool.NewExecutor(reg, nil) }(),
		history:               message.NewHistory(),
		sessionID:             "s-memo",
		root:                  t.TempDir(),
		host:                  "localhost",
		settingsAllowReloadFn: rel.currentAllowRules,
	}
	call := model.ToolCall{ID: "c1", Name: "echo", Arguments: map[string]any{"text": "hi"}}
	if _, err := rtExec.Execute(context.Background(), call); err != nil {
		t.Fatal(err)
	}
	// 模拟下一回合：executor 重建（新实例），缓存随实例归零。
	next := *rtExec
	next.sessionAllowMemo = nil
	if _, err := next.Execute(context.Background(), call); err != nil {
		t.Fatal(err)
	}
	if got := rel.reads.Load(); got != 2 {
		t.Fatalf("下一回合必须重新解析磁盘面（promote/删规则下一回合即生效），got %d reads, want 2", got)
	}
}

// restrict：会话回调删掉规则后，allow 面收窄到 会话规则 ∩ 静态面——静态面的
// Echo 不再放行（无审批桥即拒）。
func TestOverrideRestrictNarrowsToIntersection(t *testing.T) {
	reg := tool.NewRegistry()
	if err := reg.Register(&nonReadOnlyTool{}); err != nil {
		t.Fatal(err)
	}
	rtExec := &runtimeToolExecutor{
		executor:              tool.NewExecutor(reg, nil),
		history:               message.NewHistory(),
		sessionID:             "s-restrict",
		permMode:              "askBeforeRunningTools",
		root:                  t.TempDir(),
		host:                  "localhost",
		allowRules:            compileAllowForTest(t, []string{"Echo"}),
		sessionAllowRulesFn:   func(string) []string { return nil },
		sessionAllowOverride:  func(string) string { return "restrict" },
		settingsAllowReloadFn: (&stubAllowReloader{comp: compileAllowForTest(t, []string{"Echo"})}).currentAllowRules,
	}
	call := model.ToolCall{ID: "c-r", Name: "echo", Arguments: map[string]any{"text": "hi"}}
	if _, err := rtExec.Execute(context.Background(), call); err == nil {
		t.Fatal("restrict模式下会话规则为空时，allow面必须收窄到交集=空（静态Echo不得继续放行，宿主收权必须生效）")
	}
}

// restrict 交集非空：静态与会话共有的规则仍放行（只紧不松的上界是交集）。
func TestOverrideRestrictKeepsSharedRules(t *testing.T) {
	reg := tool.NewRegistry()
	if err := reg.Register(&nonReadOnlyTool{}); err != nil {
		t.Fatal(err)
	}
	rtExec := &runtimeToolExecutor{
		executor:              tool.NewExecutor(reg, nil),
		history:               message.NewHistory(),
		sessionID:             "s-restrict2",
		permMode:              "askBeforeRunningTools",
		root:                  t.TempDir(),
		host:                  "localhost",
		allowRules:            compileAllowForTest(t, []string{"Echo"}),
		sessionAllowRulesFn:   func(string) []string { return []string{"Echo"} },
		sessionAllowOverride:  func(string) string { return "restrict" },
		settingsAllowReloadFn: (&stubAllowReloader{}).currentAllowRules,
	}
	call := model.ToolCall{ID: "c-r2", Name: "echo", Arguments: map[string]any{"text": "hi"}}
	if _, err := rtExec.Execute(context.Background(), call); err != nil {
		t.Fatalf("restrict模式下会话与静态共有的规则必须仍放行（交集语义），got err=%v", err)
	}
}

// replace：仅会话规则放行，静态面（含磁盘面）规则全部失效。
func TestOverrideReplaceIgnoresStaticAndDisk(t *testing.T) {
	reg := tool.NewRegistry()
	if err := reg.Register(&nonReadOnlyTool{}); err != nil {
		t.Fatal(err)
	}
	rtExec := &runtimeToolExecutor{
		executor:              tool.NewExecutor(reg, nil),
		history:               message.NewHistory(),
		sessionID:             "s-replace",
		permMode:              "askBeforeRunningTools",
		root:                  t.TempDir(),
		host:                  "localhost",
		allowRules:            compileAllowForTest(t, []string{"Echo"}),
		sessionAllowRulesFn:   func(string) []string { return []string{"Bash(ls:*)"} },
		sessionAllowOverride:  func(string) string { return "replace" },
		settingsAllowReloadFn: (&stubAllowReloader{comp: compileAllowForTest(t, []string{"Echo"})}).currentAllowRules,
	}
	call := model.ToolCall{ID: "c-p", Name: "echo", Arguments: map[string]any{"text": "hi"}}
	if _, err := rtExec.Execute(context.Background(), call); err == nil {
		t.Fatal("replace模式下静态面Echo不得放行（宿主完全接管allow面）")
	}
}

// deny 永不受 allow 信号影响：两模式下 deny 命中一律拒绝（评估顺序 deny →
// allow 不变，allow 不可解除 deny）。
func TestOverrideModesNeverNarrowDeny(t *testing.T) {
	for _, mode := range []string{"restrict", "replace"} {
		reg := tool.NewRegistry()
		if err := reg.Register(&nonReadOnlyTool{}); err != nil {
			t.Fatal(err)
		}
		rtExec := &runtimeToolExecutor{
			executor:              tool.NewExecutor(reg, nil),
			history:               message.NewHistory(),
			sessionID:             "s-deny-" + mode,
			root:                  t.TempDir(),
			host:                  "localhost",
			deny:                  compileDenyForTest(t, []string{"Echo"}),
			sessionAllowRulesFn:   func(string) []string { return []string{"Echo"} },
			sessionAllowOverride:  func(string) string { return mode },
			settingsAllowReloadFn: (&stubAllowReloader{}).currentAllowRules,
		}
		call := model.ToolCall{ID: "c-d", Name: "echo", Arguments: map[string]any{"text": "hi"}}
		_, err := rtExec.Execute(context.Background(), call)
		if !errors.Is(err, ErrToolUseDenied) {
			t.Fatalf("mode=%s: deny命中必须恒拒（deny不受allow覆盖信号影响），got err=%v", mode, err)
		}
	}
}

// nil override：行为与现状逐字节一致（并集语义回归）。既有票 06 用例
//（TestHookUpdatedInputRecheckedAgainstDeny/Guard、TestExplicitEmptyWhitelist
// DeniesAll、TestCoversRuleOnDiskLoadFailureTakesOver）同批覆盖 promote/覆盖
// 复检/空白名单路径。
func TestOverrideNilKeepsUnionSemantics(t *testing.T) {
	reg := tool.NewRegistry()
	if err := reg.Register(&nonReadOnlyTool{}); err != nil {
		t.Fatal(err)
	}
	rtExec := &runtimeToolExecutor{
		executor:              tool.NewExecutor(reg, nil),
		history:               message.NewHistory(),
		sessionID:             "s-nil",
		permMode:              "askBeforeRunningTools",
		root:                  t.TempDir(),
		host:                  "localhost",
		allowRules:            nil,
		sessionAllowRulesFn:   func(string) []string { return []string{"Echo"} },
		sessionAllowOverride:  nil,
		settingsAllowReloadFn: (&stubAllowReloader{}).currentAllowRules,
	}
	call := model.ToolCall{ID: "c-n", Name: "echo", Arguments: map[string]any{"text": "hi"}}
	if _, err := rtExec.Execute(context.Background(), call); err != nil {
		t.Fatalf("nil override必须保持现状并集语义（会话规则放行），got err=%v", err)
	}
}

// override 返回未知档位（如拼写错 "resrict"；大小写变体 RESTRICT 经归一
// 属合法 restrict，不在此列）：按 ""（并集现状）处理并告警，不静默当成
// restrict/replace（收权是安全敏感动作，拼错档位名静默放大会造成虚假收权）。
func TestOverrideUnknownValueFallsBackToUnion(t *testing.T) {
	var lines []string
	restore := captureRuntimeLogger(t, &lines)
	defer restore()
	reg := tool.NewRegistry()
	if err := reg.Register(&nonReadOnlyTool{}); err != nil {
		t.Fatal(err)
	}
	rtExec := &runtimeToolExecutor{
		executor:              tool.NewExecutor(reg, nil),
		history:               message.NewHistory(),
		sessionID:             "s-unk",
		root:                  t.TempDir(),
		host:                  "localhost",
		allowRules:            compileAllowForTest(t, []string{"Echo"}),
		sessionAllowRulesFn:   func(string) []string { return nil },
		sessionAllowOverride:  func(string) string { return "resrict" },
		settingsAllowReloadFn: (&stubAllowReloader{}).currentAllowRules,
	}
	_, _ = rtExec.sessionAllowRulesFor()
	found := false
	for _, l := range lines {
		if strings.Contains(l, "session allow override") && strings.Contains(l, "resrict") {
			found = true
		}
	}
	if !found {
		t.Fatalf("未知override值必须告警，lines=%v", lines)
	}
}

// --- 测试辅助（compileAllowForTest 本文件私有；compileDenyForTest/guardForTest
// 复用 perm_chain_ticket06_test.go） ---

func compileAllowForTest(t *testing.T, rules []string) []allowRule {
	t.Helper()
	compiled, unenf := compileAllowRules(rules)
	if len(unenf) > 0 {
		t.Fatalf("test allow rules unenforceable: %v", unenf)
	}
	return compiled
}
