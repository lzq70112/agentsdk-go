package api

import "time"

// subagentSummaryMaxRunes 是终态结果摘要的截断上限（rune 口径）：摘要只供
// 悬浮条等轻量展示，完整输出走结果注入消息或 subagent_output 工具。
const subagentSummaryMaxRunes = 200

// SubagentTaskInfo 是对外暴露的后台子任务快照（Runtime.SubagentsRunning /
// Runtime.SubagentsRecent 返回）。
type SubagentTaskInfo struct {
	// ID 是子会话 ID（形如 {sessionID}-sub-{uuid}），取消时作为 CancelSubagent 的入参。
	ID string
	// Name 是子任务名；Instruction 是派发指令。
	Name, Instruction string
	// Status 是任务状态："running" 在途；"success"/"error"/"canceled" 为终态
	//（SubagentsRunning 只含在途，终态仅出现在 SubagentsRecent）。
	Status string
	// StartedAt 是派发时间。
	StartedAt time.Time
	// FinishedAt 是终态时刻；在途任务为零值。
	FinishedAt time.Time
	// Summary 是终态结果摘要：成功取输出前 subagentSummaryMaxRunes 个字符，
	// 失败取错误信息，取消/在途为空。完整输出不在此处（结果已注入主会话）。
	Summary string
}

// SubagentsRunning 返回会话当前全部在途的后台子任务，按派发时间升序。
// 同步派发的子任务不进任务注册表、不出现在列表中——它占着主回合，随主回合取消。
func (rt *Runtime) SubagentsRunning(sessionID string) []SubagentTaskInfo {
	if rt == nil || rt.subagent == nil {
		return nil
	}
	tasks := rt.subagent.runningTasks(sessionID)
	out := make([]SubagentTaskInfo, 0, len(tasks))
	for _, t := range tasks {
		out = append(out, SubagentTaskInfo{
			ID:          t.id,
			Name:        t.name,
			Instruction: t.instruction,
			Status:      t.status,
			StartedAt:   t.startedAt,
		})
	}
	return out
}

// SubagentsRecent 返回会话在途任务与最近结束的 finishedLimit 个终态后台子任务，
// 按派发时间升序；finishedLimit<=0 等价于 SubagentsRunning。终态任务附状态、
// 结束时刻与结果摘要，供上层展示「已完成/失败/已取消」。终态记录保留在注册表
// 中直到 Runtime 关闭（进程重启后不在册）；同步派发的子任务不进注册表、不出
// 现在列表中。
func (rt *Runtime) SubagentsRecent(sessionID string, finishedLimit int) []SubagentTaskInfo {
	if rt == nil || rt.subagent == nil {
		return nil
	}
	tasks := rt.subagent.recentTasks(sessionID, finishedLimit)
	out := make([]SubagentTaskInfo, 0, len(tasks))
	for _, t := range tasks {
		out = append(out, SubagentTaskInfo{
			ID:          t.id,
			Name:        t.name,
			Instruction: t.instruction,
			Status:      t.status,
			StartedAt:   t.startedAt,
			FinishedAt:  t.finishedAt,
			Summary:     subagentSummary(t),
		})
	}
	return out
}

// subagentSummary 生成终态结果摘要：成功取输出前缀（rune 安全截断），失败取
// 错误信息，取消与在途为空串。
func subagentSummary(t asyncTask) string {
	switch t.status {
	case asyncTaskSuccess:
		r := []rune(t.output)
		if len(r) > subagentSummaryMaxRunes {
			return string(r[:subagentSummaryMaxRunes]) + "…"
		}
		return t.output
	case asyncTaskError:
		return t.err
	default:
		return ""
	}
}

// CancelSubagent 取消会话派发的指定后台子任务：仅当任务在途时发起取消并返回
// true；任务不存在、不属于该会话或已结束时返回 false。取消是协作式的：子 agent
// 在下一轮检查点退出；被取消的任务不注入结果、不触发完成唤醒，上层应自行标记终态。
func (rt *Runtime) CancelSubagent(sessionID, subSessionID string) bool {
	if rt == nil || rt.subagent == nil {
		return false
	}
	status, ok := rt.subagent.cancelTask(sessionID, subSessionID)
	return ok && status == asyncTaskRunning
}
