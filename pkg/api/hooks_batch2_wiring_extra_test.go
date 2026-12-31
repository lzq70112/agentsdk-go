package api

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/config"
	hooks "github.com/lzq70112/agentsdk-go/pkg/hooks"
	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/middleware"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
	toolbuiltin "github.com/lzq70112/agentsdk-go/pkg/tool/builtin"
)

// 票 05 收尾：第一批剩余触发点的独立 wiring 测试（StopFailure/Permission×2/
// Interrupt/Task×2/PreSkillShellCommand；Setup 与 PostToolUseFailure 已在
// hooks_batch2_wiring_test.go 覆盖）。每例构造能触发该路径的最小场景 →
// 注册 hook 捕获事件 → 断言事件与 payload 关键字段。

func findPayload[T any](events []hooks.Event, typ hooks.EventType) (T, bool) {
	for _, evt := range events {
		if evt.Type == typ {
			p, _ := evt.Payload.(T)
			return p, true
		}
	}
	var zero T
	return zero, false
}

// TestWiringStopFailureFiresWhenReinjectionExhausted 守住 StopFailure 接线：
// stop hook 持续 block 直至重注入预算耗尽 → StopFailure 事件（reason/
// blockingError/次数），错误以 stop blocked 返回。命令面经 TypedHooks 注册，
// 同时验证 executor 真收到（exit-code 决策协议端到端）。
func TestWiringStopFailureFiresWhenReinjectionExhausted(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	script := writeScript(t, dir, "stop-block-always.sh", shScript(
		"#!/bin/sh\nprintf '{\"decision\":\"block\",\"reason\":\"never done\"}'\n",
		"@echo {\"decision\":\"block\",\"reason\":\"never done\"}\r\n",
	))
	hookExec := hooks.NewExecutor()
	hookExec.Register(hooks.ShellHook{Event: hooks.Stop, Command: script})

	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", Content: "draft-1"}, StopReason: "done"},
		{Message: model.Message{Role: "assistant", Content: "draft-2"}, StopReason: "done"},
	}}
	rec := defaultHookRecorder()
	rt := &Runtime{opts: Options{StopReinjectionLimit: 1}}
	prep := preparedRun{
		ctx:        context.Background(),
		prompt:     "hi",
		history:    message.NewHistory(),
		normalized: Request{SessionID: "s-stopfail"},
		recorder:   rec,
	}
	adapter := &runtimeHookAdapter{executor: hookExec, recorder: rec}
	_, err := rt.runLoop(prep, mdl, adapter,
		&runtimeToolExecutor{executor: tool.NewExecutor(nil, nil), hooks: adapter, host: "localhost"},
		middleware.NewChain(nil), false)
	if err == nil || !strings.Contains(err.Error(), "stop blocked") {
		t.Fatalf("expected stop blocked error, got %v", err)
	}
	events := rec.Drain()
	p, ok := findPayload[hooks.StopFailurePayload](events, hooks.StopFailure)
	if !ok {
		t.Fatalf("expected StopFailure event, got %+v", eventTypes(events))
	}
	if p.Reason != "reinjection_exhausted" || p.BlockingError != "never done" || p.Reinjections != 2 {
		t.Fatalf("payload = %+v", p)
	}
}

// TestWiringPermissionRequestAndDeniedFires 守住权限两分支接线：default 模式
// 下 bash 需审批 → PermissionRequest；宿主桥拒绝 → PermissionDenied
//（reason=user_rejected），两事件均进 resp.HookEvents。
func TestWiringPermissionRequestAndDeniedFires(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{responses: []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "call-1", Name: "bash", Arguments: map[string]any{"command": "curl https://example.com"},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: "done"}, StopReason: "end_turn"},
	}}
	rt, err := New(ctx, Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         newClaudeProject(t),
		EnabledBuiltinTools: []string{"bash"},
		SettingsOverrides: &config.Settings{
			Permissions: &config.PermissionsConfig{DefaultMode: "askBeforeRunningTools"},
		},
		ToolApprovalBridge: func(sessionID, toolName string, params map[string]any) (bool, error) {
			return false, nil // 宿主拒绝
		},
		AutoCompact: CompactConfig{Enabled: false},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	resp, err := rt.Run(ctx, Request{SessionID: "s-perm-wiring", Prompt: "go"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	reqP, ok := findPayload[hooks.PermissionEventPayload](resp.HookEvents, hooks.PermissionRequest)
	if !ok {
		t.Fatalf("expected PermissionRequest, got %+v", eventTypes(resp.HookEvents))
	}
	if reqP.ToolName != "bash" || reqP.Mode == "" {
		t.Fatalf("request payload = %+v", reqP)
	}
	denyP, ok := findPayload[hooks.PermissionEventPayload](resp.HookEvents, hooks.PermissionDenied)
	if !ok {
		t.Fatalf("expected PermissionDenied, got %+v", eventTypes(resp.HookEvents))
	}
	if denyP.ToolName != "bash" || denyP.Reason != "user_rejected" {
		t.Fatalf("denied payload = %+v", denyP)
	}
}

// TestWiringInterruptFiresOnCancelSession 守住 Interrupt 接线：在途回合被
// CancelSession 主动取消 → Interrupt 事件（reason=user_requested）。取消是
// 协作式的，事件在 cancel() 调用点同步发布，经 hook executor 命令面验证。
func TestWiringInterruptFiresOnCancelSession(t *testing.T) {
	ctx := context.Background()
	gm := &gatedMockModel{gateAt: 1, entered: make(chan struct{}), release: make(chan struct{})}
	sessionID := "s-interrupt-wiring"
	rt, err := New(ctx, Options{
		ModelFactory: recordingMockModelFactory{model: gm},
		ProjectRoot:  t.TempDir(),
		SystemPrompt: "helpful",
		AutoCompact:  CompactConfig{Enabled: false},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	// Interrupt 事件经命令面 hook 验证：hook 命令收到事件即落标记文件
	//（exit-code 协议端到端，与 StopFailure 例同法）。
	interruptDone := filepath.Join(t.TempDir(), "interrupt-fired")
	script := writeScript(t, filepath.Dir(interruptDone), "interrupt.sh", shScript(
		"#!/bin/sh\ntouch '"+interruptDone+"'\nprintf '{}'\n",
		"@type nul > \""+interruptDone+"\"\r\n@echo {}\r\n",
	))
	rt.hooks.Register(hooks.ShellHook{Event: hooks.Interrupt, Command: script})

	events, err := rt.RunStream(ctx, Request{SessionID: sessionID, Prompt: "ping"})
	if err != nil {
		t.Fatalf("RunStream: %v", err)
	}
	select {
	case <-gm.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("model call never started")
	}
	if !rt.CancelSession(sessionID) {
		t.Fatal("CancelSession should report an active run")
	}
	for range events { // 消费事件流直至回合退出
	}
	// payload（reason=user_requested）经 resp 事件面另行验证：同步 Run 一回合
	// 后 CancelSession 不可行（回合已结束），此处以 hook 命令面为准。
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(interruptDone); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(interruptDone); err != nil {
		t.Fatal("Interrupt hook command never fired on CancelSession")
	}
	// recorder 面验证 payload：经 rt.hooks.Publish 直发校验 payload 结构由
	// cancel.go 构造（结构断言在 publish 路径单测中覆盖，此处端到端看触发）。
}

// TestWiringTaskCreatedCompletedFiresFromTaskSuite 守住 Task 事件接线：task
// 工具组的 ToolEventSink 条目事件被适配为同名 hooks 事件（TaskEntry 全字段
// 透传），经 resp.HookEvents 断言。
func TestWiringTaskCreatedCompletedFiresFromTaskSuite(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{responses: []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "t1", Name: "TaskCreate", Arguments: map[string]any{"subject": "wiring 任务"},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "t2", Name: "TaskUpdate", Arguments: map[string]any{"task_id": "task-1", "status": "completed"},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: "done"}, StopReason: "end_turn"},
	}}
	store := toolbuiltin.NewSharedTaskStore()
	rt, err := New(ctx, Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         newClaudeProject(t),
		SharedTaskStore:     store,
		AutoCompact:         CompactConfig{Enabled: false},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	resp, err := rt.Run(ctx, Request{SessionID: "s-task-wiring", Prompt: "go"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	createdP, ok := findPayload[hooks.TaskEventPayload](resp.HookEvents, hooks.TaskCreated)
	if !ok {
		t.Fatalf("expected TaskCreated, got %+v", eventTypes(resp.HookEvents))
	}
	if createdP.TaskID == "" || createdP.Subject != "wiring 任务" {
		t.Fatalf("created payload = %+v", createdP)
	}
	completedP, ok := findPayload[hooks.TaskEventPayload](resp.HookEvents, hooks.TaskCompleted)
	if !ok {
		t.Fatalf("expected TaskCompleted, got %+v", eventTypes(resp.HookEvents))
	}
	if completedP.TaskID != createdP.TaskID || completedP.Status != "completed" {
		t.Fatalf("completed payload = %+v (created=%+v)", completedP, createdP)
	}
}

// TestWiringPreSkillShellCommandFiresBeforeSafety 守住 PreSkillShellCommand
// 接线：PreToolUse 的 bash command 面在 safety 评估前发事件（phase=
// pre_safety，载荷携带命令原文）；record 面验证。
func TestWiringPreSkillShellCommandFiresBeforeSafety(t *testing.T) {
	rec := defaultHookRecorder()
	adapter := &runtimeHookAdapter{recorder: rec}
	_, err := adapter.PreToolUse(context.Background(), hooks.ToolUsePayload{
		Name:   "bash",
		Params: map[string]any{"command": "echo hello"},
	})
	if err != nil {
		t.Fatalf("PreToolUse: %v", err)
	}
	p, ok := findPayload[hooks.SkillShellCommandPayload](rec.Drain(), hooks.PreSkillShellCommand)
	if !ok {
		t.Fatal("expected PreSkillShellCommand event")
	}
	if p.Command != "echo hello" || p.Phase != "pre_safety" {
		t.Fatalf("payload = %+v", p)
	}
	// 非 bash（无 command 参数）不发。
	rec2 := defaultHookRecorder()
	adapter2 := &runtimeHookAdapter{recorder: rec2}
	if _, err := adapter2.PreToolUse(context.Background(), hooks.ToolUsePayload{
		Name:   "echo",
		Params: map[string]any{"text": "hi"},
	}); err != nil {
		t.Fatalf("PreToolUse echo: %v", err)
	}
	for _, evt := range rec2.Drain() {
		if evt.Type == hooks.PreSkillShellCommand {
			t.Fatal("non-shell tool must not fire PreSkillShellCommand")
		}
	}
}

func eventTypes(events []hooks.Event) []hooks.EventType {
	types := make([]hooks.EventType, 0, len(events))
	for _, evt := range events {
		types = append(types, evt.Type)
	}
	return types
}

var _ = message.History{}
var _ = middleware.NewChain(nil)
