package api

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// 票 05（gap-fix #13）execute() 接线集成测试：ask 消费点在 allow 评估之后
//（deny 已先行短路），命中即转审批（heldDecision=needApproval + allowHit 清
// 零），优先级 deny > ask > allow。

// stubAskReloader 是 settingsAllowReloadFn 桩：供 askRulesFor 无法经真实
// reloader 的测试注入 ask 面（askRulesFor 只消费 settingsAllowReload 字段，
// 函数形不承载 ask——测试用磁盘源桩经 newSettingsAllowReloader 等价覆盖）。
// 这里直接用真实 reloader 指向临时 settings.json（与 askRulesFor 单测同口径），
// 保证接线测的是生产路径。

func askWiringExecutor(t *testing.T, askRulesJSON string, approval func(sessionID, toolName string, params map[string]any) (bool, error)) *runtimeToolExecutor {
	t.Helper()
	r := newAskReloaderForTest(t, askRulesJSON)
	reg := tool.NewRegistry()
	if err := reg.Register(&nonReadOnlyTool{}); err != nil {
		t.Fatal(err)
	}
	return &runtimeToolExecutor{
		executor:            tool.NewExecutor(reg, nil),
		history:             message.NewHistory(),
		sessionID:           "s-ask",
		root:                t.TempDir(),
		host:                "localhost",
		settingsAllowReload: r,
		approval:            approval,
	}
}

func runAskCall(t *testing.T, exec *runtimeToolExecutor) (*tool.CallResult, error) {
	t.Helper()
	return exec.Execute(context.Background(), model.ToolCall{
		ID: "c-ask", Name: "echo", Arguments: map[string]any{"text": "hi"},
	})
}

// TestAskRuleHitForcesApproval：ask 规则命中 → 走审批桥；桥批准后执行成功。
// 修复前 settings.ask 静默不生效（直通执行）。
func TestAskRuleHitForcesApproval(t *testing.T) {
	asked := false
	exec := askWiringExecutor(t, `{"permissions":{"ask":["Echo"]}}`,
		func(sessionID, toolName string, params map[string]any) (bool, error) {
			asked = true
			return true, nil
		})
	res, err := runAskCall(t, exec)
	if err != nil {
		t.Fatalf("approved ask should pass: %v", err)
	}
	if !asked {
		t.Fatalf("ask rule hit must route through the approval bridge; result: %v", res.Result.Output)
	}
}

// TestAskNotHitPassesUnderBypass：ask 不命中时既有链路不受影响
//（bypassPermissions 直通，无审批回调也不拒）。
func TestAskNotHitPassesUnderBypass(t *testing.T) {
	exec := askWiringExecutor(t, `{"permissions":{"ask":["Bash(git push:*)"]}}`, nil)
	exec.permMode = "bypassPermissions"
	if _, err := runAskCall(t, exec); err != nil {
		t.Fatalf("ask not hit should take the existing (pass) path: %v", err)
	}
}

// TestDenyBeatsAsk：deny 与 ask 并存且都命中 → deny 赢（前置短路拒绝，
// 审批桥永不被调用）。
func TestDenyBeatsAsk(t *testing.T) {
	asked := false
	r := newAskReloaderForTest(t, `{"permissions":{"ask":["Echo"],"deny":["Echo"]}}`)
	reg := tool.NewRegistry()
	if err := reg.Register(&nonReadOnlyTool{}); err != nil {
		t.Fatal(err)
	}
	// deny 规则面经 executor 的 deny 字段（New 期编译口径）。
	deny, unenf := compileDenyRules([]string{"Echo"})
	if len(unenf) != 0 {
		t.Fatalf("unexpected unenforceable: %v", unenf)
	}
	exec := &runtimeToolExecutor{
		executor:            tool.NewExecutor(reg, nil),
		history:             message.NewHistory(),
		sessionID:           "s-deny-ask",
		root:                t.TempDir(),
		host:                "localhost",
		deny:                deny,
		settingsAllowReload: r,
		approval: func(sessionID, toolName string, params map[string]any) (bool, error) {
			asked = true
			return true, nil
		},
	}
	_, err := runAskCall(t, exec)
	if !errors.Is(err, ErrToolUseDenied) {
		t.Fatalf("deny must win over ask: %v", err)
	}
	if asked {
		t.Fatal("approval bridge must not be invoked when deny hits first")
	}
}

// TestAllowCannotOverrideAsk：ask 与 allow 并存且都命中 → 审批赢（allowHit
// 被 ask 命中清零，needApproval 不被 allow 豁免；桥批准才执行）。
func TestAllowCannotOverrideAsk(t *testing.T) {
	asked := false
	approved := false
	r := newAskReloaderForTest(t, `{"permissions":{"ask":["Echo"]}}`)
	reg := tool.NewRegistry()
	if err := reg.Register(&nonReadOnlyTool{}); err != nil {
		t.Fatal(err)
	}
	allow, unenf := compileAllowRules([]string{"Echo"})
	if len(unenf) != 0 {
		t.Fatalf("unexpected unenforceable: %v", unenf)
	}
	exec := &runtimeToolExecutor{
		executor:            tool.NewExecutor(reg, nil),
		history:             message.NewHistory(),
		sessionID:           "s-ask-allow",
		root:                t.TempDir(),
		host:                "localhost",
		allowRules:          allow,
		settingsAllowReload: r,
		approval: func(sessionID, toolName string, params map[string]any) (bool, error) {
			asked = true
			approved = true
			return true, nil
		},
	}
	if _, err := runAskCall(t, exec); err != nil {
		t.Fatalf("approved ask should execute: %v", err)
	}
	if !asked || !approved {
		t.Fatal("allow rule must not bypass the ask approval bridge")
	}
}

// TestAskUnapprovedRejected：ask 命中、桥拒绝 → 拒绝落 tool result。
func TestAskUnapprovedRejected(t *testing.T) {
	exec := askWiringExecutor(t, `{"permissions":{"ask":["Echo"]}}`,
		func(sessionID, toolName string, params map[string]any) (bool, error) {
			return false, nil
		})
	_, err := runAskCall(t, exec)
	if err == nil || !strings.Contains(err.Error(), "rejected by user") {
		t.Fatalf("unapproved ask should be rejected by user: %v", err)
	}
}

// newAskReloaderForTest 构造指向临时 settings.json 的真实 reloader（生产
// 现读路径），content 为 settings JSON 全文。
func newAskReloaderForTest(t *testing.T, content string) *settingsAllowReloader {
	t.Helper()
	root := t.TempDir()
	settingsPath := filepath.Join(root, ".agents", "settings.json")
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settingsPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return &settingsAllowReloader{settingsPath: settingsPath}
}
