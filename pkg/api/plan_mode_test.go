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

// planRun 驱动一个多轮会话：responses 依次作为每轮模型响应。返回各轮工具
// result 文本（按调用顺序）。
func planRun(t *testing.T, responses []model.Response, mode string, bridge func(sessionID, toolName string, params map[string]any) (bool, error)) []string {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "plan-target.txt"), []byte("target\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mm := &recordingMockModel{responses: responses}
	rt, err := New(ctx, Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         root,
		SystemPrompt:        "main",
		EnabledBuiltinTools: []string{"bash", "write", "edit", "read", "EnterPlanMode"},
		SettingsOverrides: &config.Settings{
			Permissions: &config.PermissionsConfig{DefaultMode: mode},
		},
		ToolApprovalBridge: bridge,
		AutoCompact:        CompactConfig{Enabled: false},
	})
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	defer rt.Close()

	if _, err := rt.Run(ctx, Request{SessionID: "s-plan-" + mode, Prompt: "go"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	// 每轮请求携带累积历史，同一工具结果会重复出现；按调用 ID 去重，
	// 只保留首次出现（结果不随轮次变化）。
	seen := map[string]bool{}
	var results []string
	for _, call := range mm.calls {
		for _, msg := range call.Messages {
			if msg.Role != "tool" {
				continue
			}
			for _, tc := range msg.ToolCalls {
				if seen[tc.ID] {
					continue
				}
				seen[tc.ID] = true
				results = append(results, tc.Result)
			}
		}
	}
	return results
}

// TestPlanModeBlocksWritesUntilExitApproved 票 09 验收全链路：plan 模式下
// Edit 被拒 → ExitPlanMode 产出计划走审批 → 批准后切回执行模式，write 成功。
func TestPlanModeBlocksWritesUntilExitApproved(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(path, []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	approved := false
	results := planRun(t, []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "c0", Name: "read", Arguments: map[string]any{"file_path": path},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "c1", Name: "edit", Arguments: map[string]any{
				"file_path": path, "old_string": "hello", "new_string": "world",
			},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "c2", Name: "ExitPlanMode", Arguments: map[string]any{"plan": "改 a.txt 为 world"},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "c3", Name: "edit", Arguments: map[string]any{
				"file_path": path, "old_string": "hello", "new_string": "world",
			},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: "done"}, StopReason: "end_turn"},
	}, "plan", func(sessionID, toolName string, params map[string]any) (bool, error) {
		if toolName == "ExitPlanMode" {
			approved = true
			return true, nil
		}
		return false, nil
	})
	if len(results) < 4 {
		t.Fatalf("expected 4 tool results, got %d: %v", len(results), results)
	}
	if !strings.Contains(results[1], "denied") || !strings.Contains(results[1], "plan") {
		t.Fatalf("edit must be denied in plan mode, got: %s", results[1])
	}
	if !approved {
		t.Fatalf("ExitPlanMode must go through the approval bridge; results: %v", results)
	}
	if strings.Contains(results[2], "denied") {
		t.Fatalf("approved ExitPlanMode should succeed, got: %s", results[2])
	}
	if strings.Contains(results[3], "denied") || strings.Contains(results[3], "approval") {
		t.Fatalf("after approved exit, edit should execute, got: %s", results[3])
	}
}

// TestPlanModeReadOnlyPassAndRejectReject keeps the session in plan mode when
// the plan is rejected: read passes, writes stay denied after a rejected exit.
func TestPlanModeReadOnlyPassAndRejectKeepsPlan(t *testing.T) {
	results := planRun(t, []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "c1", Name: "read", Arguments: map[string]any{"file_path": "plan-target.txt"},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "c2", Name: "ExitPlanMode", Arguments: map[string]any{"plan": "p"},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "c3", Name: "bash", Arguments: map[string]any{"command": "echo hi"},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: "done"}, StopReason: "end_turn"},
	}, "plan", func(sessionID, toolName string, params map[string]any) (bool, error) {
		return false, nil
	})
	if len(results) < 3 {
		t.Fatalf("expected 3 tool results, got %d: %v", len(results), results)
	}
	if strings.Contains(results[0], "denied") {
		t.Fatalf("read must pass through in plan mode, got: %s", results[0])
	}
	if !strings.Contains(results[1], "rejected") {
		t.Fatalf("rejected ExitPlanMode should report rejection, got: %s", results[1])
	}
	if !strings.Contains(results[2], "denied") {
		t.Fatalf("plan mode must persist after rejected exit; bash got: %s", results[2])
	}
}

// TestPlanModeWithoutApprovalBridgeDenied：无审批桥时 ExitPlanMode 拒绝且
// plan 持续（票 01 语义：无通道一律拒）。
func TestPlanModeWithoutApprovalBridgeDenied(t *testing.T) {
	results := planRun(t, []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "c1", Name: "ExitPlanMode", Arguments: map[string]any{"plan": "p"},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: "done"}, StopReason: "end_turn"},
	}, "plan", nil)
	if len(results) < 1 {
		t.Fatal("expected tool result")
	}
	if !strings.Contains(results[0], "denied") {
		t.Fatalf("ExitPlanMode without bridge must be denied, got: %s", results[0])
	}
}

// TestExitPlanModeWithoutPlanActive：非 plan 态调 ExitPlanMode 应得到明确
// 引导错误，而不是静默成功。
func TestExitPlanModeWithoutPlanActive(t *testing.T) {
	results := planRun(t, []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "c1", Name: "ExitPlanMode", Arguments: map[string]any{"plan": "p"},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: "done"}, StopReason: "end_turn"},
	}, "acceptReadOnly", func(sessionID, toolName string, params map[string]any) (bool, error) {
		return true, nil
	})
	if !strings.Contains(strings.Join(results, "\n"), "EnterPlanMode") {
		t.Fatalf("ExitPlanMode outside plan mode should guide to EnterPlanMode, got: %v", results)
	}
}

// TestEnterPlanModeActivatesReadOnly：default 模式会话中 EnterPlanMode 激活
// plan 只读态——随后 write 被拒、read 直通。
func TestEnterPlanModeActivatesReadOnly(t *testing.T) {
	results := planRun(t, []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "c1", Name: "EnterPlanMode", Arguments: map[string]any{},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "c2", Name: "write", Arguments: map[string]any{"file_path": "x.txt", "content": "x"},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "c3", Name: "read", Arguments: map[string]any{"file_path": "plan-target.txt"},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: "done"}, StopReason: "end_turn"},
	}, "askBeforeRunningTools", func(sessionID, toolName string, params map[string]any) (bool, error) {
		return true, nil
	})
	if len(results) < 3 {
		t.Fatalf("expected 3 tool results, got %d: %v", len(results), results)
	}
	if strings.Contains(results[0], "denied") {
		t.Fatalf("EnterPlanMode should activate, got: %s", results[0])
	}
	if !strings.Contains(results[1], "denied") || !strings.Contains(results[1], "plan") {
		t.Fatalf("write must be denied after EnterPlanMode, got: %s", results[1])
	}
	if strings.Contains(results[2], "denied") {
		t.Fatalf("read must pass through in plan mode, got: %s", results[2])
	}
}
