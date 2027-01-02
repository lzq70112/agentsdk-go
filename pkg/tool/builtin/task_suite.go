package toolbuiltin

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// TaskCreatedEventType / TaskCompletedEventType 是 Task 四件套的条目级事件
// 协议类型，负载为 TaskEntry 快照。api 层将其适配为同名 StreamEvent 经既有
// 事件流管道透传（hooks 票 05 的 TaskCreated/TaskCompleted 触发点即消费此事件）。
const (
	TaskCreatedEventType   = "task_created"
	TaskCompletedEventType = "task_completed"
)

// TaskEntryStatus 描述共享任务条目的三态（官方 sub-agents 语义）。
type TaskEntryStatus string

const (
	TaskEntryStatusPending    TaskEntryStatus = "pending"
	TaskEntryStatusInProgress TaskEntryStatus = "in_progress"
	TaskEntryStatusCompleted  TaskEntryStatus = "completed"
)

func validTaskEntryStatus(s TaskEntryStatus) bool {
	switch s {
	case TaskEntryStatusPending, TaskEntryStatusInProgress, TaskEntryStatusCompleted:
		return true
	}
	return false
}

// TaskEntry 是共享任务清单中的一个条目：带全局唯一 id、三态与依赖列表。
type TaskEntry struct {
	ID          string          `json:"id"`
	Subject     string          `json:"subject"`
	Description string          `json:"description,omitempty"`
	// ActiveForm 是 in_progress 状态下的进行时展示标签（票 05 子项 6，
	// 官方 TaskCreate/TaskUpdate activeForm 参数）；空 = 渲染回退 subject。
	ActiveForm string          `json:"active_form,omitempty"`
	Status      TaskEntryStatus `json:"status"`
	// BlockedBy 是本条目依赖的任务 id 列表：任一未 completed 时本条目不得
	// 转 in_progress（派发被拒），全部完成自动解锁。
	BlockedBy []string  `json:"blocked_by,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// SharedTaskStore 是可跨主/子 runtime 共享的任务清单权威状态源：与 TodoWrite
// 型 TaskStore（单会话全量覆盖）不同面，条目带 id 与依赖，支持并发读写。
type SharedTaskStore struct {
	mu     sync.Mutex
	serial int
	byID   map[string]*TaskEntry
	order  []string
}

// NewSharedTaskStore 创建空共享任务清单。
func NewSharedTaskStore() *SharedTaskStore {
	return &SharedTaskStore{byID: map[string]*TaskEntry{}}
}

// Create 新建条目：id 自动分配（task-N 递增），blocked_by 引用必须已存在
// 且不得含自身 id；重复条目创建不报错（subject 不作唯一约束）。
// activeForm 为 in_progress 状态的进行时展示标签（票 05 子项 6），可空。
func (s *SharedTaskStore) Create(subject, description, activeForm string, blockedBy []string) (TaskEntry, error) {
	subject = strings.TrimSpace(subject)
	if subject == "" {
		return TaskEntry{}, fmt.Errorf("task: subject 不能为空")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	clean := make([]string, 0, len(blockedBy))
	for _, dep := range blockedBy {
		dep = strings.TrimSpace(dep)
		if dep == "" {
			continue
		}
		if dep == subject {
			return TaskEntry{}, fmt.Errorf("task: blocked_by 不能引用自身 %q", dep)
		}
		if _, ok := s.byID[dep]; !ok {
			return TaskEntry{}, fmt.Errorf("task: blocked_by 引用不存在的任务 id %q", dep)
		}
		clean = append(clean, dep)
	}
	s.serial++
	entry := &TaskEntry{
		ID:          fmt.Sprintf("task-%d", s.serial),
		Subject:     subject,
		Description: strings.TrimSpace(description),
		ActiveForm:  strings.TrimSpace(activeForm),
		Status:      TaskEntryStatusPending,
		BlockedBy:   clean,
		CreatedAt:   time.Now(),
	}
	entry.UpdatedAt = entry.CreatedAt
	s.byID[entry.ID] = entry
	s.order = append(s.order, entry.ID)
	return cloneTaskEntry(entry), nil
}

// UpdateStatus 变更条目状态：目标条目的依赖未全部 completed 时，转 in_progress
// 被拒（依赖解锁语义）；completed 的条目不可回退到 pending/in_progress。
func (s *SharedTaskStore) UpdateStatus(id string, status TaskEntryStatus) (TaskEntry, error) {
	if !validTaskEntryStatus(status) {
		return TaskEntry{}, fmt.Errorf("task: 非法状态 %q（允许 pending/in_progress/completed）", status)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.byID[id]
	if !ok {
		return TaskEntry{}, fmt.Errorf("task: 任务不存在: %s", id)
	}
	if status == TaskEntryStatusInProgress && entry.Status != TaskEntryStatusCompleted {
		for _, dep := range entry.BlockedBy {
			if s.byID[dep] != nil && s.byID[dep].Status != TaskEntryStatusCompleted {
				return TaskEntry{}, fmt.Errorf("task: %s 被依赖任务 %s（%s）阻塞，全部依赖 completed 后才能开始", id, dep, s.byID[dep].Subject)
			}
		}
	}
	if entry.Status == TaskEntryStatusCompleted && status != TaskEntryStatusCompleted {
		return TaskEntry{}, fmt.Errorf("task: %s 已 completed，不可回退到 %s", id, status)
	}
	entry.Status = status
	entry.UpdatedAt = time.Now()
	return cloneTaskEntry(entry), nil
}

// SetActiveForm 更新条目的进行时标签（票 05 子项 6，官方 TaskUpdate
// activeForm 语义）；空串清除。任务不存在时报错。
func (s *SharedTaskStore) SetActiveForm(id, activeForm string) (TaskEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.byID[id]
	if !ok {
		return TaskEntry{}, fmt.Errorf("task: 任务不存在: %s", id)
	}
	entry.ActiveForm = strings.TrimSpace(activeForm)
	entry.UpdatedAt = time.Now()
	return cloneTaskEntry(entry), nil
}

// Get 返回条目快照（深拷贝）；不存在时 ok=false。
func (s *SharedTaskStore) Get(id string) (TaskEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.byID[id]
	if !ok {
		return TaskEntry{}, false
	}
	return cloneTaskEntry(entry), true
}

// List 按创建顺序返回全部条目快照（深拷贝）。
func (s *SharedTaskStore) List() []TaskEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries := make([]TaskEntry, 0, len(s.order))
	for _, id := range s.order {
		entries = append(entries, cloneTaskEntry(s.byID[id]))
	}
	return entries
}

func cloneTaskEntry(e *TaskEntry) TaskEntry {
	c := *e
	if len(e.BlockedBy) > 0 {
		c.BlockedBy = append([]string(nil), e.BlockedBy...)
	} else {
		c.BlockedBy = nil
	}
	return c
}

// emitTaskEvent 按事件来源工具上报 Name：调用点与工具一一对应（TaskCreate→
// TaskCreate，TaskUpdate 完成→TaskUpdate），消费方据此路由（票 T27/#74，
// 原实现硬编码 "TaskCreate" 导致 TaskUpdate 事件错标）。
func emitTaskEvent(ctx context.Context, eventType, sourceTool string, entry TaskEntry) {
	if sink := tool.ToolEventSinkFromContext(ctx); sink != nil {
		sink(ctx, tool.ToolEvent{Type: eventType, Name: sourceTool, Payload: entry})
	}
}

// taskSuiteBase 是四件套工具的公共部分：共享同一 store。
type taskSuiteBase struct {
	store *SharedTaskStore
}

// Store 返回工具绑定的共享任务清单。
func (b taskSuiteBase) Store() *SharedTaskStore { return b.store }

// ---------------------------------------------------------------------------
// TaskCreate

// TaskCreateTool 创建一条共享任务（官方同名语义）。
type TaskCreateTool struct{ taskSuiteBase }

// NewTaskCreateTool 创建 TaskCreate 工具；store 为 nil 时内部新建独立实例。
func NewTaskCreateTool(store *SharedTaskStore) *TaskCreateTool {
	if store == nil {
		store = NewSharedTaskStore()
	}
	return &TaskCreateTool{taskSuiteBase{store: store}}
}

func (t *TaskCreateTool) Name() string { return "TaskCreate" }

func (t *TaskCreateTool) Description() string {
	return `在共享任务清单中创建一条任务，返回其 id。
用于跨 agent 协作的持久任务登记：主 agent 派发计划、子 agent 领取回写同一清单。
可声明 blocked_by 依赖任务 id——依赖未全部完成前本任务不能开始（in_progress 被拒）。`
}

func (t *TaskCreateTool) Schema() *tool.JSONSchema {
	return &tool.JSONSchema{
		Type: "object",
		Properties: map[string]interface{}{
			"subject": map[string]interface{}{
				"type":        "string",
				"description": "任务主题，一句话说明要达成什么。",
			},
			"description": map[string]interface{}{
				"type":        "string",
				"description": "任务详情/验收口径，可省略。",
			},
			"active_form": map[string]interface{}{
				"type":        "string",
				"description": "Present continuous label shown while this task is in_progress (e.g. \"Running tests\"); optional, falls back to subject.",
			},
			"blocked_by": map[string]interface{}{
				"type":        "array",
				"items":       map[string]interface{}{"type": "string"},
				"description": "依赖的任务 id 列表，可省略；依赖全部 completed 后本任务解锁。",
			},
		},
		Required: []string{"subject"},
	}
}

func (t *TaskCreateTool) Execute(ctx context.Context, params map[string]interface{}) (*tool.ToolResult, error) {
	subject, _ := params["subject"].(string)
	if strings.TrimSpace(subject) == "" {
		return nil, fmt.Errorf("TaskCreate: subject 不能为空")
	}
	description, _ := params["description"].(string)
	activeForm, _ := params["active_form"].(string)
	var blockedBy []string
	if raw, ok := params["blocked_by"]; ok && raw != nil {
		list, ok := raw.([]interface{})
		if !ok {
			return nil, fmt.Errorf("TaskCreate: blocked_by 必须是字符串数组")
		}
		blockedBy = make([]string, 0, len(list))
		for _, v := range list {
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("TaskCreate: blocked_by 必须是字符串数组")
			}
			blockedBy = append(blockedBy, s)
		}
	}
	entry, err := t.store.Create(subject, description, activeForm, blockedBy)
	if err != nil {
		return nil, fmt.Errorf("TaskCreate: %w", err)
	}
	emitTaskEvent(ctx, TaskCreatedEventType, "TaskCreate", entry)
	return &tool.ToolResult{Success: true, Output: renderTaskEntry(entry), Data: entry}, nil
}

// ---------------------------------------------------------------------------
// TaskGet

// TaskGetTool 按 id 返回条目快照（含依赖与状态）。
type TaskGetTool struct{ taskSuiteBase }

// NewTaskGetTool 创建 TaskGet 工具；store 为 nil 时内部新建独立实例。
func NewTaskGetTool(store *SharedTaskStore) *TaskGetTool {
	if store == nil {
		store = NewSharedTaskStore()
	}
	return &TaskGetTool{taskSuiteBase{store: store}}
}

func (t *TaskGetTool) Name() string { return "TaskGet" }

func (t *TaskGetTool) Description() string {
	return `按 id 查询共享任务清单中的一条任务，返回含依赖与状态的条目快照。`
}

func (t *TaskGetTool) Schema() *tool.JSONSchema {
	return &tool.JSONSchema{
		Type: "object",
		Properties: map[string]interface{}{
			"task_id": map[string]interface{}{"type": "string", "description": "任务 id（如 task-1）。"},
		},
		Required: []string{"task_id"},
	}
}

func (t *TaskGetTool) Execute(ctx context.Context, params map[string]interface{}) (*tool.ToolResult, error) {
	id, _ := params["task_id"].(string)
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("TaskGet: task_id 不能为空")
	}
	entry, ok := t.store.Get(strings.TrimSpace(id))
	if !ok {
		return nil, fmt.Errorf("TaskGet: 任务不存在: %s", id)
	}
	return &tool.ToolResult{Success: true, Output: renderTaskEntry(entry), Data: entry}, nil
}

// ---------------------------------------------------------------------------
// TaskUpdate

// TaskUpdateTool 变更条目状态（官方同名语义，含依赖解锁判定）。
type TaskUpdateTool struct{ taskSuiteBase }

// NewTaskUpdateTool 创建 TaskUpdate 工具；store 为 nil 时内部新建独立实例。
func NewTaskUpdateTool(store *SharedTaskStore) *TaskUpdateTool {
	if store == nil {
		store = NewSharedTaskStore()
	}
	return &TaskUpdateTool{taskSuiteBase{store: store}}
}

func (t *TaskUpdateTool) Name() string { return "TaskUpdate" }

func (t *TaskUpdateTool) Description() string {
	return `更新共享任务清单中一条任务的状态（pending/in_progress/completed）。
依赖未全部完成时把任务转为 in_progress 会被拒绝；全部依赖 completed 后自动解锁。`
}

func (t *TaskUpdateTool) Schema() *tool.JSONSchema {
	return &tool.JSONSchema{
		Type: "object",
		Properties: map[string]interface{}{
			"task_id": map[string]interface{}{"type": "string", "description": "任务 id（如 task-1）。"},
			"status": map[string]interface{}{
				"type": "string",
				"enum": []interface{}{string(TaskEntryStatusPending), string(TaskEntryStatusInProgress), string(TaskEntryStatusCompleted)},
			},
			"active_form": map[string]interface{}{
				"type":        "string",
				"description": "Present continuous label shown while this task is in_progress (e.g. \"Running tests\"); optional.",
			},
		},
		Required: []string{"task_id", "status"},
	}
}

func (t *TaskUpdateTool) Execute(ctx context.Context, params map[string]interface{}) (*tool.ToolResult, error) {
	id, _ := params["task_id"].(string)
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("TaskUpdate: task_id 不能为空")
	}
	status, _ := params["status"].(string)
	entry, err := t.store.UpdateStatus(strings.TrimSpace(id), TaskEntryStatus(strings.TrimSpace(status)))
	if err != nil {
		return nil, fmt.Errorf("TaskUpdate: %w", err)
	}
	// 票 05 子项 6：可选 active_form 更新（官方 TaskUpdate 语义）。
	if raw, ok := params["active_form"]; ok && raw != nil {
		if af, ok := raw.(string); ok {
			if entry, err = t.store.SetActiveForm(strings.TrimSpace(id), af); err != nil {
				return nil, fmt.Errorf("TaskUpdate: %w", err)
			}
		}
	}
	if entry.Status == TaskEntryStatusCompleted {
		emitTaskEvent(ctx, TaskCompletedEventType, "TaskUpdate", entry)
	}
	return &tool.ToolResult{Success: true, Output: renderTaskEntry(entry), Data: entry}, nil
}

// ---------------------------------------------------------------------------
// TaskList

// TaskListTool 返回全部条目快照（按创建顺序）。
type TaskListTool struct{ taskSuiteBase }

// NewTaskListTool 创建 TaskList 工具；store 为 nil 时内部新建独立实例。
func NewTaskListTool(store *SharedTaskStore) *TaskListTool {
	if store == nil {
		store = NewSharedTaskStore()
	}
	return &TaskListTool{taskSuiteBase{store: store}}
}

func (t *TaskListTool) Name() string { return "TaskList" }

func (t *TaskListTool) Description() string {
	return `列出共享任务清单的全部任务（含 id、状态与依赖），按创建顺序。`
}

func (t *TaskListTool) Schema() *tool.JSONSchema {
	return &tool.JSONSchema{Type: "object", Properties: map[string]interface{}{}}
}

func (t *TaskListTool) Execute(ctx context.Context, params map[string]interface{}) (*tool.ToolResult, error) {
	entries := t.store.List()
	if len(entries) == 0 {
		return &tool.ToolResult{Success: true, Output: "共享任务清单为空。", Data: entries}, nil
	}
	var b strings.Builder
	for _, e := range entries {
		b.WriteString(renderTaskEntry(e))
		b.WriteString("\n")
	}
	return &tool.ToolResult{Success: true, Output: b.String(), Data: entries}, nil
}

// renderTaskEntry 生成给 LLM 看的单条渲染。
func renderTaskEntry(e TaskEntry) string {
	var mark string
	switch e.Status {
	case TaskEntryStatusInProgress:
		mark = "[~]"
	case TaskEntryStatusCompleted:
		mark = "[x]"
	default:
		mark = "[ ]"
	}
	// 票 05 子项 6：in_progress 状态优先渲染 activeForm（官方 activeForm
	// 语义），未提供时回退 subject。
	label := e.Subject
	if e.Status == TaskEntryStatusInProgress && e.ActiveForm != "" {
		label = e.ActiveForm
	}
	line := fmt.Sprintf("%s %s %s", e.ID, mark, label)
	if len(e.BlockedBy) > 0 {
		line += fmt.Sprintf("（blocked_by: %s）", strings.Join(e.BlockedBy, ", "))
	}
	return line
}
