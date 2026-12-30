package hooks

import (
	"fmt"
	"time"
)

// EventType enumerates all hookable lifecycle events supported by the SDK.
// Keeping the list small and explicit prevents accidental proliferation of
// loosely defined event names.
type EventType string

const (
	PreToolUse    EventType = "PreToolUse"
	PostToolUse   EventType = "PostToolUse"
	SessionStart  EventType = "SessionStart"
	SessionEnd    EventType = "SessionEnd"
	Stop          EventType = "Stop"
	SubagentStart EventType = "SubagentStart"
	SubagentStop  EventType = "SubagentStop"
	// SubagentComplete 为本项目自有扩展（非官方 hooks.md 事件目录成员，票 12
	// 约定）：后台子代理结束时发布，携带 TaskID/Name/Status/Output 等富载荷，
	// 供 IM 前端推送结果卡。官方对照事件是 SubagentStop（子代理停止信号）。
	SubagentComplete EventType = "SubagentComplete"

	// 票 12 P2：hooks 高频事件族（对照官方 hooks.md 事件目录的压缩/模型
	// 切换/文件变更/通知四族）。Pre/PostCompact 与 Pre/PostModelSwitch 与
	// 官方同名同语义；FileChanged/Notification 为本项目命名变体。
	PreCompact      EventType = "PreCompact"
	PostCompact     EventType = "PostCompact"
	PreModelSwitch  EventType = "PreModelSwitch"
	PostModelSwitch EventType = "PostModelSwitch"
	FileChanged     EventType = "FileChanged"
	Notification    EventType = "Notification"

	// 票 05：hooks 事件面扩展第二批（官方语义对照 code.claude.com/docs/en/hooks）。
	UserPromptSubmit     EventType = "UserPromptSubmit"
	PostToolUseFailure   EventType = "PostToolUseFailure"
	PostToolBatch        EventType = "PostToolBatch" // 本项目变体：并行工具批次完成（官方无单一对应）
	TaskCreated          EventType = "TaskCreated"
	TaskCompleted        EventType = "TaskCompleted"
	Interrupt            EventType = "Interrupt"
	CwdChanged           EventType = "CwdChanged"
	StopFailure          EventType = "StopFailure"
	PermissionRequest    EventType = "PermissionRequest"
	PermissionDenied     EventType = "PermissionDenied"
	PreSkillShellCommand EventType = "PreSkillShellCommand" // 本项目变体：skill shell 前置检查点（safety 前）
	Setup                EventType = "Setup"
	InstructionsLoaded   EventType = "InstructionsLoaded"
	ConfigChange         EventType = "ConfigChange"
	DirectoryAdded       EventType = "DirectoryAdded"
	// WorktreeCreate/Remove：agent 主动工作树出入口（票 08 EnterWorktree/
	// ExitWorktree 为触发点；票 05 遗留复核补接）。
	WorktreeCreate EventType = "WorktreeCreate"
	WorktreeRemove EventType = "WorktreeRemove"
)

// Event represents a single occurrence in the system. It is intentionally
// lightweight; any structured payloads are stored in the Payload field.
type Event struct {
	ID        string      // optional explicit identifier; generated when empty
	Type      EventType   // required
	Timestamp time.Time   // auto-populated when zero
	SessionID string      // optional session identifier for hook payloads
	RequestID string      // optional request identifier for distributed tracing
	Payload   interface{} // optional, type asserted by hook executors
}

// Validate performs cheap sanity checks for callers that need stronger
// contracts than the zero-value guarantees.
func (e Event) Validate() error {
	if e.Type == "" {
		return fmt.Errorf("events: missing type")
	}
	return nil
}

// ToolUsePayload is emitted before tool execution.
type ToolUsePayload struct {
	Name      string
	Params    map[string]any
	ToolUseID string // unique identifier for this tool use
}

// ToolResultPayload is emitted after tool execution.
type ToolResultPayload struct {
	Name      string
	Params    map[string]any // original tool input params
	ToolUseID string         // matches the ToolUsePayload.ToolUseID
	Result    any
	Duration  time.Duration
	Err       error
}

// SessionStartPayload is emitted when a session starts.
type SessionStartPayload struct {
	SessionID string
	Source    string // entry point source (e.g., "cli", "api")
	Model     string // model being used
	AgentType string // agent type (e.g., "main", "subagent")
	Metadata  map[string]any
}

// SessionEndPayload is emitted when a session ends.
type SessionEndPayload struct {
	SessionID string
	Reason    string // reason for ending (e.g., "user_exit", "error")
	Metadata  map[string]any
}

// StopPayload indicates a stop notification for the main agent.
type StopPayload struct {
	Reason         string
	BlockingError  string
	StopHookActive bool // whether a stop hook is currently active
}

// SubagentStopPayload is emitted when a subagent stops independently.
type SubagentStopPayload struct {
	Name           string
	Reason         string
	AgentID        string // unique identifier for the subagent instance
	AgentType      string // type of the subagent
	TranscriptPath string // path to the subagent transcript file
	StopHookActive bool   // whether a stop hook is currently active
}

// SubagentStartPayload is emitted when a subagent starts.
type SubagentStartPayload struct {
	Name      string
	AgentID   string         // unique identifier for the subagent instance
	AgentType string         // type of the subagent
	Metadata  map[string]any // optional metadata
}

// PreCompactPayload is emitted before a full compaction runs.
type PreCompactPayload struct {
	SessionID string
	Trigger   string // "auto" (threshold) | "manual" | "reactive"
}

// PostCompactPayload is emitted after a full compaction completed.
type PostCompactPayload struct {
	SessionID    string
	Trigger      string
	SummaryChars int
}

// ModelSwitchPayload is emitted around a model switch (turn-level selection
// change vs the session's previously used model).
type ModelSwitchPayload struct {
	SessionID string
	From      string
	To        string
}

// FileChangedPayload is emitted when externally-modified read files are
// detected (e.g. after a bash command mutated files the model had read).
type FileChangedPayload struct {
	SessionID string
	Files     []string
}

// NotificationPayload is the official Notification-face equivalent: a
// session-level notice (turn completed, permission needed, ...).
type NotificationPayload struct {
	SessionID string
	Message   string
}

// SubagentCompletePayload is emitted when a background subagent finishes.
type SubagentCompletePayload struct {
	TaskID string
	Name   string
	Status string // "success" | "error"
	Output string // truncated to 2000 chars
	Error  string
	// 以下字段由内置 subagent tool 的类型化派发携带；原生异步机制留零值。
	AgentType    string        // 子 agent 类型名
	Duration     time.Duration // 子 agent 执行耗时
	OutputLength int           // 输出原始长度（截断前）
}

// 票 05：hooks 事件面扩展第二批的 payload 结构。字段对照官方 hooks.md 各事件
// 参数表（envelope 平铺由 buildPayload 负责，此处只存结构化载荷）。

// UserPromptSubmitPayload is emitted at turn entry when the user prompt is
// about to enter the run loop.
type UserPromptSubmitPayload struct {
	Prompt string
}

// ToolBatchPayload is emitted when a parallel tool-call batch completes
// (project variant; official surface has per-tool PostToolUse only).
type ToolBatchPayload struct {
	ToolUseIDs []string
	ToolNames  []string
	Count      int
	Failed     int
}

// TaskEventPayload is emitted by the shared task suite (TaskCreate/TaskUpdate
// completed transitions), carrying the entry snapshot.
type TaskEventPayload struct {
	TaskID      string
	Subject     string
	Description string
	Status      string
	BlockedBy   []string
}

// InterruptPayload is emitted when a running turn is canceled via
// CancelSession (the cancel.go path).
type InterruptPayload struct {
	Reason string // "user_requested" | "host"
}

// CwdChangedPayload is emitted when the bash persistent working directory of a
// session changes (ticket 03 cwd probe is the trigger source).
type CwdChangedPayload struct {
	From   string
	To     string
	Source string // "bash_cd" | "worktree_enter" | "worktree_exit"
}

// StopFailurePayload is emitted when the stop-hook reinjection loop exhausts
// its budget and the turn is force-ended.
type StopFailurePayload struct {
	Reason        string
	BlockingError string
	Reinjections  int
}

// PermissionEventPayload is emitted at the approval trigger (PermissionRequest)
// and at the decision (PermissionDenied) branches of the permission chain.
type PermissionEventPayload struct {
	ToolName string
	Params   map[string]any
	Mode     string
	Reason   string
}

// SkillShellCommandPayload is emitted before the hooks safety check evaluates a
// shell command (project variant of PreSkillShellCommand; trigger point is the
// SafetyCheck gate in PreToolUse).
type SkillShellCommandPayload struct {
	SkillName string
	Command   string
	Phase     string
}

// SetupPayload is emitted once per session at the first turn entry.
type SetupPayload struct {
	Source string // "startup"
}

// InstructionsLoadedPayload is emitted when project instructions (AGENTS.md
// family) are injected into the session.
type InstructionsLoadedPayload struct {
	Path  string
	Kind  string // "agents_md" | "claude_md"
	Chars int
}

// ConfigChangePayload is emitted when the in-memory settings snapshot changes
// via UpdateSettings.
type ConfigChangePayload struct {
	Source string
	Keys   []string
}

// WorktreeEventPayload is emitted when an agent enters (WorktreeCreate) or
// exits (WorktreeRemove) a dedicated git worktree via EnterWorktree/ExitWorktree.
type WorktreeEventPayload struct {
	Path   string
	Branch string
}

// DirectoryAddedPayload is emitted when a session gains an additional working
// directory (worktree enter is the current trigger).
type DirectoryAddedPayload struct {
	Path   string
	Source string // "worktree_enter"
}
