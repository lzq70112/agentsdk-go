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

// sandboxE2ERun 驱动一次两轮会话（第一轮调用 bash，第二轮收尾），返回第一
// 轮 bash 调用的 tool result 文本与 runtime 实例（调用方负责 Close）。
func sandboxE2ERun(t *testing.T, command string, extra func(*Options)) (string, *Runtime) {
	t.Helper()
	ctx := context.Background()
	mm := &recordingMockModel{responses: []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "call-1", Name: "bash", Arguments: map[string]any{"command": command},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: "done"}, StopReason: "end_turn"},
	}}
	opts := Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "main",
		EnabledBuiltinTools: []string{"bash"},
		SettingsOverrides:   &config.Settings{Permissions: &config.PermissionsConfig{}},
		AutoCompact:         CompactConfig{Enabled: false},
	}
	if extra != nil {
		extra(&opts)
	}
	rt, err := New(ctx, opts)
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	if _, err := rt.Run(ctx, Request{SessionID: "s-sbx", Prompt: "go"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	for _, call := range mm.calls {
		for _, msg := range call.Messages {
			if msg.Role != "tool" {
				continue
			}
			for _, tc := range msg.ToolCalls {
				if tc.Name == "bash" {
					return tc.Result, rt
				}
			}
		}
	}
	t.Fatal("bash result not found")
	return "", rt
}

// TestSandboxE2EBashWriteOutsideWorkdirDenied 票 06 验收①端到端：配置了
// 资源限流的受限会话里，bash 尝试写工作目录外路径被拦截，模型收到可诊断
// 的拒绝（含 denied 与路径），目录外不落文件；目录内写照常（隔离面）。
func TestSandboxE2EBashWriteOutsideWorkdirDenied(t *testing.T) {
	outside := t.TempDir()
	root := t.TempDir()

	result, rt := sandboxE2ERun(t, "echo pwned > "+filepath.ToSlash(filepath.Join(outside, "escape.txt")),
		func(o *Options) {
			o.ProjectRoot = root
			// 沙箱默认关闭（config.GetDefaultSettings 合成 Enabled=false），
			// 受限会话须显式开启——这正是「受限」的配置口径。
			enabled := true
			o.SettingsOverrides = &config.Settings{
				Permissions: &config.PermissionsConfig{},
				Sandbox:     &config.SandboxConfig{Enabled: &enabled},
			}
			o.Sandbox.ResourceLimit.MaxProcesses = 4
		})
	defer rt.Close()

	if !strings.Contains(result, "denied") {
		t.Fatalf("bash write outside workdir must be denied with diagnosable error, got: %s", result)
	}
	if _, err := os.Stat(filepath.Join(outside, "escape.txt")); err == nil {
		t.Fatal("file outside workdir must not be created")
	}

	// 隔离面：目录内写不受影响。
	result, rt2 := sandboxE2ERun(t, "echo ok > inside.txt", func(o *Options) {
		o.ProjectRoot = root
		enabled := true
		o.SettingsOverrides = &config.Settings{
			Permissions: &config.PermissionsConfig{},
			Sandbox:     &config.SandboxConfig{Enabled: &enabled},
		}
		o.Sandbox.ResourceLimit.MaxProcesses = 4
	})
	defer rt2.Close()
	if strings.Contains(result, "denied") {
		t.Fatalf("write inside workdir must pass, got: %s", result)
	}
	if _, err := os.Stat(filepath.Join(root, "inside.txt")); err != nil {
		t.Fatalf("inside file should exist: %v", err)
	}
}

// TestSandboxDisabledKeepsLegacyBehaviour 票 06 验收③隔离面（Runtime 级）：
// settings.Sandbox.Enabled=false 时 bash 不接 FS 守卫，出界写照常执行——
// 沙箱关闭是显式逃生门，不能被票 06 接线悄悄堵死。
func TestSandboxDisabledKeepsLegacyBehaviour(t *testing.T) {
	outside := t.TempDir()
	root := t.TempDir()

	disabled := false
	result, rt := sandboxE2ERun(t, "echo legacy > "+filepath.ToSlash(filepath.Join(outside, "legacy.txt")),
		func(o *Options) {
			o.ProjectRoot = root
			o.SettingsOverrides = &config.Settings{
				Permissions: &config.PermissionsConfig{},
				Sandbox:     &config.SandboxConfig{Enabled: &disabled},
			}
		})
	defer rt.Close()

	if strings.Contains(result, "denied") {
		t.Fatalf("sandbox disabled must keep legacy bash behaviour, got: %s", result)
	}
	if _, err := os.Stat(filepath.Join(outside, "legacy.txt")); err != nil {
		t.Fatalf("file should be written (legacy behaviour): %v", err)
	}
}
