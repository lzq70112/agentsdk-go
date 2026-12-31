package api

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/config"
	hooks "github.com/lzq70112/agentsdk-go/pkg/hooks"
	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/middleware"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// 票 12 遗留接线（TC-1205/TC-1206）：ModelSwitch/FileChanged/Notification 三
// 触发点 runtime 接线 + SubagentComplete 自有扩展标注。本文件验证三事件在真
// 实触发点发出且能被 hook 捕获（record 面 + settings command 面各一）。

// drainEventTypes 抽取录制事件里的全部事件类型。
func drainEventTypes(rec *hookRecorder) []hooks.EventType {
	types := make([]hooks.EventType, 0, len(rec.events))
	for _, evt := range rec.Drain() {
		types = append(types, evt.Type)
	}
	return types
}

func containsEvent(types []hooks.EventType, want hooks.EventType) bool {
	for _, t := range types {
		if t == want {
			return true
		}
	}
	return false
}

// TestSessionModelSwitchesRecordsBaselineThenSwitch 切换判定语义：首次记录只
// 建基线不触发（"切换"需要一个此前模型），同标识复跑不触发，标识变化才触发。
func TestSessionModelSwitchesRecordsBaselineThenSwitch(t *testing.T) {
	s := newSessionModelSwitches()
	if _, switched := s.record("s1", "haiku"); switched {
		t.Fatal("first record must establish baseline, not fire")
	}
	if _, switched := s.record("s1", "haiku"); switched {
		t.Fatal("same model must not fire")
	}
	prev, switched := s.record("s1", "opus")
	if !switched || prev != "haiku" {
		t.Fatalf("model change must fire with prev=haiku, got prev=%q switched=%v", prev, switched)
	}
	// 空 sessionID 不记账不触发。
	if _, switched := s.record("", "haiku"); switched {
		t.Fatal("blank session must not fire")
	}
}

// TestRuntimeEmitsPrePostModelSwitchOnTierChange 守住 ModelSwitch 接线：同一
// 会话首回合默认模型（基线），第二回合请求档位覆盖 → 选中档位模型，事件按
// Pre（模型调用前）→ Post（回合收尾后）顺序发出，载荷携带 From/To。
func TestRuntimeEmitsPrePostModelSwitchOnTierChange(t *testing.T) {
	reg := tool.NewRegistry()
	exec := tool.NewExecutor(reg, nil)
	defaultModel := &mockModel{name: "default"}
	haiku := &mockModel{name: "haiku"}
	rt := &Runtime{
		registry: reg,
		executor: exec,
		opts: Options{
			Model: defaultModel,
			ModelPool: map[ModelTier]model.Model{
				ModelTierLow: haiku,
			},
		},
		modelSwitches: newSessionModelSwitches(),
	}

	turn := func(tier ModelTier) (*hookRecorder, error) {
		rec := &hookRecorder{}
		prep := preparedRun{
			ctx:        context.Background(),
			prompt:     "hi",
			history:    message.NewHistory(),
			normalized: Request{SessionID: "s-model-switch", Model: tier},
			recorder:   rec,
		}
		_, err := rt.runAgentWithMiddleware(prep)
		return rec, err
	}

	if _, err := turn(""); err != nil { // baseline: default
		t.Fatalf("turn 1: %v", err)
	}
	rec, err := turn(ModelTierLow)
	if err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	types := drainEventTypes(rec)
	preIdx, postIdx := -1, -1
	for i, tt := range types {
		if tt == hooks.PreModelSwitch && preIdx == -1 {
			preIdx = i
		}
		if tt == hooks.PostModelSwitch {
			postIdx = i
		}
	}
	if preIdx == -1 || postIdx == -1 {
		t.Fatalf("expected Pre/PostModelSwitch events, got %v", types)
	}
	if preIdx > postIdx {
		t.Fatalf("PreModelSwitch must precede PostModelSwitch, got %v", types)
	}
	// 第三回合同档位复跑：无新切换事件。
	rec, err = turn(ModelTierLow)
	if err != nil {
		t.Fatalf("turn 3: %v", err)
	}
	if containsEvent(drainEventTypes(rec), hooks.PreModelSwitch) {
		t.Fatal("same tier rerun must not fire ModelSwitch again")
	}
}

// TestRuntimeFileChangedHookFiresOnBashMutation 守住 FileChanged 接线：read 过
// 的文件被 bash 改动 → FileChanged 事件携带该文件路径，且重读注记保留。
func TestRuntimeFileChangedHookFiresOnBashMutation(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(target, []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := &hookRecorder{}
	rtExec := newStaleHintExecutor(t, dir)
	rtExec.hooks = &runtimeHookAdapter{recorder: rec}

	readViaTool(t, rtExec, "r1", target)
	runBash(t, rtExec, "b1", dir, "echo two >> a.txt")

	types := drainEventTypes(rec)
	if !containsEvent(types, hooks.FileChanged) {
		t.Fatalf("expected FileChanged event, got %v", types)
	}
	for _, evt := range rec.events {
		if evt.Type != hooks.FileChanged {
			continue
		}
		payload, ok := evt.Payload.(hooks.FileChangedPayload)
		if !ok {
			t.Fatalf("FileChanged payload type = %T", evt.Payload)
		}
		if payload.SessionID != "sess-stale-hint" {
			t.Fatalf("FileChanged session = %q", payload.SessionID)
		}
		if len(payload.Files) != 1 || !strings.HasSuffix(payload.Files[0], "a.txt") {
			t.Fatalf("FileChanged files = %v, want a.txt", payload.Files)
		}
	}
	// 未改文件的 bash：不再发事件。
	rec.events = nil
	runBash(t, rtExec, "b2", dir, "echo unrelated")
	if containsEvent(drainEventTypes(rec), hooks.FileChanged) {
		t.Fatal("unchanged bash must not fire FileChanged")
	}
}

// TestRuntimeNotificationHookFiresOnPermissionAndTurnComplete 守住 Notification
// 接线两触发面：default 模式下非只读工具需审批 → 需审批通知；回合正常收尾 →
// 回合完成通知。settings 配置的 command hook（echo 固定文件）验证事件真的走
// hooks executor 被 hook 捕获。
func TestRuntimeNotificationHookFiresOnPermissionAndTurnComplete(t *testing.T) {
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
			Hooks: &config.HooksConfig{
				Notification: []config.HookMatcherEntry{{Matcher: "*", Hooks: []config.HookDefinition{{
					Type:    "command",
					Command: "echo {}",
				}}}},
				FileChanged: []config.HookMatcherEntry{{Matcher: "*", Hooks: []config.HookDefinition{{
					Type:    "command",
					Command: "echo {}",
				}}}},
			},
		},
		AutoCompact: CompactConfig{Enabled: false},
	})
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	defer rt.Close()

	resp, runErr := rt.Run(ctx, Request{SessionID: "s-notify", Prompt: "go"})
	if runErr != nil {
		t.Fatalf("run: %v", runErr)
	}
	var permissionNotification, turnNotification bool
	for _, evt := range resp.HookEvents {
		if evt.Type != hooks.Notification {
			continue
		}
		payload, ok := evt.Payload.(hooks.NotificationPayload)
		if !ok {
			t.Fatalf("Notification payload type = %T", evt.Payload)
		}
		if payload.SessionID != "s-notify" {
			t.Fatalf("Notification session = %q", payload.SessionID)
		}
		switch {
		case strings.Contains(payload.Message, "Permission needed"):
			permissionNotification = true
		case strings.Contains(payload.Message, "Turn completed"):
			turnNotification = true
		}
	}
	if !permissionNotification {
		t.Fatalf("expected permission-needed notification, got %+v", resp.HookEvents)
	}
	if !turnNotification {
		t.Fatal("expected turn-completed notification")
	}
}

// TestRunLoopNotificationOnTurnComplete 直接钉 runLoop 收尾通知面：正常收尾
// → "Turn completed" 通知进录制；模型错误路径不经过收尾分支（不补发）。
func TestRunLoopNotificationOnTurnComplete(t *testing.T) {
	reg := tool.NewRegistry()
	exec := tool.NewExecutor(reg, nil)
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", Content: "done"}},
	}}
	rt := &Runtime{registry: reg, executor: exec}
	rec := &hookRecorder{}
	hookAdapter := &runtimeHookAdapter{recorder: rec}
	prep := preparedRun{
		ctx:        context.Background(),
		prompt:     "hi",
		history:    message.NewHistory(),
		normalized: Request{SessionID: "s-notify-loop"},
		recorder:   rec,
	}
	toolExec := &runtimeToolExecutor{executor: exec, hooks: hookAdapter, history: prep.history, host: "localhost", sessionID: "s-notify-loop"}
	if _, err := rt.runLoop(prep, mdl, hookAdapter, toolExec, middleware.NewChain(nil), false); err != nil {
		t.Fatalf("runLoop: %v", err)
	}
	types := drainEventTypes(rec)
	if !containsEvent(types, hooks.Notification) {
		t.Fatalf("expected Notification on turn completion, got %v", types)
	}
}
