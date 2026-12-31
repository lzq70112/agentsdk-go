package api

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/config"
	"github.com/lzq70112/agentsdk-go/pkg/model"
)

// 票 02：additionalDirectories 扩展文件工具（read/write/edit/glob/grep）的
// 读写边界——不只是沙箱路径。官方 permissions.md Working Directories 语义：
// 配置目录内的文件工具调用免审批；界外（既非工作目录也非
// additionalDirectories）按权限模式转审批（default prompt，plan 拒）。
//
// 现状：additionalSandboxPaths 只喂沙箱 Manager；沙箱启用时文件工具的
// FileSystemAllowList 只有 root + Sandbox.AllowedPaths，additionalDirectories
// 未注入——配置目录内的读写被工具层 "path denied" 直接拒死（不进审批链），
// 界外路径同样被工具层拒绝而非按权限模式转审批。

func sandboxOnSettings(t *testing.T, additionalDirs ...string) *config.Settings {
	t.Helper()
	on := true
	return &config.Settings{
		Permissions: &config.PermissionsConfig{
			DefaultMode:           "askBeforeRunningTools",
			AdditionalDirectories: additionalDirs,
		},
		Sandbox: &config.SandboxConfig{Enabled: &on},
	}
}

// additionalDirsFileRun 驱动一个单轮会话：模型调用指定文件工具一次后收尾。
// 返回 tool result 文本与是否出现过审批请求（审批统一拒绝以释放回合）。
func additionalDirsFileRun(t *testing.T, settings *config.Settings, toolName string, args map[string]any) (string, bool) {
	t.Helper()
	ctx := context.Background()
	mm := &recordingMockModel{responses: []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "call-1", Name: toolName, Arguments: args,
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: "done"}, StopReason: "end_turn"},
	}}
	rt, err := New(ctx, Options{
		ModelFactory:            recordingMockModelFactory{model: mm},
		ProjectRoot:             t.TempDir(),
		SystemPrompt:            "main",
		EnabledBuiltinTools:     []string{toolName},
		SettingsOverrides:       settings,
		InteractiveToolApproval: true,
		AutoCompact:             CompactConfig{Enabled: false},
	})
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	defer rt.Close()
	var approvalSeen bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 300; i++ {
			if info, ok := rt.PendingApproval("s-addl"); ok {
				approvalSeen = true
				_ = rt.DecideApproval(info.ID, false)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	if _, err := rt.Run(ctx, Request{SessionID: "s-addl", Prompt: "go"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	<-done
	for _, call := range mm.calls {
		for _, msg := range call.Messages {
			if msg.Role != "tool" {
				continue
			}
			for _, tc := range msg.ToolCalls {
				if tc.Name == toolName {
					return tc.Result, approvalSeen
				}
			}
		}
	}
	return "", approvalSeen
}

// 验收 1：additionalDirectories 含 data 目录时，read 该目录内文件免审批
//（default/askBeforeRunningTools 档）且真实读到内容——不被工具层 path
// denied 拒掉。
func TestAdditionalDirectoriesReadInsideAllowed(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	target := filepath.Join(dataDir, "x.txt")
	if err := os.WriteFile(target, []byte("hello-addl"), 0o644); err != nil {
		t.Fatalf("seed: %v", err)
	}
	result, approved := additionalDirsFileRun(t, sandboxOnSettings(t, dataDir), "read",
		map[string]any{"file_path": target})
	if approved {
		t.Fatalf("read inside additionalDirectories must not require approval, got result: %s", result)
	}
	if !strings.Contains(result, "hello-addl") {
		t.Fatalf("expected file content, got: %s", result)
	}
}

// 验收 2：界外路径（既非工作目录也非 additionalDirectories）write 转审批
//（default 档），而不是被工具层直接 "path denied" 拒死。
func TestAdditionalDirectoriesWriteOutsideGoesToApproval(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	result, approved := additionalDirsFileRun(t, sandboxOnSettings(t), "write", map[string]any{
		"file_path": filepath.Join(outside, "x.txt"), "content": "v",
	})
	if !approved {
		t.Fatalf("write outside working dir and additionalDirectories must require approval, got result: %s", result)
	}
}

// 验收 3（plan 档）：界外写 plan 模式直接拒（只读态），不进审批。
func TestAdditionalDirectoriesPlanModeWriteOutsideDenied(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{responses: []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "call-1", Name: "write",
			Arguments: map[string]any{"file_path": filepath.Join(t.TempDir(), "o", "x.txt"), "content": "v"},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: "done"}, StopReason: "end_turn"},
	}}
	settings := sandboxOnSettings(t)
	settings.Permissions.DefaultMode = "plan"
	rt, err := New(ctx, Options{
		ModelFactory:            recordingMockModelFactory{model: mm},
		ProjectRoot:             t.TempDir(),
		SystemPrompt:            "main",
		EnabledBuiltinTools:     []string{"write"},
		SettingsOverrides:       settings,
		InteractiveToolApproval: true,
		AutoCompact:             CompactConfig{Enabled: false},
	})
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	defer rt.Close()
	if _, err := rt.Run(ctx, Request{SessionID: "s-plan", Prompt: "go"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if _, ok := rt.PendingApproval("s-plan"); ok {
		t.Fatal("plan mode must deny out-of-boundary write, not request approval")
	}
	found := false
	for _, call := range mm.calls {
		for _, msg := range call.Messages {
			for _, tc := range msg.ToolCalls {
				if tc.Name == "write" && (strings.Contains(tc.Result, "plan") || strings.Contains(tc.Result, "denied")) {
					found = true
				}
			}
		}
	}
	if !found {
		t.Fatal("expected plan-mode denial in tool result")
	}
}

// 验收 2 补充：界外 write 被用户批准后应真实执行（审批链是唯一放行通道，
// 批准后不再被工具层 path denied 二次拦截）。
func TestAdditionalDirectoriesWriteOutsideApprovedExecutes(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	ctx := context.Background()
	target := filepath.Join(outside, "x.txt")
	mm := &recordingMockModel{responses: []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "call-1", Name: "write",
			Arguments: map[string]any{"file_path": target, "content": "v"},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: "done"}, StopReason: "end_turn"},
	}}
	rt, err := New(ctx, Options{
		ModelFactory:            recordingMockModelFactory{model: mm},
		ProjectRoot:             t.TempDir(),
		SystemPrompt:            "main",
		EnabledBuiltinTools:     []string{"write"},
		SettingsOverrides:       sandboxOnSettings(t),
		InteractiveToolApproval: true,
		AutoCompact:             CompactConfig{Enabled: false},
	})
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	defer rt.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 300; i++ {
			if info, ok := rt.PendingApproval("s-appr-exec"); ok {
				_ = rt.DecideApproval(info.ID, true)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	if _, err := rt.Run(ctx, Request{SessionID: "s-appr-exec", Prompt: "go"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	<-done
	data, err := os.ReadFile(target)
	if err != nil || string(data) != "v" {
		t.Fatalf("approved out-of-boundary write must execute; read err=%v data=%q", err, data)
	}
}
