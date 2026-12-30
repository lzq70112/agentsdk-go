package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/config"
	hooks "github.com/lzq70112/agentsdk-go/pkg/hooks"
)

// 票 12 P2：hooks 高频事件族 ≥6 事件接入（PreCompact/PostCompact/
// PreModelSwitch/PostModelSwitch/FileChanged/Notification）。接线点对照：
// - Pre/PostCompact → compactor 触发全量压缩前后；
// - Pre/PostModelSwitch → selectTurnModel 选中非默认模型（命名/档位/映射切换）时；
// - FileChanged → bash 执行后检测到已读文件被外部改动；
// - Notification → 官方 Notification 面等价物（会话级提示）。

func TestHooksConfigAcceptsHighFrequencyEvents(t *testing.T) {
	data := []byte(`{
		"hooks": {
			"PreCompact": [{"matcher": "*", "hooks": [{"type": "command", "command": "echo pre-compact"}]}],
			"PostCompact": [{"matcher": "*", "hooks": [{"type": "command", "command": "echo post-compact"}]}],
			"PreModelSwitch": [{"matcher": "*", "hooks": [{"type": "command", "command": "echo pre-model"}]}],
			"PostModelSwitch": [{"matcher": "*", "hooks": [{"type": "command", "command": "echo post-model"}]}],
			"FileChanged": [{"matcher": "*", "hooks": [{"type": "command", "command": "echo file-changed"}]}],
			"Notification": [{"matcher": "*", "hooks": [{"type": "command", "command": "echo notify"}]}]
		}
	}`)
	var cfg config.Settings
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	h := cfg.Hooks
	if len(h.PreCompact) != 1 || len(h.PostCompact) != 1 || len(h.PreModelSwitch) != 1 ||
		len(h.PostModelSwitch) != 1 || len(h.FileChanged) != 1 || len(h.Notification) != 1 {
		t.Fatalf("high-frequency hook events must parse, got %+v", h)
	}
	if h.PreCompact[0].Hooks[0].Command != "echo pre-compact" {
		t.Fatalf("command not parsed: %+v", h.PreCompact[0])
	}
}

func TestBuildSettingsHooksRegistersHighFrequencyEvents(t *testing.T) {
	var cfg config.Settings
	if err := json.Unmarshal([]byte(`{
		"hooks": {
			"PreCompact": [{"matcher": "*", "hooks": [{"type": "command", "command": "echo pre-compact"}]}],
			"FileChanged": [{"matcher": "*", "hooks": [{"type": "command", "command": "echo file-changed"}]}]
		}
	}`), &cfg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	registered := buildSettingsHooks(&cfg, "")
	var events []string
	for _, h := range registered {
		events = append(events, string(h.Event))
	}
	joined := strings.Join(events, ",")
	if !strings.Contains(joined, "PreCompact") || !strings.Contains(joined, "FileChanged") {
		t.Fatalf("settings hooks must register PreCompact/FileChanged, got %v", events)
	}
}

func TestRuntimeHookAdapterPublishesHighFrequencyEvents(t *testing.T) {
	rec := &hookRecorder{}
	h := &runtimeHookAdapter{recorder: rec}

	if err := h.PreCompact(context.Background(), hooks.PreCompactPayload{SessionID: "s", Trigger: "auto"}); err != nil {
		t.Fatalf("PreCompact: %v", err)
	}
	if err := h.PostCompact(context.Background(), hooks.PostCompactPayload{SessionID: "s", Trigger: "auto", SummaryChars: 42}); err != nil {
		t.Fatalf("PostCompact: %v", err)
	}
	if err := h.PreModelSwitch(context.Background(), hooks.ModelSwitchPayload{SessionID: "s", From: "a", To: "b"}); err != nil {
		t.Fatalf("PreModelSwitch: %v", err)
	}
	if err := h.PostModelSwitch(context.Background(), hooks.ModelSwitchPayload{SessionID: "s", From: "a", To: "b"}); err != nil {
		t.Fatalf("PostModelSwitch: %v", err)
	}
	if err := h.FileChanged(context.Background(), hooks.FileChangedPayload{SessionID: "s", Files: []string{"/tmp/x.go"}}); err != nil {
		t.Fatalf("FileChanged: %v", err)
	}
	if err := h.Notification(context.Background(), hooks.NotificationPayload{SessionID: "s", Message: "turn completed"}); err != nil {
		t.Fatalf("Notification: %v", err)
	}

	var seen []hooks.EventType
	for _, evt := range rec.events {
		seen = append(seen, evt.Type)
	}
	for _, want := range []hooks.EventType{hooks.PreCompact, hooks.PostCompact, hooks.PreModelSwitch, hooks.PostModelSwitch, hooks.FileChanged, hooks.Notification} {
		found := false
		for _, got := range seen {
			if got == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("event %s not recorded, seen=%v", want, seen)
		}
	}
}
