package api

import "time"

// BashJobInfo 是对外暴露的运行中 bash 后台任务快照（Runtime.SessionRunningJobs 返回）。
type BashJobInfo struct {
	// ID 是任务 ID（job_output / job_stop 的入参）。
	ID string
	// Command 是启动命令原文。
	Command string
	// StartedAt 是启动时间。
	StartedAt time.Time
}

// SessionRunningJobs 返回会话名下仍在运行的 bash 后台任务快照。job 归属
// 取发起回合的会话 ID；会话无在跑 job 时返回空。
func (rt *Runtime) SessionRunningJobs(sessionID string) []BashJobInfo {
	if rt == nil || rt.bash == nil {
		return nil
	}
	jobs := rt.bash.RunningJobsBySession(sessionID)
	out := make([]BashJobInfo, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, BashJobInfo{ID: j.ID, Command: j.Command, StartedAt: j.StartedAt})
	}
	return out
}

// StopSessionJobs 终止会话名下全部在跑 bash 后台任务，返回成功发起终止的
// 数量；不触碰其他会话的 job。
func (rt *Runtime) StopSessionJobs(sessionID string) int {
	if rt == nil || rt.bash == nil {
		return 0
	}
	return rt.bash.StopJobsBySession(sessionID)
}
