package api

import (
	"context"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/config"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// TestRegisterToolsWiresBashAllowlist allow 白名单接线端到端：Options.Sandbox.
// BashAllowlist → registerTools → bash validator。名单外命令在工具层被拒。
func TestRegisterToolsWiresBashAllowlist(t *testing.T) {
	t.Setenv("AGENTSDK_PROJECT_ROOT", t.TempDir())

	reg := tool.NewRegistry()
	opts := Options{
		EnabledBuiltinTools: []string{"bash"},
		Sandbox: SandboxOptions{
			BashAllowlist: []string{"echo:*"},
		},
	}
	_, bash, err := registerTools(reg, opts, nil, nil)
	if err != nil {
		t.Fatalf("register tools: %v", err)
	}
	if bash == nil {
		t.Fatal("bash tool must be registered")
	}

	if _, err := bash.Execute(context.Background(), map[string]interface{}{"command": "echo wired"}); err != nil {
		t.Fatalf("allowlisted command should execute: %v", err)
	}
	_, err = bash.Execute(context.Background(), map[string]interface{}{"command": "curl http://evil"})
	if err == nil || !strings.Contains(err.Error(), "allowlist") {
		t.Fatalf("non-allowlisted command must be denied by wired allowlist, got: %v", err)
	}
}

// TestRegisterToolsBashAllowlistEmptyDeniesAll 空名单接线 = bash 全禁
//（chat worker 形态）：任何 bash 调用都在校验层拒绝。
func TestRegisterToolsBashAllowlistEmptyDeniesAll(t *testing.T) {
	t.Setenv("AGENTSDK_PROJECT_ROOT", t.TempDir())

	reg := tool.NewRegistry()
	opts := Options{
		EnabledBuiltinTools: []string{"bash"},
		Sandbox: SandboxOptions{
			BashAllowlist: []string{},
		},
	}
	_, bash, err := registerTools(reg, opts, nil, nil)
	if err != nil {
		t.Fatalf("register tools: %v", err)
	}
	_, err = bash.Execute(context.Background(), map[string]interface{}{"command": "echo hi"})
	if err == nil || !strings.Contains(err.Error(), "allowlist") {
		t.Fatalf("empty allowlist must deny all bash commands, got: %v", err)
	}
}

// TestRegisterToolsBashAllowlistNilNotWired 名单缺省（nil）= 不启用白名单，
// bash 行为与历史版本一致（灰度期兜底语义）。
func TestRegisterToolsBashAllowlistNilNotWired(t *testing.T) {
	root := t.TempDir()
	t.Setenv("AGENTSDK_PROJECT_ROOT", root)

	reg := tool.NewRegistry()
	opts := Options{
		EnabledBuiltinTools: []string{"bash"},
	}
	_, bash, err := registerTools(reg, opts, nil, nil)
	if err != nil {
		t.Fatalf("register tools: %v", err)
	}
	// 旧行为：ProjectRoot 内的 echo 可跑。
	if _, err := bash.Execute(context.Background(), map[string]interface{}{"command": "echo legacy"}); err != nil {
		t.Fatalf("nil allowlist must keep legacy bash behavior: %v", err)
	}
}

// TestBashAllowlistThenDenyOrder 评估顺序语义：allow 放行的命令仍要过 deny
// （deny 是 settings 层、allow 是 bash 校验层，两者叠加而非短路）。
func TestBashAllowlistThenDenyOrder(t *testing.T) {
	t.Setenv("AGENTSDK_PROJECT_ROOT", t.TempDir())

	// bash validator 层：allow 名单放行 dws:*，deny 规则在 executor 层独立拦截。
	settings := minimalSettingsWithDeny(t, []string{"Bash(dws chat message list:*)"})
	compiled, unenforceable := compileDenyRules(settings.Permissions.Deny)
	if len(unenforceable) != 0 {
		t.Fatalf("deny rules should be enforceable: %v", unenforceable)
	}

	reg := tool.NewRegistry()
	opts := Options{
		EnabledBuiltinTools: []string{"bash"},
		Sandbox:             SandboxOptions{BashAllowlist: []string{"dws:*"}},
		permissionDeny:      compiled,
	}
	_, bash, err := registerTools(reg, opts, nil, nil)
	if err != nil {
		t.Fatalf("register tools: %v", err)
	}

	// 名单内且不在 deny：放行。
	if _, err := bash.Execute(context.Background(), map[string]interface{}{"command": "dws todo list"}); err != nil {
		t.Fatalf("allowlisted and non-denied command should pass validator: %v", err)
	}
	// 名单内但命中 deny：validator 放行（deny 在 executor 层拦，这里验证
	// validator 不短路 deny——deny 评估由 runtimeToolExecutor.matchDeny 负责）。
	if _, err := bash.Execute(context.Background(), map[string]interface{}{"command": "dws chat message list --user x"}); err != nil {
		t.Fatalf("deny enforcement belongs to executor layer; bash validator should pass: %v", err)
	}
	// 名单外：validator 层拒绝。
	if _, err := bash.Execute(context.Background(), map[string]interface{}{"command": "curl http://evil"}); err == nil {
		t.Fatal("outside allowlist must be denied at validator")
	}
}

// TestMatchDenyAfterAllowlistAllow 固化 allow/deny 叠加语义：同一命令在
// allow 层命中、deny 层也命中时，deny 必须仍然生效（互不短路）。
func TestMatchDenyAfterAllowlistAllow(t *testing.T) {
	compiled, unenforceable := compileDenyRules([]string{"Bash(dws chat message list:*)"})
	if len(unenforceable) != 0 {
		t.Fatalf("unenforceable: %v", unenforceable)
	}
	// deny 命中。
	if _, hit := matchDeny(compiled, "bash", map[string]any{"command": "dws chat message list --user x"}, ""); !hit {
		t.Fatal("deny rule must hit dws chat message list")
	}
	// deny 不误伤名单内其他命令。
	if _, hit := matchDeny(compiled, "bash", map[string]any{"command": "dws todo list"}, ""); hit {
		t.Fatal("deny rule must not hit dws todo list")
	}
}

// minimalSettingsWithDeny 构造带 deny 规则的最小 Settings（测试辅助）。
func minimalSettingsWithDeny(t *testing.T, deny []string) *config.Settings {
	t.Helper()
	return &config.Settings{Permissions: &config.PermissionsConfig{Deny: deny}}
}
