package api

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/config"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	toolbuiltin "github.com/lzq70112/agentsdk-go/pkg/tool/builtin"
)

// 票 G（官方对齐）端到端：回合 deadline 在等待用户输入期间不计时。
// 官方语义 "the thread waits until you answer it"——审批/提问挂起时回合
// 等，预算冻结；手动停止（CancelSession）穿透暂停仍生效。对照组口径：
// Options.Timeout 取远小于等待时长的值（400ms vs 1.2s），改造前等待期照跑
// 预算，回合必死于 deadline；改造后回合存活完成。

// TestApprovalWaitSuspendsTurnDeadline 审批桥等待 1.2s > 回合预算 400ms：
// 等待期预算冻结，批准后回合携带工具结果正常完成（改造前必死于此场景）。
func TestApprovalWaitSuspendsTurnDeadline(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{responses: []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "call-1", Name: "bash", Arguments: map[string]any{"command": "sleep 0"},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: "approved and done"}, StopReason: "end_turn"},
	}}
	release := make(chan struct{})
	rt, err := New(ctx, Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         t.TempDir(),
		SystemPrompt:        "main",
		EnabledBuiltinTools: []string{"bash"},
		SettingsOverrides: &config.Settings{
			Permissions: &config.PermissionsConfig{DefaultMode: "askBeforeRunningTools"},
		},
		ToolApprovalBridge: func(sessionID, toolName string, params map[string]any) (bool, error) {
			// 等待时长远超回合预算：预算若照跑，ctx 到点回合死。
			select {
			case <-release:
				return true, nil
			case <-time.After(1200 * time.Millisecond):
				return true, nil
			}
		},
		AutoCompact: CompactConfig{Enabled: false},
		Timeout:     400 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	defer rt.Close()

	resp, err := rt.Run(ctx, Request{SessionID: "s-g", Prompt: "go"})
	if err != nil {
		t.Fatalf("审批等待期超过预算，回合不应死（票 G 暂停语义），got %v", err)
	}
	if resp == nil || resp.Result == nil || !strings.Contains(resp.Result.Output, "approved and done") {
		t.Fatalf("批准后回合应完成，got %+v", resp)
	}
	close(release)
}

// TestApprovalWaitParentCancelStillWorks 官方语义另一半：手动停止穿透暂停。
// 审批挂着没人批（内建审批通道，InteractiveToolApproval），CancelSession 后
// 回合以 Canceled 收尾（不能被暂停卡死）。注意不能用同步 ToolApprovalBridge
// 造阻塞——宿主同步回调没有 ctx，取消本就打不断它（与票 G 无关的既有边界）。
func TestApprovalWaitParentCancelStillWorks(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{responses: []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "call-1", Name: "bash", Arguments: map[string]any{"command": "sleep 0"},
		}}}, StopReason: "tool_use"},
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
		Timeout:                 time.Minute,
	})
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	defer rt.Close()

	runDone := make(chan error, 1)
	go func() {
		_, err := rt.Run(ctx, Request{SessionID: "s-g-cancel", Prompt: "go"})
		runDone <- err
	}()
	// 等审批挂起（同步 Run 无事件流，轮询登记表）。
	waitFor(t, 5*time.Second, func() bool {
		_, ok := rt.PendingApproval("s-g-cancel")
		return ok
	})
	if !rt.CancelSession("s-g-cancel") {
		t.Fatal("CancelSession 应命中在途回合")
	}
	select {
	case err := <-runDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("手动停止应穿透暂停以 Canceled 收尾，got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("CancelSession 后回合未收尾——暂停卡死了手动停止")
	}
}

// TestQuestionWaitSuspendsTurnDeadline 提问等待 1.2s > 回合预算 400ms（
// 不传 timeout_seconds=不限时）：等待期预算冻结，作答后回合继续完成。
func TestQuestionWaitSuspendsTurnDeadline(t *testing.T) {
	root := newClaudeProject(t)
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID:        "tool_1",
			Name:      toolbuiltin.AskUserQuestionName,
			Arguments: map[string]any{"question": "部署到哪个环境？"},
		}}}},
		{Message: model.Message{Role: "assistant", Content: "已按你的选择继续"}},
	}}
	rt, err := New(context.Background(), Options{ProjectRoot: root, Model: mdl, Timeout: 400 * time.Millisecond})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	stream, err := rt.RunStream(context.Background(), Request{Prompt: "请确认部署环境"})
	if err != nil {
		t.Fatalf("RunStream: %v", err)
	}
	answered := false
	finalText := ""
	for evt := range stream {
		if evt.Type == toolbuiltin.QuestionAskedEventType {
			info, ok := evt.Output.(QuestionInfo)
			if !ok {
				t.Fatalf("提问事件负载类型 %T", evt.Output)
			}
			// 等待时长远超回合预算：预算若照跑，作答前回合已死。
			time.Sleep(1200 * time.Millisecond)
			if err := rt.AnswerQuestion(info.ID, "生产环境"); err != nil {
				t.Fatalf("AnswerQuestion（回合应仍在等待，票 G 暂停语义）: %v", err)
			}
			answered = true
			continue
		}
		if evt.Delta != nil && evt.Delta.Type == "text_delta" {
			finalText += evt.Delta.Text
		}
		if evt.ContentBlock != nil && evt.ContentBlock.Type == "text" {
			finalText += evt.ContentBlock.Text
		}
	}
	if !answered {
		t.Fatal("未完成作答")
	}
	if !strings.Contains(finalText, "已按你的选择继续") {
		t.Fatalf("作答后回合应继续完成, 实际收尾: %q", finalText)
	}
}
