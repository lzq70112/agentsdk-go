package api

import (
	"context"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/config"
	"github.com/lzq70112/agentsdk-go/pkg/model"
)

// TestAllowRuleFourFormsFreeApproval 验收核心：四形态 allow 规则命中即免审批
// 直通（default 模式下 bash 本应转审批），不命中仍转审批。
func TestAllowRuleFourFormsFreeApproval(t *testing.T) {
	cases := []struct {
		name string
		rule string
		tool string
		cmd  string
		free bool
	}{
		{"prefix", "Bash(git:*)", "bash", "git status", true},
		{"exact", "Bash(docker ps)", "bash", "docker ps", true},
		{"wildcard", "Bash(docker * ps)", "bash", "docker compose ps", true},
		{"domain", "WebFetch(example.com)", "webfetch", "https://example.com/x", true},
		{"prefix miss", "Bash(git:*)", "bash", "curl evil", false},
		{"exact miss", "Bash(docker ps)", "bash", "docker ps -a", false},
		{"wildcard miss", "Bash(docker * ps)", "bash", "docker ps", false},
		{"domain miss", "WebFetch(example.com)", "webfetch", "https://evil.com/x", false},
	}
	for _, tc := range cases {
		compiled, unenforceable := compileAllowRules([]string{tc.rule})
		if len(unenforceable) != 0 {
			t.Fatalf("%s: rule should be enforceable: %v", tc.name, unenforceable)
		}
		if _, hit := matchAllow(compiled, tc.tool, map[string]any{"command": tc.cmd, "url": tc.cmd}, ""); hit != tc.free {
			t.Errorf("%s: rule %q cmd %q hit=%v want %v", tc.name, tc.rule, tc.cmd, hit, tc.free)
		}
	}
}

// TestAllowBareToolName 裸工具名规则免审批该工具；非 bash/webfetch/文件工具
// 的 selector 规则归 unenforceable（与 deny 同款口径）。Read 路径规则（票 03）
// 已可执行，编译为 file-path allow 规则。
func TestAllowBareToolName(t *testing.T) {
	compiled, unenforceable := compileAllowRules([]string{"Bash", "Read(~/.ssh/**)", "Bash(ssh"})
	if len(compiled) != 2 || compiled[0].kind != allowBare {
		t.Fatalf("expected 2 compiled rules, got %+v / unenforceable %v", compiled, unenforceable)
	}
	if compiled[1].kind != allowFilePath {
		t.Errorf("Read(~/.ssh/**) should compile as file-path rule, got kind=%d", compiled[1].kind)
	}
	if len(unenforceable) != 1 || unenforceable[0] != "Bash(ssh" {
		t.Fatalf("malformed selector must stay unenforceable: %v", unenforceable)
	}
	if _, hit := matchAllow(compiled, "bash", nil, ""); !hit {
		t.Fatal("bare Bash rule must allow bash tool calls")
	}
	if _, hit := matchAllow(compiled, "write", nil, ""); hit {
		t.Fatal("bare Bash rule must not allow write tool")
	}
}

// TestAllowWebFetchDomain 域名规则匹配 URL host（含 *.example.com 通配）。
func TestAllowWebFetchDomain(t *testing.T) {
	compiled, unenforceable := compileAllowRules([]string{"WebFetch(*.example.com)", "WebFetch(https://bad)"})
	if len(unenforceable) != 1 {
		t.Fatalf("URL-form target must be unenforceable: %v", unenforceable)
	}
	hits := []string{"https://api.example.com/v1", "https://www.example.com/"}
	for _, u := range hits {
		if _, ok := matchAllow(compiled, "webfetch", map[string]any{"url": u}, ""); !ok {
			t.Errorf("domain rule should allow %q", u)
		}
	}
	if _, ok := matchAllow(compiled, "webfetch", map[string]any{"url": "https://example.org/"}, ""); ok {
		t.Error("domain rule must not allow other hosts")
	}
}

// TestAllowCompoundCommandRequiresAllSegments allow 语义与 deny 反向：复合命令
// 全部段命中才放行，任一段不命中不放行（deny 是任一段命中即拒）。
func TestAllowCompoundCommandRequiresAllSegments(t *testing.T) {
	compiled, _ := compileAllowRules([]string{"Bash(echo:*)"})
	// 单段命中：放行。
	if _, ok := matchAllow(compiled, "bash", map[string]any{"command": "echo hi"}, ""); !ok {
		t.Fatal("single matching segment should allow")
	}
	// 复合命令一段命中一段不命中：不放行（echo ok && curl evil 不能借 echo 放行）。
	if _, ok := matchAllow(compiled, "bash", map[string]any{"command": "echo ok && curl evil"}, ""); ok {
		t.Fatal("compound command with a non-matching segment must not be allowed")
	}
	// 全段命中：放行。
	if _, ok := matchAllow(compiled, "bash", map[string]any{"command": "echo a && echo b"}, ""); !ok {
		t.Fatal("compound command with all segments matching should allow")
	}
}

// TestSettingsAllowCompiledAtRuntime 验收「settings.Permissions.Allow 运行期
// 真正生效」：SettingsOverrides 配 Allow 规则后，default 模式下命中命令免审批。
func TestSettingsAllowCompiledAtRuntime(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{responses: []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "call-1", Name: "bash", Arguments: map[string]any{"command": "git push origin main"},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: "done"}, StopReason: "end_turn"},
	}}
	rt, err := New(ctx, Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "main",
		EnabledBuiltinTools: []string{"bash"},
		SettingsOverrides: &config.Settings{
			Permissions: &config.PermissionsConfig{
				DefaultMode: "askBeforeRunningTools",
				Allow:       []string{"Bash(git:*)"},
			},
		},
		AutoCompact: CompactConfig{Enabled: false},
	})
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	defer rt.Close()
	if _, err := rt.Run(ctx, Request{SessionID: "s-allow", Prompt: "看下 git 状态"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	for _, call := range mm.calls {
		for _, msg := range call.Messages {
			if msg.Role != "tool" {
				continue
			}
			for _, tc := range msg.ToolCalls {
				if tc.Name == "bash" && strings.Contains(tc.Result, "approval") {
					t.Fatalf("allow rule must bypass approval in default mode, got: %s", tc.Result)
				}
			}
		}
	}
}

// TestDenyWinsOverAllow 验收 deny 恒赢：同一命令 deny 与 allow 同时命中时
// deny 赢——档位/allow 不可解除 deny。
func TestDenyWinsOverAllow(t *testing.T) {
	compiledAllow, _ := compileAllowRules([]string{"Bash(ssh:*)"})
	compiledDeny, _ := compileDenyRules([]string{"Bash(ssh:*)"})
	cmd := map[string]any{"command": "ssh host hostname"}
	if _, hit := matchDeny(compiledDeny, "bash", cmd, ""); !hit {
		t.Fatal("deny must hit")
	}
	if _, hit := matchAllow(compiledAllow, "bash", cmd, ""); !hit {
		t.Fatal("allow must also hit (conflict scenario)")
	}
	// executor 评估顺序测试：完整链路走 TestDenyWinsOverAllowEndToEnd。
}

// TestDenyWinsOverAllowEndToEnd 完整链路：settings 同时配 deny+allow 命中同一
// 命令，default 模式下仍被拒（deny 先于 allow 评估）。
func TestDenyWinsOverAllowEndToEnd(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{responses: []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "call-1", Name: "bash", Arguments: map[string]any{"command": "ssh host hostname"},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: "done"}, StopReason: "end_turn"},
	}}
	rt, err := New(ctx, Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "main",
		EnabledBuiltinTools: []string{"bash"},
		SettingsOverrides: &config.Settings{
			Permissions: &config.PermissionsConfig{
				DefaultMode: "askBeforeRunningTools",
				Deny:        []string{"Bash(ssh:*)"},
				Allow:       []string{"Bash(ssh:*)"},
			},
		},
		AutoCompact: CompactConfig{Enabled: false},
	})
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	defer rt.Close()
	if _, err := rt.Run(ctx, Request{SessionID: "s-conflict", Prompt: "连服务器"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	denied := false
	for _, call := range mm.calls {
		for _, msg := range call.Messages {
			if msg.Role != "tool" {
				continue
			}
			for _, tc := range msg.ToolCalls {
				if tc.Name == "bash" && strings.Contains(tc.Result, "denied by permissions.deny rule") {
					denied = true
				}
			}
		}
	}
	if !denied {
		t.Fatal("deny must win over allow when both match")
	}
}

// TestAllowDoesNotBypassPlanReadOnlyGate 用户拍板修正（票 01 续）：allow 只
// 免审批、不绕 plan 只读门——plan 模式下 allow 命中的写类命令仍被 plan 拒绝
//（对齐 Claude Code 官方：plan 模式只读计划）。
func TestAllowDoesNotBypassPlanReadOnlyGate(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{responses: []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "call-1", Name: "bash", Arguments: map[string]any{"command": "git push origin main"},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: "done"}, StopReason: "end_turn"},
	}}
	rt, err := New(ctx, Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "main",
		EnabledBuiltinTools: []string{"bash"},
		SettingsOverrides: &config.Settings{
			Permissions: &config.PermissionsConfig{
				DefaultMode: "plan",
				Allow:       []string{"Bash(git:*)"},
			},
		},
		AutoCompact: CompactConfig{Enabled: false},
	})
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	defer rt.Close()
	if _, err := rt.Run(ctx, Request{SessionID: "s-plan-allow", Prompt: "查下 git 状态"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	denied := false
	for _, call := range mm.calls {
		for _, msg := range call.Messages {
			if msg.Role != "tool" {
				continue
			}
			for _, tc := range msg.ToolCalls {
				if tc.Name == "bash" && strings.Contains(tc.Result, "not available in plan mode") {
					denied = true
				}
			}
		}
	}
	if !denied {
		t.Fatal("allow hit must not bypass the plan read-only gate")
	}
}
