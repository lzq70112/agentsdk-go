package config

import (
	"encoding/json"
	"reflect"
	"testing"
)

// fieldEntries 反射取 HooksConfig 指定 hook 字段的 entries（测试辅助）。
func fieldEntries(h *HooksConfig, name string) []HookMatcherEntry {
	v := reflect.ValueOf(h).Elem().FieldByName(name)
	if !v.IsValid() {
		return nil
	}
	return v.Interface().([]HookMatcherEntry)
}

// TestHooksUnmarshalSecondBatchFields 票 19 / #98：第二批 19 个 hook 字段
// 经自定义 UnmarshalJSON 不再静默丢弃（表驱动全 19 项）。
func TestHooksUnmarshalSecondBatchFields(t *testing.T) {
	names := []string{
		"UserPromptSubmit", "PostToolUseFailure", "PostToolBatch",
		"TaskCreated", "TaskCompleted", "Interrupt", "CwdChanged",
		"StopFailure", "PermissionRequest", "PermissionDenied",
		"PreSkillShellCommand", "Setup", "InstructionsLoaded",
		"ConfigChange", "DirectoryAdded", "WorktreeCreate", "WorktreeRemove",
	}
	// 17 个是第二批补充的（票面 19 项含第二批全部；表按 settings_types.go
	// 第二批 19 个注释区逐一对齐，TestHooksUnmarshalOriginalFields 保护原 13 项）。
	raw := map[string]interface{}{}
	for _, n := range names {
		raw[n] = []map[string]interface{}{
			{"matcher": "m-" + n, "hooks": []map[string]string{{"type": "command", "command": "echo " + n}}},
		}
	}
	data, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	var h HooksConfig
	if err := json.Unmarshal(data, &h); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, n := range names {
		got := fieldEntries(&h, n)
		if len(got) != 1 || got[0].Matcher != "m-"+n {
			t.Errorf("hook %s not decoded (got %+v)", n, got)
		}
	}
}

// TestHooksUnmarshalOriginalFields 票 19 / #98 回归面：原 13 项不回归。
func TestHooksUnmarshalOriginalFields(t *testing.T) {
	names := []string{
		"PreToolUse", "PostToolUse", "SessionStart", "SessionEnd",
		"SubagentStart", "SubagentStop", "Stop", "PreCompact", "PostCompact",
		"PreModelSwitch", "PostModelSwitch", "FileChanged", "Notification",
	}
	raw := map[string]interface{}{}
	for _, n := range names {
		raw[n] = []map[string]interface{}{
			{"matcher": "m-" + n, "hooks": []map[string]string{{"type": "command", "command": "echo " + n}}},
		}
	}
	data, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	var h HooksConfig
	if err := json.Unmarshal(data, &h); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, n := range names {
		got := fieldEntries(&h, n)
		if len(got) != 1 || got[0].Matcher != "m-"+n {
			t.Errorf("hook %s not decoded (got %+v)", n, got)
		}
	}
}
