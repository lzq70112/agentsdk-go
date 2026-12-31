package api

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/config"
	"github.com/lzq70112/agentsdk-go/pkg/model"
)

// modeRun 驱动一个两轮会话：第一轮模型调用 toolName 工具，第二轮收尾。
// 返回第一轮工具调用对应的 tool result 文本（拒绝原因或执行输出）。
func modeRun(t *testing.T, toolName string, args map[string]any, mode string, extraDeny []string) string {
	t.Helper()
	ctx := context.Background()
	mm := &recordingMockModel{responses: []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "call-1", Name: toolName, Arguments: args,
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: "done"}, StopReason: "end_turn"},
	}}
	rt, err := New(ctx, Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "main",
		EnabledBuiltinTools: []string{"bash", "write", "edit", "read"},
		SettingsOverrides: &config.Settings{
			Permissions: &config.PermissionsConfig{DefaultMode: mode, Deny: extraDeny},
		},
		AutoCompact: CompactConfig{Enabled: false},
	})
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	defer rt.Close()

	if _, err := rt.Run(ctx, Request{SessionID: "s-mode-" + mode, Prompt: "go"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	for _, call := range mm.calls {
		for _, msg := range call.Messages {
			if msg.Role != "tool" {
				continue
			}
			for _, tc := range msg.ToolCalls {
				if tc.Name == toolName {
					return tc.Result
				}
			}
		}
	}
	t.Fatal("tool result not found in model requests")
	return ""
}

// TestPermissionModeDefaultHoldsWriteTools default 模式（askBeforeRunningTools）
// 下写类工具必须被拦（转审批/拒绝），不能像旧版那样仅校验不拦截。只读工具照常直通。
// 票 05 官方对齐：bash 只读命令集（echo/ls 等）在 default 档直通——官方
// Manual 档文档明言 "Claude still runs actions that need no approval in
// Manual mode, such as ... read-only Bash commands"；非只读命令（curl）仍拦。
func TestPermissionModeDefaultHoldsWriteTools(t *testing.T) {
	result := modeRun(t, "bash", map[string]any{"command": "curl https://example.com"}, "askBeforeRunningTools", nil)
	if !strings.Contains(result, "approval") || !strings.Contains(result, "askBeforeRunningTools") {
		t.Fatalf("default mode should hold non-readonly bash for approval, got: %s", result)
	}

	// 票 05 官方对齐：无害只读 bash 命令在 default 档直通（官方 Manual 档
	// 文档明言 read-only Bash commands 免审批）。
	free := modeRun(t, "bash", map[string]any{"command": "ls -la"}, "askBeforeRunningTools", nil)
	if strings.Contains(free, "denied") || strings.Contains(free, "approval") {
		t.Fatalf("default mode should pass read-only bash through, got: %s", free)
	}
}

// TestPermissionModeAcceptReadOnlyDeniesWrites acceptReadOnly 下写类工具一律拒绝。
// 这是票 09 plan mode 的等价承载：只读直通、写类全拒。票 05：只读 bash 命令
// （echo）同 read 工具待遇直通，非只读命令（curl）拒。
func TestPermissionModeAcceptReadOnlyDeniesWrites(t *testing.T) {
	result := modeRun(t, "bash", map[string]any{"command": "curl https://example.com"}, "acceptReadOnly", nil)
	if !strings.Contains(result, "denied") {
		t.Fatalf("acceptReadOnly should deny non-readonly bash, got: %s", result)
	}
}

// TestPermissionModeAcceptEditsAllowsEditButHoldsBash acceptEdits 下文件编辑类
// 直通，bash 等其余写类仍需审批。
func TestPermissionModeAcceptEditsAllowsEditButHoldsBash(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(path, []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	write := modeRun(t, "write", map[string]any{
		"file_path": filepath.Join(dir, "b.txt"), "content": "x",
	}, "acceptEdits", nil)
	if strings.Contains(write, "denied") || strings.Contains(write, "approval") {
		t.Fatalf("acceptEdits should let write through, got: %s", write)
	}

	bash := modeRun(t, "bash", map[string]any{"command": "curl https://example.com"}, "acceptEdits", nil)
	if !strings.Contains(bash, "approval") {
		t.Fatalf("acceptEdits should hold non-readonly bash for approval, got: %s", bash)
	}
}

// TestPermissionModeBypassEquivalentToLegacy bypassPermissions 必须与拦截机制
// 引入前行为等价：写类工具照常执行（回归保护）。
func TestPermissionModeBypassEquivalentToLegacy(t *testing.T) {
	dir := t.TempDir()
	result := modeRun(t, "write", map[string]any{
		"file_path": filepath.Join(dir, "c.txt"), "content": "x",
	}, "bypassPermissions", nil)
	if strings.Contains(result, "denied") || strings.Contains(result, "approval") {
		t.Fatalf("bypassPermissions must not hold tools, got: %s", result)
	}
}

// TestPermissionModeDenyWinsOverMode 优先级钉住：deny 命中直接拒，不走 mode
// 分支（acceptEdits 放行编辑也不救 deny 命中的 write）。
func TestPermissionModeDenyWinsOverMode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "d.txt")
	result := modeRun(t, "write", map[string]any{
		"file_path": path, "content": "x",
	}, "acceptEdits", []string{"Write"})
	if !strings.Contains(result, "denied by permissions.deny rule") {
		t.Fatalf("deny rule must win over acceptEdits mode, got: %s", result)
	}
}

// TestPermissionModeApprovalBridgeApproves 审批桥（票 02 通道）批准时放行：
// default 模式下 bash 本应被拦，宿主桥返回 approved=true 则执行成功。
func TestPermissionModeApprovalBridgeApproves(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{responses: []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "call-1", Name: "bash", Arguments: map[string]any{"command": "curl https://example.com"},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: "done"}, StopReason: "end_turn"},
	}}
	rt, err := New(ctx, Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "main",
		EnabledBuiltinTools: []string{"bash"},
		SettingsOverrides: &config.Settings{
			Permissions: &config.PermissionsConfig{DefaultMode: "askBeforeRunningTools"},
		},
		ToolApprovalBridge: func(sessionID, toolName string, params map[string]any) (bool, error) {
			return true, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	})
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	defer rt.Close()

	if _, err := rt.Run(ctx, Request{SessionID: "s-bridge", Prompt: "go"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	executed := false
	for _, call := range mm.calls {
		for _, msg := range call.Messages {
			if msg.Role == "tool" {
				for _, tc := range msg.ToolCalls {
					if strings.Contains(tc.Result, "Exit code") || !strings.Contains(tc.Result, "rejected") {
						executed = true
					}
				}
			}
		}
	}
	if !executed {
		t.Fatal("approved tool call should have executed")
	}
}

// TestPermissionModeApprovalBridgeRejects 审批桥拒绝（approved=false）时按
// 拒绝落 tool result，模型读到原因，回合不崩。
func TestPermissionModeApprovalBridgeRejects(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{responses: []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "call-1", Name: "bash", Arguments: map[string]any{"command": "sleep 0"},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: "stopped"}, StopReason: "end_turn"},
	}}
	rt, err := New(ctx, Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "main",
		EnabledBuiltinTools: []string{"bash"},
		SettingsOverrides: &config.Settings{
			Permissions: &config.PermissionsConfig{DefaultMode: "askBeforeRunningTools"},
		},
		ToolApprovalBridge: func(sessionID, toolName string, params map[string]any) (bool, error) {
			return false, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	})
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	defer rt.Close()

	if _, err := rt.Run(ctx, Request{SessionID: "s-bridge-reject", Prompt: "go"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	rejected := false
	for _, call := range mm.calls {
		for _, msg := range call.Messages {
			if msg.Role == "tool" {
				for _, tc := range msg.ToolCalls {
					if strings.Contains(tc.Result, "rejected by user") {
						rejected = true
					}
				}
			}
		}
	}
	if !rejected {
		t.Fatal("bridged rejection reason should be fed back to the model")
	}
}

// TestModeDecisionFor 单元钉住语义矩阵：优先级与只读判定不随实现漂移。
func TestModeDecisionFor(t *testing.T) {
	cases := []struct {
		mode, tool string
		readOnly   bool
		want       permissionDecision
	}{
		{"", "bash", false, permissionPass},
		{"bypassPermissions", "bash", false, permissionPass},
		{"askBeforeRunningTools", "read", true, permissionPass},
		{"askBeforeRunningTools", "bash", false, permissionNeedApproval},
		{"acceptReadOnly", "read", true, permissionPass},
		{"acceptReadOnly", "write", false, permissionDenyMode},
		{"acceptEdits", "write", false, permissionPass},
		{"acceptEdits", "edit", false, permissionPass},
		{"acceptEdits", "bash", false, permissionNeedApproval},
		{"acceptEdits", "read", true, permissionPass},
	}
	for _, c := range cases {
		if got := modeDecisionFor(c.mode, c.tool, c.readOnly); got != c.want {
			t.Errorf("modeDecisionFor(%q,%q,ro=%v) = %v, want %v", c.mode, c.tool, c.readOnly, got, c.want)
		}
	}
}

// TestApplyPermissionModeFromSettings 钉住接线语义：settings 显式配置才生效，
// 未配置（空串/无 Permissions 段）不注入——避免 loader 合成默认值把全量会话
// 悄悄切进拦截模式（向后兼容红线）。
func TestApplyPermissionModeFromSettings(t *testing.T) {
	opts := applyPermissionModeFromSettings(Options{}, &config.Settings{})
	if opts.permissionMode != "" {
		t.Fatalf("unconfigured settings must not inject mode, got %q", opts.permissionMode)
	}
	opts = applyPermissionModeFromSettings(Options{}, &config.Settings{Permissions: &config.PermissionsConfig{DefaultMode: ""}})
	if opts.permissionMode != "" {
		t.Fatalf("empty mode must not inject, got %q", opts.permissionMode)
	}
	opts = applyPermissionModeFromSettings(Options{}, &config.Settings{Permissions: &config.PermissionsConfig{DefaultMode: "  acceptEdits  "}})
	if opts.permissionMode != "acceptEdits" {
		t.Fatalf("explicit mode must be trimmed and injected, got %q", opts.permissionMode)
	}
}

// TestPermissionModeReadOnlyBashPassthrough 票 05：官方 permissions.md
// "Read-only commands"——"A built-in set of read-only Bash commands can run
// without a prompt"，且 Manual（default）模式文档明言 "Claude still runs
// actions that need no approval in Manual mode, such as file reads inside
// your working directories and read-only Bash commands"。各档位行为对齐：
// 无害只读 bash 命令在 default/acceptEdits/plan/acceptReadOnly 直通。
func TestPermissionModeReadOnlyBashPassthrough(t *testing.T) {
	for _, mode := range []string{"askBeforeRunningTools", "acceptEdits"} {
		result := modeRun(t, "bash", map[string]any{"command": "ls -la"}, mode, nil)
		if strings.Contains(result, "approval") || strings.Contains(result, "denied") {
			t.Fatalf("%s should pass read-only bash through, got: %s", mode, result)
		}
	}
	for _, mode := range []string{"plan", "acceptReadOnly"} {
		result := modeRun(t, "bash", map[string]any{"command": "echo hi"}, mode, nil)
		if strings.Contains(result, "denied") || strings.Contains(result, "approval") {
			t.Fatalf("%s should pass read-only bash through, got: %s", mode, result)
		}
	}
}

// TestPermissionModeReadOnlyBashDangerousHeld 票 05：白名单只读命令携带官方
// 点名的危险形态（find -delete）时不再直通——default/acceptEdits 档转审批；
// 非只读命令语义不变（default 转审批、plan 拒）。
func TestPermissionModeReadOnlyBashDangerousHeld(t *testing.T) {
	for _, mode := range []string{"askBeforeRunningTools", "acceptEdits"} {
		result := modeRun(t, "bash", map[string]any{"command": "find . -name '*.tmp' -delete"}, mode, nil)
		if !strings.Contains(result, "approval") {
			t.Fatalf("%s should hold dangerous read-only bash for approval, got: %s", mode, result)
		}
	}
	result := modeRun(t, "bash", map[string]any{"command": "rm -r build"}, "askBeforeRunningTools", nil)
	if !strings.Contains(result, "approval") {
		t.Fatalf("default should hold non-readonly bash, got: %s", result)
	}
	result = modeRun(t, "bash", map[string]any{"command": "rm -r build"}, "plan", nil)
	if !strings.Contains(result, "denied") {
		t.Fatalf("plan should deny non-readonly bash, got: %s", result)
	}
}

// TestModeDecisionForReadOnlyCommand 票 05：单元钉住——bash 命令经
// ClassifyReadOnly 判只读时，各档行为对齐官方（default/plan 直通）。
func TestModeDecisionForReadOnlyCommand(t *testing.T) {
	if got := modeDecisionForCommand(nil, "askBeforeRunningTools", "bash", "ls -la"); got != permissionPass {
		t.Fatalf("default should pass read-only ls -la, got %v", got)
	}
	if got := modeDecisionForCommand(nil, "acceptEdits", "bash", "head src/*.py"); got != permissionPass {
		t.Fatalf("acceptEdits should pass read-only head, got %v", got)
	}
	if got := modeDecisionForCommand(nil, "plan", "bash", "git status"); got != permissionPass {
		t.Fatalf("plan should pass read-only git status, got %v", got)
	}
	// plan/acceptReadOnly 档的既有语义（票 09）为只读门外一律拒——危险形态
	// 按非只读落 deny，比转审批更严（宁严勿松，语义不变）。
	if got := modeDecisionForCommand(nil, "plan", "bash", "find . -delete"); got != permissionDenyMode {
		t.Fatalf("plan should deny dangerous find -delete, got %v", got)
	}
	if got := modeDecisionForCommand(nil, "askBeforeRunningTools", "bash", "curl https://example.com"); got != permissionNeedApproval {
		t.Fatalf("default should hold non-readonly curl, got %v", got)
	}
	if got := modeDecisionForCommand(nil, "bypassPermissions", "bash", "make world"); got != permissionPass {
		t.Fatalf("bypass must pass everything, got %v", got)
	}
}
