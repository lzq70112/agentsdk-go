package hooks

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

var errTest = errors.New("boom failed")

// 票 05：hooks 事件面扩展第二批——payload 结构对照官方 hooks.md 参数表逐字段
// 断言（envelope 平铺 + hook_event_name + session_id + cwd）。

func mustPayload(t *testing.T, evt Event) map[string]any {
	t.Helper()
	data, err := buildPayload(evt)
	if err != nil {
		t.Fatalf("buildPayload: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if m["hook_event_name"] != string(evt.Type) {
		t.Fatalf("hook_event_name = %v, want %v", m["hook_event_name"], evt.Type)
	}
	return m
}

func TestPayloadUserPromptSubmit(t *testing.T) {
	m := mustPayload(t, Event{Type: UserPromptSubmit, SessionID: "s1", Payload: UserPromptSubmitPayload{
		Prompt: "hello world",
	}})
	if m["prompt"] != "hello world" {
		t.Fatalf("prompt = %v", m["prompt"])
	}
	if m["session_id"] != "s1" {
		t.Fatalf("session_id = %v", m["session_id"])
	}
}

func TestPayloadPostToolUseFailure(t *testing.T) {
	m := mustPayload(t, Event{Type: PostToolUseFailure, SessionID: "s1", Payload: ToolResultPayload{
		Name:      "Bash",
		Params:    map[string]any{"command": "boom"},
		ToolUseID: "tu-1",
		Result:    "partial",
		Duration:  1500 * time.Millisecond,
		Err:       errTest,
	}})
	if m["tool_name"] != "Bash" {
		t.Fatalf("tool_name = %v", m["tool_name"])
	}
	if m["tool_use_id"] != "tu-1" {
		t.Fatalf("tool_use_id = %v", m["tool_use_id"])
	}
	if m["error"] != "boom failed" {
		t.Fatalf("error = %v", m["error"])
	}
	if m["is_error"] != true {
		t.Fatalf("is_error = %v", m["is_error"])
	}
	if m["duration_ms"] != float64(1500) {
		t.Fatalf("duration_ms = %v", m["duration_ms"])
	}
}

func TestPayloadTaskCreatedCompleted(t *testing.T) {
	m := mustPayload(t, Event{Type: TaskCreated, SessionID: "s1", Payload: TaskEventPayload{
		TaskID:      "task-1",
		Subject:     "do thing",
		Description: "detail",
		Status:      "pending",
		BlockedBy:   []string{"task-0"},
	}})
	if m["task_id"] != "task-1" || m["subject"] != "do thing" || m["status"] != "pending" {
		t.Fatalf("task created payload = %v", m)
	}
	blocked, ok := m["blocked_by"].([]any)
	if !ok || len(blocked) != 1 || blocked[0] != "task-0" {
		t.Fatalf("blocked_by = %v", m["blocked_by"])
	}

	m2 := mustPayload(t, Event{Type: TaskCompleted, SessionID: "s1", Payload: TaskEventPayload{
		TaskID: "task-1", Subject: "do thing", Status: "completed",
	}})
	if m2["status"] != "completed" {
		t.Fatalf("completed status = %v", m2["status"])
	}
}

func TestPayloadInterrupt(t *testing.T) {
	m := mustPayload(t, Event{Type: Interrupt, SessionID: "s1", Payload: InterruptPayload{
		Reason: "user_requested",
	}})
	if m["reason"] != "user_requested" {
		t.Fatalf("reason = %v", m["reason"])
	}
}

func TestPayloadCwdChanged(t *testing.T) {
	m := mustPayload(t, Event{Type: CwdChanged, SessionID: "s1", Payload: CwdChangedPayload{
		From: "/old", To: "/new", Source: "bash_cd",
	}})
	if m["from"] != "/old" || m["to"] != "/new" || m["source"] != "bash_cd" {
		t.Fatalf("cwd changed payload = %v", m)
	}
}

func TestPayloadStopFailure(t *testing.T) {
	m := mustPayload(t, Event{Type: StopFailure, SessionID: "s1", Payload: StopFailurePayload{
		Reason:        "stop hook blocked",
		BlockingError: "missing fix",
		Reinjections:  3,
	}})
	if m["reason"] != "stop hook blocked" || m["blocking_error"] != "missing fix" || m["reinjections"] != float64(3) {
		t.Fatalf("stop failure payload = %v", m)
	}
}

func TestPayloadPermissionRequestDenied(t *testing.T) {
	m := mustPayload(t, Event{Type: PermissionRequest, SessionID: "s1", Payload: PermissionEventPayload{
		ToolName: "Bash", Params: map[string]any{"command": "ls"}, Mode: "default", Reason: "needs approval",
	}})
	if m["tool_name"] != "Bash" || m["mode"] != "default" {
		t.Fatalf("permission request payload = %v", m)
	}

	m2 := mustPayload(t, Event{Type: PermissionDenied, SessionID: "s1", Payload: PermissionEventPayload{
		ToolName: "Bash", Mode: "default", Reason: "rejected by user",
	}})
	if m2["reason"] != "rejected by user" {
		t.Fatalf("permission denied payload = %v", m2)
	}
}

func TestPayloadPostToolBatch(t *testing.T) {
	m := mustPayload(t, Event{Type: PostToolBatch, SessionID: "s1", Payload: ToolBatchPayload{
		ToolUseIDs: []string{"tu-1", "tu-2"},
		ToolNames:  []string{"Read", "Grep"},
		Count:      2,
		Failed:     1,
	}})
	if m["count"] != float64(2) || m["failed"] != float64(1) {
		t.Fatalf("batch payload = %v", m)
	}
	ids, ok := m["tool_use_ids"].([]any)
	if !ok || len(ids) != 2 || ids[0] != "tu-1" {
		t.Fatalf("tool_use_ids = %v", m["tool_use_ids"])
	}
}

func TestPayloadSetup(t *testing.T) {
	m := mustPayload(t, Event{Type: Setup, SessionID: "s1", Payload: SetupPayload{Source: "startup"}})
	if m["source"] != "startup" {
		t.Fatalf("source = %v", m["source"])
	}
}

func TestPayloadInstructionsLoaded(t *testing.T) {
	m := mustPayload(t, Event{Type: InstructionsLoaded, SessionID: "s1", Payload: InstructionsLoadedPayload{
		Path: "/proj/AGENTS.md", Kind: "agents_md", Chars: 120,
	}})
	if m["path"] != "/proj/AGENTS.md" || m["kind"] != "agents_md" || m["chars"] != float64(120) {
		t.Fatalf("instructions loaded payload = %v", m)
	}
}

func TestPayloadConfigChange(t *testing.T) {
	m := mustPayload(t, Event{Type: ConfigChange, SessionID: "s1", Payload: ConfigChangePayload{
		Source: "update_settings", Keys: []string{"hooks.Stop"},
	}})
	if m["source"] != "update_settings" {
		t.Fatalf("source = %v", m["source"])
	}
	keys, ok := m["keys"].([]any)
	if !ok || len(keys) != 1 || keys[0] != "hooks.Stop" {
		t.Fatalf("keys = %v", m["keys"])
	}
}

func TestPayloadPreSkillShellCommand(t *testing.T) {
	m := mustPayload(t, Event{Type: PreSkillShellCommand, SessionID: "s1", Payload: SkillShellCommandPayload{
		SkillName: "deploy", Command: "make build", Phase: "pre",
	}})
	if m["skill_name"] != "deploy" || m["command"] != "make build" {
		t.Fatalf("skill shell payload = %v", m)
	}
}

func TestPayloadDirectoryAdded(t *testing.T) {
	m := mustPayload(t, Event{Type: DirectoryAdded, SessionID: "s1", Payload: DirectoryAddedPayload{
		Path: "/proj/sub", Source: "worktree_enter",
	}})
	if m["path"] != "/proj/sub" || m["source"] != "worktree_enter" {
		t.Fatalf("directory added payload = %v", m)
	}
}

// 票 05 遗留复核：WorktreeCreate/Remove payload 平铺（path/branch）与
// validateEvent 接受面。
func TestPayloadWorktreeCreateRemove(t *testing.T) {
	m := mustPayload(t, Event{Type: WorktreeCreate, SessionID: "s1", Payload: WorktreeEventPayload{
		Path: "/repo/wt-fix1", Branch: "agent-wt/fix1",
	}})
	if m["path"] != "/repo/wt-fix1" || m["branch"] != "agent-wt/fix1" {
		t.Fatalf("worktree create payload = %v", m)
	}
	m = mustPayload(t, Event{Type: WorktreeRemove, SessionID: "s1", Payload: WorktreeEventPayload{
		Path: "/repo/wt-fix1", Branch: "agent-wt/fix1",
	}})
	if m["path"] != "/repo/wt-fix1" {
		t.Fatalf("worktree remove payload = %v", m)
	}
	if err := validateEvent(WorktreeCreate); err != nil {
		t.Fatalf("validateEvent WorktreeCreate: %v", err)
	}
	if err := validateEvent(WorktreeRemove); err != nil {
		t.Fatalf("validateEvent WorktreeRemove: %v", err)
	}
	if got := extractMatcherTarget(WorktreeCreate, WorktreeEventPayload{Path: "/p"}); got != "" {
		t.Fatalf("WorktreeCreate target = %q, want empty", got)
	}
}

// Selector matcher target 语义：任务事件按 task_id、权限事件按工具名匹配。
func TestMatcherTargetsBatch2(t *testing.T) {
	if got := extractMatcherTarget(TaskCreated, TaskEventPayload{TaskID: "task-7"}); got != "task-7" {
		t.Fatalf("TaskCreated target = %q", got)
	}
	if got := extractMatcherTarget(TaskCompleted, TaskEventPayload{TaskID: "task-8"}); got != "task-8" {
		t.Fatalf("TaskCompleted target = %q", got)
	}
	if got := extractMatcherTarget(PermissionRequest, PermissionEventPayload{ToolName: "Bash"}); got != "Bash" {
		t.Fatalf("PermissionRequest target = %q", got)
	}
	if got := extractMatcherTarget(PermissionDenied, PermissionEventPayload{ToolName: "Bash"}); got != "Bash" {
		t.Fatalf("PermissionDenied target = %q", got)
	}
	if got := extractMatcherTarget(PostToolUseFailure, ToolResultPayload{Name: "Bash"}); got != "Bash" {
		t.Fatalf("PostToolUseFailure target = %q", got)
	}
	if got := extractMatcherTarget(PreSkillShellCommand, SkillShellCommandPayload{SkillName: "deploy"}); got != "deploy" {
		t.Fatalf("PreSkillShellCommand target = %q", got)
	}
	for _, typ := range []EventType{UserPromptSubmit, Interrupt, CwdChanged, StopFailure, Setup, InstructionsLoaded, ConfigChange, DirectoryAdded, PostToolBatch} {
		if got := extractMatcherTarget(typ, nil); got != "" {
			t.Fatalf("%s target = %q, want empty", typ, got)
		}
	}
}
