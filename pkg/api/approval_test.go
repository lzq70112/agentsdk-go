package api

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/config"
	"github.com/lzq70112/agentsdk-go/pkg/model"
)

// approvalRun 驱动一个两轮会话：第一轮模型调用 bash（default 模式下需审批），
// 第二轮收尾。InteractiveToolApproval 开启，审批决议经决议函数异步注入。
// 返回 tool result 文本与回合内捕获的 tool_approval_requested 事件负载。
func approvalRun(t *testing.T, sessionID string, decide func(rt *Runtime, info ApprovalInfo) error) (string, ApprovalInfo) {
	t.Helper()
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
		InteractiveToolApproval: true,
		AutoCompact:             CompactConfig{Enabled: false},
	})
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	defer rt.Close()

	go func() {
		for i := 0; i < 200; i++ {
			info, ok := rt.PendingApproval(sessionID)
			if ok {
				if err := decide(rt, info); err != nil {
					t.Errorf("decide: %v", err)
				}
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Error("approval never registered within 2s")
	}()

	if _, err := rt.Run(ctx, Request{SessionID: sessionID, Prompt: "go"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	var result string
	for _, call := range mm.calls {
		for _, msg := range call.Messages {
			if msg.Role != "tool" {
				continue
			}
			for _, tc := range msg.ToolCalls {
				if tc.Name == "bash" {
					result = tc.Result
				}
			}
		}
	}
	if result == "" {
		t.Fatal("tool result not found in model requests")
	}
	info, _ := rt.PendingApproval(sessionID)
	return result, info
}

// TestInteractiveApprovalApproveUnblocksTurn 钉住票 02 主链路：default 模式
// 写操作 → 会话挂起 → DecideApproval 批准 → 回合继续、工具真实执行。验收
// checkbox「default 模式写操作→审批→批准后执行，全链路一条测试钉住」。
func TestInteractiveApprovalApproveUnblocksTurn(t *testing.T) {
	result, info := approvalRun(t, "s-appr-yes", func(rt *Runtime, info ApprovalInfo) error {
		return rt.DecideApproval(info.ID, true)
	})
	if strings.Contains(result, "denied") || strings.Contains(result, "approval") {
		t.Fatalf("approved tool should have executed, got: %s", result)
	}
	if !strings.Contains(result, "example.com") && !strings.Contains(result, "Example Domain") {
		t.Fatalf("bash output missing, got: %s", result)
	}
	if info.ID != "" {
		t.Fatalf("approval should be consumed after decision, got %+v", info)
	}
}

// TestInteractiveApprovalRejectFeedsModelBack 拒绝路径：DecideApproval(false)
// 后回合不崩，拒绝原因落 tool result 由模型读到。
func TestInteractiveApprovalRejectFeedsModelBack(t *testing.T) {
	result, _ := approvalRun(t, "s-appr-no", func(rt *Runtime, info ApprovalInfo) error {
		return rt.DecideApproval(info.ID, false)
	})
	if !strings.Contains(result, "rejected by user") {
		t.Fatalf("rejection reason should be in tool result, got: %s", result)
	}
}

// TestInteractiveApprovalTimeoutDefaultsToDeny 验收「审批超时有默认拒绝行为
// 且可配置」：限时内未决议按默认拒绝，回合带超时原因继续不悬挂。
func TestInteractiveApprovalTimeoutDefaultsToDeny(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{responses: []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "call-1", Name: "bash", Arguments: map[string]any{"command": "curl https://example.net"},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: "done"}, StopReason: "end_turn"},
	}}
	rt, err := New(ctx, Options{
		ModelFactory:            recordingMockModelFactory{model: mm},
		ProjectRoot:             t.TempDir(),
		SystemPrompt:            "main",
		EnabledBuiltinTools:     []string{"bash"},
		SettingsOverrides:       &config.Settings{Permissions: &config.PermissionsConfig{DefaultMode: "askBeforeRunningTools"}},
		InteractiveToolApproval: true,
		ToolApprovalTimeout:     50 * time.Millisecond,
		AutoCompact:             CompactConfig{Enabled: false},
	})
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	defer rt.Close()
	if _, err := rt.Run(ctx, Request{SessionID: "s-appr-timeout", Prompt: "go"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	for _, call := range mm.calls {
		for _, msg := range call.Messages {
			if msg.Role != "tool" {
				continue
			}
			for _, tc := range msg.ToolCalls {
				if tc.Name == "bash" && strings.Contains(tc.Result, "timeout") {
					return
				}
			}
		}
	}
	t.Fatal("timeout denial reason should appear in tool result")
}

// TestNoApprovalChannelStillDenies 向后兼容红线：Interactive 与 Bridge 均未
// 启用时，需审批一律拒绝（票 01 语义），行为与票 02 落地前一致。
func TestNoApprovalChannelStillDenies(t *testing.T) {
	result := modeRun(t, "bash", map[string]any{"command": "curl https://example.com"}, "askBeforeRunningTools", nil)
	if !strings.Contains(result, "approval") {
		t.Fatalf("no-channel must still deny, got: %s", result)
	}
}

// TestBridgeWinsOverInteractiveChannel 通道选择：Bridge 与 Interactive 同时
// 配置时 Bridge 优先（不产生挂起审批登记）。
func TestBridgeWinsOverInteractiveChannel(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{responses: []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "call-1", Name: "bash", Arguments: map[string]any{"command": "echo bridge"},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: "done"}, StopReason: "end_turn"},
	}}
	rt, err := New(ctx, Options{
		ModelFactory:            recordingMockModelFactory{model: mm},
		ProjectRoot:             t.TempDir(),
		SystemPrompt:            "main",
		EnabledBuiltinTools:     []string{"bash"},
		SettingsOverrides:       &config.Settings{Permissions: &config.PermissionsConfig{DefaultMode: "askBeforeRunningTools"}},
		InteractiveToolApproval: true,
		ToolApprovalBridge: func(sessionID, toolName string, params map[string]any) (bool, error) {
			return true, nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	})
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	defer rt.Close()
	if _, err := rt.Run(ctx, Request{SessionID: "s-appr-bridge", Prompt: "go"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if _, ok := rt.PendingApproval("s-appr-bridge"); ok {
		t.Fatal("bridge present: no interactive approval should be registered")
	}
}

// TestDecideApprovalUnknownID 固化边界：决议不存在的审批报错（已超时/已决议）。
func TestDecideApprovalUnknownID(t *testing.T) {
	ctx := context.Background()
	rt, err := New(ctx, Options{
		ModelFactory:            recordingMockModelFactory{model: &recordingMockModel{}},
		ProjectRoot:             t.TempDir(),
		InteractiveToolApproval: true,
	})
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	defer rt.Close()
	if err := rt.DecideApproval("apr-999", true); err == nil {
		t.Fatal("deciding unknown approval should error")
	}
}

// TestInteractiveApprovalEventEmitted 钉住事件面：挂起时经事件流管道推送
// tool_approval_requested（负载 ApprovalInfo），IM 审批卡/Admin UI 据此渲染。
func TestInteractiveApprovalEventEmitted(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{responses: []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "call-1", Name: "bash", Arguments: map[string]any{"command": "curl https://example.org"},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: "done"}, StopReason: "end_turn"},
	}}
	rt, err := New(ctx, Options{
		ModelFactory:            recordingMockModelFactory{model: mm},
		ProjectRoot:             t.TempDir(),
		SystemPrompt:            "main",
		EnabledBuiltinTools:     []string{"bash"},
		SettingsOverrides:       &config.Settings{Permissions: &config.PermissionsConfig{DefaultMode: "askBeforeRunningTools"}},
		InteractiveToolApproval: true,
		AutoCompact:             CompactConfig{Enabled: false},
	})
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	defer rt.Close()

	events := make(chan StreamEvent, 64)
	go func() {
		for i := 0; i < 200; i++ {
			info, ok := rt.PendingApproval("s-appr-evt")
			if ok {
				_ = rt.DecideApproval(info.ID, true)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	stream, err := rt.RunStream(ctx, Request{SessionID: "s-appr-evt", Prompt: "go"})
	if err != nil {
		t.Fatalf("run stream: %v", err)
	}
	for evt := range stream {
		select {
		case events <- evt:
		default:
		}
		if evt.Type == "tool_approval_requested" {
			info, ok := evt.Output.(ApprovalInfo)
			if !ok || info.ToolName != "bash" || info.SessionID != "s-appr-evt" {
				t.Fatalf("approval event payload mismatch: %+v", evt.Output)
			}
			return
		}
	}
	t.Fatal("tool_approval_requested event not observed in stream")
}

// TestEffectiveApprovalTimeout 钉住超时解析：0 = 默认 5 分钟；负值 = 不限时。
func TestEffectiveApprovalTimeout(t *testing.T) {
	if got := effectiveApprovalTimeout(0); got != defaultToolApprovalTimeout {
		t.Fatalf("zero timeout must fall back to default, got %v", got)
	}
	if got := effectiveApprovalTimeout(-1); got != -1 {
		t.Fatalf("negative timeout must pass through (no limit), got %v", got)
	}
	if got := effectiveApprovalTimeout(30 * time.Second); got != 30*time.Second {
		t.Fatalf("explicit timeout must be honored, got %v", got)
	}
}
