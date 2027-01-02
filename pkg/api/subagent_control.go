package api

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

const (
	subagentStatusToolName = "subagent_status"
	subagentStopToolName   = "subagent_stop"
	subagentOutputToolName = "subagent_output"
)

// 后台子任务的状态取值。
const (
	asyncTaskRunning  = "running"
	asyncTaskSuccess  = "success"
	asyncTaskError    = "error"
	asyncTaskCanceled = "canceled"
)

// asyncTask 跟踪一个后台派发的子 agent 任务，供 subagent_status / subagent_stop
// 查询与停止。cancel 为本任务专属的取消函数：调用后子 agent 在下一轮 runLoop
// 检查 ctx.Err() 时退出（协作式；若它正卡在不响应取消的工具调用中，退出会延迟）。
type asyncTask struct {
	id          string
	sessionID   string
	name        string
	instruction string
	status      string
	startedAt   time.Time
	finishedAt  time.Time
	output      string
	err         string
	cancel      context.CancelFunc
}

// registerTask 登记一个刚派发的后台任务。主 Runtime 已关闭时（tasks 为 nil）
// 仍可写入，因为派发前已由 dispatchAsync 校验过 asyncCtx。同 id 已存在时拒绝
// 覆盖（GAP #78）：覆盖会丢失旧任务的 cancel 句柄使其不可停止；正常派发路径
// 的 id 带随机后缀不会碰撞，重复 id 属异常状态。
func (t *subagentTool) registerTask(task *asyncTask) {
	if t == nil || task == nil || task.id == "" {
		return
	}
	t.taskMu.Lock()
	defer t.taskMu.Unlock()
	if t.tasks == nil {
		t.tasks = make(map[string]*asyncTask)
	}
	if _, exists := t.tasks[task.id]; exists {
		runtimeLogger.warnf("[subagent] registerTask 拒绝重复任务 id=%s（已存在，不覆盖）", task.id)
		return
	}
	t.tasks[task.id] = task
}

// finishTask 记录后台任务终态。错误经 dispatch 的 %w 包装，errors.Is 仍可
// 识别取消，从而把主动停止与执行失败区分开。
func (t *subagentTool) finishTask(id, output string, err error) {
	if t == nil || id == "" {
		return
	}
	t.taskMu.Lock()
	defer t.taskMu.Unlock()
	task, ok := t.tasks[id]
	if !ok {
		return
	}
	task.finishedAt = time.Now()
	task.cancel = nil
	switch {
	case err == nil:
		task.status = asyncTaskSuccess
		task.output = output
	case errors.Is(err, context.Canceled):
		task.status = asyncTaskCanceled
		task.err = err.Error()
	default:
		task.status = asyncTaskError
		task.err = err.Error()
	}
	t.evictFinishedTasksLocked()
}

// evictFinishedTasksLocked 淘汰最旧的终态任务至保留上限以内（调用方持有
// taskMu）。在途任务永不淘汰（subagent_stop 取消依赖在途登记）；终态淘汰
// 后 subagent_status 按找不到拒绝——最近 defaultAsyncTaskRetainLimit 条仍可查
// （内存治理 qa-2026-12-31）。
func (t *subagentTool) evictFinishedTasksLocked() {
	limit := asyncTaskRetainLimit(t.opts)
	var finished []*asyncTask
	for _, task := range t.tasks {
		if task.status != asyncTaskRunning {
			finished = append(finished, task)
		}
	}
	if len(finished) <= limit {
		return
	}
	sort.Slice(finished, func(i, j int) bool {
		if !finished[i].finishedAt.Equal(finished[j].finishedAt) {
			return finished[i].finishedAt.Before(finished[j].finishedAt)
		}
		return finished[i].startedAt.Before(finished[j].startedAt)
	})
	for _, task := range finished[:len(finished)-limit] {
		delete(t.tasks, task.id)
	}
}

// runningTasks 返回当前会话全部在途任务，按派发时间升序，保证输出稳定。
func (t *subagentTool) runningTasks(sessionID string) []asyncTask {
	if t == nil {
		return nil
	}
	t.taskMu.Lock()
	defer t.taskMu.Unlock()
	var out []asyncTask
	for _, task := range t.tasks {
		if task.sessionID == sessionID && task.status == asyncTaskRunning {
			out = append(out, *task)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].startedAt.Before(out[j].startedAt) })
	return out
}

// recentTasks 返回会话在途任务与最近结束的 finishedLimit 个终态任务，按派发
// 时间升序。终态记录随注册表保留到 Runtime 关闭，这里按结束时间倒序截取最近
// 的若干条，供上层做「最近完成」展示；finishedLimit<=0 等价于只返回在途任务。
func (t *subagentTool) recentTasks(sessionID string, finishedLimit int) []asyncTask {
	if t == nil {
		return nil
	}
	t.taskMu.Lock()
	defer t.taskMu.Unlock()
	var out, finished []asyncTask
	for _, task := range t.tasks {
		if task.sessionID != sessionID {
			continue
		}
		if task.status == asyncTaskRunning {
			out = append(out, *task)
		} else {
			finished = append(finished, *task)
		}
	}
	sort.Slice(finished, func(i, j int) bool { return finished[i].finishedAt.After(finished[j].finishedAt) })
	switch {
	case finishedLimit <= 0:
		finished = nil
	case len(finished) > finishedLimit:
		finished = finished[:finishedLimit]
	}
	out = append(out, finished...)
	sort.Slice(out, func(i, j int) bool { return out[i].startedAt.Before(out[j].startedAt) })
	return out
}

// lookupTask 按子会话标识取任务，并校验归属：只允许访问当前会话派发的任务，
// 防止跨会话误查误停。
func (t *subagentTool) lookupTask(sessionID, id string) (asyncTask, bool) {
	if t == nil {
		return asyncTask{}, false
	}
	t.taskMu.Lock()
	defer t.taskMu.Unlock()
	task, ok := t.tasks[id]
	if !ok || task.sessionID != sessionID {
		return asyncTask{}, false
	}
	return *task, true
}

// cancelTask 停止当前会话的指定任务，返回其停止前状态。取消在锁外调用，避免
// 持有 taskMu 时触发子 agent 的退出路径再次取锁。
func (t *subagentTool) cancelTask(sessionID, id string) (string, bool) {
	if t == nil {
		return "", false
	}
	t.taskMu.Lock()
	task, ok := t.tasks[id]
	if !ok || task.sessionID != sessionID {
		t.taskMu.Unlock()
		return "", false
	}
	status := task.status
	cancel := task.cancel
	t.taskMu.Unlock()
	if status == asyncTaskRunning && cancel != nil {
		cancel()
	}
	return status, true
}

// cancelTasksForSession 取消指定会话全部在途后台任务，返回被取消的任务数。
// 取消在锁外逐个调用，避免持锁时触发子 agent 退出路径再次取锁。
func (t *subagentTool) cancelTasksForSession(sessionID string) int {
	if t == nil || strings.TrimSpace(sessionID) == "" {
		return 0
	}
	t.taskMu.Lock()
	var cancels []context.CancelFunc
	for _, task := range t.tasks {
		if task.sessionID == sessionID && task.status == asyncTaskRunning && task.cancel != nil {
			cancels = append(cancels, task.cancel)
		}
	}
	t.taskMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	return len(cancels)
}

// clearTasks 清空后台任务注册表，由主 Runtime Close 在 shutdownAsync 之后调用，
// 保证注册表生命周期与主 Runtime 一致。
func (t *subagentTool) clearTasks() {
	if t == nil {
		return
	}
	t.taskMu.Lock()
	defer t.taskMu.Unlock()
	t.tasks = nil
	t.lastStatusPoll = nil
}

// statusPollThrottleInterval 是同一会话两次真实 subagent_status 查询的最小间隔。
// 后台任务以分钟计，模型若不等待直接连查，每轮迭代不足 1 秒、零文本输出，
// 实测 300 轮迭代上限 4 分半即被烧光（charger 2026-12-12 工作流编排踩坑）。
const statusPollThrottleInterval = 30 * time.Second

// allowStatusPoll 判定该会话此刻是否允许真实查询，允许时记录查询时刻。
// 仅约束"有在途任务"的查询：任务全部结束后模型查一次即得终态，无空转风险；
// 在途任务的完成结果会经 injectAsyncResult 主动注入 history，被节流不会错过。
// 节流命中的查询不更新时间戳，保证模型连续空转时每次拦截提示的等待口径一致，
// 直至真正间隔满 statusPollThrottleInterval 才放行。
func (t *subagentTool) allowStatusPoll(sessionID string, hasRunning bool) bool {
	if t == nil || !hasRunning {
		return true
	}
	now := time.Now()
	t.taskMu.Lock()
	defer t.taskMu.Unlock()
	if last, ok := t.lastStatusPoll[sessionID]; ok && now.Sub(last) < statusPollThrottleInterval {
		return false
	}
	if t.lastStatusPoll == nil {
		t.lastStatusPoll = make(map[string]time.Time)
	}
	t.lastStatusPoll[sessionID] = now
	return true
}

// statusPollThrottledMsg 是节流命中时返回给模型的引导文案：明确告知等待方式
// 与后果，把轮询行为纠正为 sleep 等待。
func statusPollThrottledMsg() string {
	return fmt.Sprintf("查询过于频繁：距上次状态查询不足 %s，在途子任务仍在运行。连续轮询每秒消耗 1-2 轮迭代，会很快耗尽回合迭代上限导致本回合被强制终止。请立即改用 bash 工具执行 sleep 30 等待后再查；任务完成时其结果会自动注入会话，无需持续轮询。", statusPollThrottleInterval)
}

// injectAsyncResult 在后台子任务结束后把结果注入主会话 history，使主 agent 在
// 下一轮对话中直接感知任务结果。与 subMgr 的完成回注共用格式化实现，保证文案一致。
// 经统一注入入口路由：会话忙时 DEFER 排队、回合结束交付；session 未加载等失败
// 静默（后台回调无上报渠道），与迁移前行为一致。
func (t *subagentTool) injectAsyncResult(sessionID, subSessionID, name, instruction, output string, err error) {
	if t == nil || t.runtime == nil || t.opts.DisableSubagentSummary {
		return
	}
	// 被取消的子任务不注入结果：取消往往伴随主回合的历史回滚，注入会把已回滚
	// 的历史重新污染。
	if err != nil && errors.Is(err, context.Canceled) {
		return
	}
	status := asyncTaskSuccess
	errText := ""
	if err != nil {
		status = asyncTaskError
		errText = err.Error()
	}
	if injectErr := t.runtime.Inject(sessionID, Injection{
		Kind:   InjectionKindSubagentResult,
		Policy: BarrierDefer,
		Message: message.Message{
			Role:     "user",
			Content:  formatSubagentResultMessage(name, instruction, status, output, errText, subSessionID),
			Metadata: subagentResultMetadata(subSessionID, name),
		},
	}); injectErr != nil {
		runtimeLogger.warnf("[api:subagent] async result inject failed session=%s task=%s: %v", sessionID, subSessionID, injectErr)
	}
}

// subagentStatusTool 让主 agent 查询当前会话派发的后台子任务状态。
type subagentStatusTool struct {
	owner    *subagentTool
	disabled bool
}

func (t *subagentStatusTool) Name() string { return subagentStatusToolName }

// HiddenFromDispatch 随 owner 同步：子 runtime 中注册保留、下发隐藏（同 subagentTool）。
func (t *subagentStatusTool) HiddenFromDispatch() bool { return t != nil && t.disabled }

func (t *subagentStatusTool) Description() string {
	return `查询当前会话中后台派发的子 agent 任务状态。
不传 sub_session_id 时列出当前会话所有在途（running）子任务；传入任务标识时返回该任务的当前状态（含已结束任务的最终结果）。
后台任务通常运行数分钟，不要频繁连续查询：任务仍在运行时请用 bash sleep 30 等待后再查（间隔不足 30 秒的查询会被节流拒绝）；任务完成时结果会自动注入会话。`
}

func (t *subagentStatusTool) Schema() *tool.JSONSchema {
	return &tool.JSONSchema{
		Type: "object",
		Properties: map[string]any{
			"sub_session_id": map[string]any{
				"type":        "string",
				"description": "要查询的子任务标识（派发结果中的 sub_session_id）；不填则列出当前会话全部在途任务",
			},
		},
	}
}

func (t *subagentStatusTool) Execute(ctx context.Context, params map[string]any) (*tool.ToolResult, error) {
	if t.disabled {
		return &tool.ToolResult{Success: false, Output: subagentDisabledRefusal}, nil
	}
	sessionID, ok := ToolSessionIDFromContext(ctx)
	if !ok || strings.TrimSpace(sessionID) == "" {
		return &tool.ToolResult{Success: false, Output: "subagent_status tool 无法获取当前 session id"}, nil
	}
	if t.owner == nil {
		return &tool.ToolResult{Success: false, Output: "subagent_status tool 未绑定运行时"}, nil
	}

	id, _ := params["sub_session_id"].(string)
	id = strings.TrimSpace(id)
	if id != "" {
		task, found := t.owner.lookupTask(sessionID, id)
		if !found {
			return &tool.ToolResult{Success: false, Output: subtaskNotRegisteredMsg(id)}, nil
		}
		if !t.owner.allowStatusPoll(sessionID, task.status == asyncTaskRunning) {
			return &tool.ToolResult{Success: true, Output: statusPollThrottledMsg()}, nil
		}
		return &tool.ToolResult{Success: true, Output: formatTaskDetail(task)}, nil
	}

	running := t.owner.runningTasks(sessionID)
	if len(running) == 0 {
		return &tool.ToolResult{Success: true, Output: "当前会话没有在途的子任务。"}, nil
	}
	if !t.owner.allowStatusPoll(sessionID, true) {
		return &tool.ToolResult{Success: true, Output: statusPollThrottledMsg()}, nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "当前会话在途子任务 %d 个：\n", len(running))
	for _, task := range running {
		b.WriteString("- ")
		b.WriteString(formatTaskLine(task))
		b.WriteString("\n")
	}
	return &tool.ToolResult{Success: true, Output: strings.TrimRight(b.String(), "\n")}, nil
}

// subagentStopTool 让主 agent 停止当前会话中一个在途的后台子任务。
type subagentStopTool struct {
	owner    *subagentTool
	disabled bool
}

func (t *subagentStopTool) Name() string { return subagentStopToolName }

// HiddenFromDispatch 随 owner 同步：子 runtime 中注册保留、下发隐藏（同 subagentTool）。
func (t *subagentStopTool) HiddenFromDispatch() bool { return t != nil && t.disabled }

func (t *subagentStopTool) Description() string {
	return `停止当前会话中一个在途的后台子 agent 任务。
停止是协作式的：子 agent 会在下一个执行轮次检查到取消信号后退出；若它正卡在不响应取消的工具调用中，退出会延迟。`
}

func (t *subagentStopTool) Schema() *tool.JSONSchema {
	return &tool.JSONSchema{
		Type: "object",
		Properties: map[string]any{
			"sub_session_id": map[string]any{
				"type":        "string",
				"description": "要停止的子任务标识（派发结果中的 sub_session_id）",
			},
		},
		Required: []string{"sub_session_id"},
	}
}

func (t *subagentStopTool) Execute(ctx context.Context, params map[string]any) (*tool.ToolResult, error) {
	if t.disabled {
		return &tool.ToolResult{Success: false, Output: subagentDisabledRefusal}, nil
	}
	sessionID, ok := ToolSessionIDFromContext(ctx)
	if !ok || strings.TrimSpace(sessionID) == "" {
		return &tool.ToolResult{Success: false, Output: "subagent_stop tool 无法获取当前 session id"}, nil
	}
	if t.owner == nil {
		return &tool.ToolResult{Success: false, Output: "subagent_stop tool 未绑定运行时"}, nil
	}

	id, _ := params["sub_session_id"].(string)
	id = strings.TrimSpace(id)
	if id == "" {
		return &tool.ToolResult{Success: false, Output: "subagent_stop 需要 sub_session_id 参数"}, nil
	}

	status, found := t.owner.cancelTask(sessionID, id)
	if !found {
		return &tool.ToolResult{Success: false, Output: subtaskNotRegisteredMsg(id)}, nil
	}
	if status != asyncTaskRunning {
		return &tool.ToolResult{Success: true, Output: fmt.Sprintf("子任务 %s 已结束（status=%s），无需停止。", id, status)}, nil
	}
	return &tool.ToolResult{Success: true, Output: fmt.Sprintf("已请求停止子任务 %s。停止是协作式的，子 agent 将在下一轮检查到取消信号后退出。", id)}, nil
}

// subagentOutputTool 让主 agent 读取子任务完成结果的全文。完成通知与
// subagent_status 的输出都经 formatTruncatedOutput 截断；此工具是唯一的
// 取回通道，保证截断不丢信息（数据在任务注册表与子会话缓存里）。
type subagentOutputTool struct {
	owner    *subagentTool
	disabled bool
}

func (t *subagentOutputTool) Name() string { return subagentOutputToolName }

// HiddenFromDispatch 随 owner 同步：子 runtime 中注册保留、下发隐藏（同 subagentTool）。
func (t *subagentOutputTool) HiddenFromDispatch() bool { return t != nil && t.disabled }

func (t *subagentOutputTool) Description() string {
	return `读取一个子 agent 任务的完整输出全文。
当完成通知或任务详情里的输出带"已截断"标记，或需要回看子任务完整回报时使用。`
}

func (t *subagentOutputTool) Schema() *tool.JSONSchema {
	return &tool.JSONSchema{
		Type: "object",
		Properties: map[string]any{
			"sub_session_id": map[string]any{
				"type":        "string",
				"description": "子任务标识（派发结果或截断标记中的 sub_session_id）",
			},
		},
		Required: []string{"sub_session_id"},
	}
}

func (t *subagentOutputTool) Execute(ctx context.Context, params map[string]any) (*tool.ToolResult, error) {
	if t.disabled {
		return &tool.ToolResult{Success: false, Output: subagentDisabledRefusal}, nil
	}
	sessionID, ok := ToolSessionIDFromContext(ctx)
	if !ok || strings.TrimSpace(sessionID) == "" {
		return &tool.ToolResult{Success: false, Output: "subagent_output tool 无法获取当前 session id"}, nil
	}
	if t.owner == nil {
		return &tool.ToolResult{Success: false, Output: "subagent_output tool 未绑定运行时"}, nil
	}

	id, _ := params["sub_session_id"].(string)
	id = strings.TrimSpace(id)
	if id == "" {
		return &tool.ToolResult{Success: false, Output: "subagent_output 需要 sub_session_id 参数"}, nil
	}

	if task, found := t.owner.lookupTask(sessionID, id); found {
		switch task.status {
		case asyncTaskRunning:
			return &tool.ToolResult{Success: false, Output: fmt.Sprintf("子任务 %s 仍在运行中，完成后再读取输出。", id)}, nil
		case asyncTaskSuccess:
			return &tool.ToolResult{Success: true, Output: fmt.Sprintf("子任务 %s 完整输出（%d 字符）：\n%s", id, len([]rune(task.output)), task.output)}, nil
		case asyncTaskCanceled:
			return &tool.ToolResult{Success: false, Output: fmt.Sprintf("子任务 %s 已被取消，没有产出。", id)}, nil
		default:
			return &tool.ToolResult{Success: false, Output: fmt.Sprintf("子任务 %s 执行失败：%s", id, task.err)}, nil
		}
	}

	// 同步派发的任务不进任务注册表，从子会话历史缓存取最终回复。
	entry, err := t.owner.lookupSubSession(sessionID, id, "")
	if err != nil {
		return &tool.ToolResult{Success: false, Output: err.Error()}, nil
	}
	// 票 06 #21：最终 assistant 恰为历史末条 = 回合正常收尾，原样返回；
	// 其后还有消息（tool 结果/系统注入未获回复）= 半成品回合，结果带
	// partial 标注，防止中断/截断的中间输出冒充最终回复。
	for i := len(entry.History) - 1; i >= 0; i-- {
		msg := entry.History[i]
		if msg.Role == "assistant" && strings.TrimSpace(msg.Content) != "" {
			output := fmt.Sprintf("子会话 %s 最终回复（%d 字符）：\n%s", id, len([]rune(msg.Content)), msg.Content)
			if i != len(entry.History)-1 {
				output = fmt.Sprintf("子会话 %s 未正常收尾（partial）：以下为最后一条助手输出，可能不完整，可携带 sub_session_id 追问续跑。\n%s", id, msg.Content)
			}
			return &tool.ToolResult{Success: true, Output: output}, nil
		}
	}
	return &tool.ToolResult{Success: false, Output: fmt.Sprintf("子会话 %s 的历史中没有可用的助手回复。", id)}, nil
}

// formatTaskLine 输出单行任务摘要，供在途列表使用。
func formatTaskLine(task asyncTask) string {
	return fmt.Sprintf("id=%s name=%s status=%s 已运行=%s", task.id, task.name, task.status, formatTaskDuration(task))
}

// formatTaskDetail 输出单个任务的完整状态，含指令、输出与错误。
func formatTaskDetail(task asyncTask) string {
	var b strings.Builder
	fmt.Fprintf(&b, "id=%s\nname=%s\nstatus=%s\n已运行=%s", task.id, task.name, task.status, formatTaskDuration(task))
	if task.instruction != "" {
		fmt.Fprintf(&b, "\ninstruction=%s", task.instruction)
	}
	if task.output != "" {
		fmt.Fprintf(&b, "\noutput=%s", formatTruncatedOutput(task.output, task.id))
	}
	if task.err != "" {
		fmt.Fprintf(&b, "\nerror=%s", task.err)
	}
	return b.String()
}

// formatTaskDuration 以秒为单位给出耗时；未结束时按当前时刻计算已运行时长。
func formatTaskDuration(task asyncTask) string {
	end := task.finishedAt
	if end.IsZero() {
		end = time.Now()
	}
	return end.Sub(task.startedAt).Truncate(time.Second).String()
}

// subtaskNotRegisteredMsg 构造"子任务不在注册表"的指引文案。注册表仅收录后台
// 派发的 subagent，同步派发、宿主子系统（如工作流）任务、进程重启前的旧任务
// 查不到都属预期行为；含糊的"找不到"会误导主 agent 判定为故障并反复重试，故
// 按来源分类说明并给出对应处理路径。
func subtaskNotRegisteredMsg(id string) string {
	return fmt.Sprintf("子任务 %q 不在当前会话的后台任务注册表中（注册表仅收录后台派发的 subagent）：同步派发的任务随主回合结束，无需查询或取消；工作流子任务等宿主子系统的任务，请使用对应专用工具（如 workflow_stop 终止整条工作流）；进程重启前的旧任务已不在册。可无参调用 subagent_status 查看当前在册的后台任务。", id)
}
