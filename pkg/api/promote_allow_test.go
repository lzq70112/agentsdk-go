package api

// 票 06：promote 即时生效（对齐官方「规则改动即时生效」）。
// settings.Permissions.Allow 不再只在 New() 期静态编译进 t.allowRules，而是
// 每回合经 settingsReloadFor 现读现编译（与 sessionAllowRulesFor 同路径），
// 宿主 promote / settings.json 删规则后**不重启**下一回合即生效/收权。

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/config"
	"github.com/lzq70112/agentsdk-go/pkg/model"
)

// newPromoteRuntime 构造 ask 档位 + 磁盘 .agents/settings.json（带 allow 规则）
// 的最小 runtime：无 SettingsOverrides，allow 面来自磁盘 settings.json，
// 这样修改文件才能被回合期 reload 看到。
func newPromoteRuntime(t *testing.T, mm *recordingMockModel, root string) *Runtime {
	t.Helper()
	o := Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         root,
		SystemPrompt:        "main",
		EnabledBuiltinTools: []string{"bash"},
		SettingsOverrides: &config.Settings{
			Permissions: &config.PermissionsConfig{
				DefaultMode: "askBeforeRunningTools",
			},
		},
		AutoCompact: CompactConfig{Enabled: false},
	}
	rt, err := New(context.Background(), o)
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	t.Cleanup(func() { rt.Close() })
	return rt
}

// writeProjectSettings 落盘项目层 settings.json（回合期 reload 的读取面）。
func writeProjectSettings(t *testing.T, root string, allow []string) {
	t.Helper()
	dir := filepath.Join(root, ".agents")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir .agents: %v", err)
	}
	content := "{}"
	if len(allow) > 0 {
		content = `{"permissions":{"allow":["` + strings.Join(allow, `","`) + `"]}}`
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(content), 0o644); err != nil {
		t.Fatalf("write settings.json: %v", err)
	}
}

// runLastBashTurn 与 session_perm_mode_test.go 的 runBashTurn 同构，但返回
// 「最后一次」bash tool result：同会话第二回合的历史含第一回合被拒的 tool
// result，runBashTurn 取首个会取到旧拒绝、误报失败。
func runLastBashTurn(t *testing.T, rt *Runtime, sessionID string) string {
	t.Helper()
	mm := &recordingMockModel{responses: []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "call-1", Name: "bash", Arguments: map[string]any{"command": "curl https://example.com"},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: "done"}, StopReason: "end_turn"},
	}}
	rt.opts.Model = mm
	if _, err := rt.Run(context.Background(), Request{SessionID: sessionID, Prompt: "跑一下"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	var last string
	for _, call := range mm.calls {
		for _, msg := range call.Messages {
			if msg.Role != "tool" {
				continue
			}
			for _, tc := range msg.ToolCalls {
				if tc.Name == "bash" {
					last = tc.Result
				}
			}
		}
	}
	if last == "" {
		t.Fatal("no bash tool result observed")
	}
	return last
}

// TestPromoteAllowTakesEffectNextTurn 验收 1：promote（写 settings.json 的
// allow 规则）后不重启，同前缀命令下一回合免审批直通——修复前 allow 在
// New() 期一次性编译进静态 allowRules，重启前永远看不到新规则。
func TestPromoteAllowTakesEffectNextTurn(t *testing.T) {
	root := t.TempDir()
	mm := &recordingMockModel{responses: []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "call-1", Name: "bash", Arguments: map[string]any{"command": "curl https://example.com"},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: "done"}, StopReason: "end_turn"},
	}}
	rt := newPromoteRuntime(t, mm, root)
	// 修复前：New 期磁盘 settings.json 无 allow，静态 allowRules 为空；
	// 回合一：echo 转审批被拒。
	res := runLastBashTurn(t, rt, "s-promote-1")
	if !strings.Contains(res, "approval") {
		t.Fatalf("allow 未写入时 echo 应转审批，got: %s", res)
	}
	// 模拟宿主 promote：写 settings.json（不重启、不 New）。
	writeProjectSettings(t, root, []string{"Bash(curl:*)"})
	// 回合二：同前缀命令应免审批直通（即时生效）。
	res = runLastBashTurn(t, rt, "s-promote-1")
	if strings.Contains(res, "approval") || strings.Contains(res, "denied") {
		t.Fatalf("promote 写入 allow 后不重启应下一回合直通，got: %s", res)
	}
}

// TestPromoteRemovedAllowRevokesNextTurn 验收 2：改 settings.json 删规则同样
// 即时收权——已放行的前缀在文件规则消失后回转审批。
func TestPromoteRemovedAllowRevokesNextTurn(t *testing.T) {
	root := t.TempDir()
	writeProjectSettings(t, root, []string{"Bash(curl:*)"})
	mm := &recordingMockModel{responses: []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "call-1", Name: "bash", Arguments: map[string]any{"command": "curl https://example.com"},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: "done"}, StopReason: "end_turn"},
	}}
	rt := newPromoteRuntime(t, mm, root)
	res := runLastBashTurn(t, rt, "s-promote-2")
	if !strings.Contains(res, "hi") {
		t.Fatalf("allow 已配置时 echo 应直通，got: %s", res)
	}
	// 模拟 settings.json 删规则（重写文件去掉 allow）。
	writeProjectSettings(t, root, nil)
	res = runLastBashTurn(t, rt, "s-promote-2")
	if !strings.Contains(res, "approval") {
		t.Fatalf("删除 allow 规则后不重启应下一回合收权转审批，got: %s", res)
	}
}
