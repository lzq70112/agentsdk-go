package api

import (
	"time"

	toolbuiltin "github.com/lzq70112/agentsdk-go/pkg/tool/builtin"
)

// BashJobInfo 是对外暴露的运行中 bash 后台任务快照（Runtime.SessionRunningJobs 返回）。
type BashJobInfo struct {
	// ID 是任务 ID（job_output / job_stop 的入参）。
	ID string
	// Command 是启动命令原文。
	Command string
	// StartedAt 是启动时间。
	StartedAt time.Time
	// Pid 是任务子进程 PID（0 表示未知：进程尚未起跑或启动失败）。宿主对
	// 服务重启遗留的任务做孤儿进程存活探测的数据源。
	Pid int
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
		out = append(out, BashJobInfo{ID: j.ID, Command: j.Command, StartedAt: j.StartedAt, Pid: j.Pid})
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

// StopBashJob 终止会话名下指定的单个在跑 bash 后台任务，返回是否成功发起
// 终止；不在册、不属于该会话或已结束时返回 false（Admin 悬浮条单任务取消用）。
func (rt *Runtime) StopBashJob(sessionID, jobID string) bool {
	if rt == nil || rt.bash == nil {
		return false
	}
	return rt.bash.StopJob(sessionID, jobID)
}

// BashJobDoneEvent 是后台 bash job 终态通知的元数据快照（与工具层回调同构）。
// 只带元数据不带输出正文——正文留在盘上，模型收到通知后经 job_output 按
// cursor 读取，防大输出撑爆唤醒回合。
type BashJobDoneEvent struct {
	// JobID 是任务 ID（job_output / job_stop 的入参）。
	JobID string
	// SessionID 是发起回合的会话 ID。
	SessionID string
	// Command 是启动命令原文。
	Command string
	// Status 是终态：completed / failed / stopped。
	Status string
	// ExitCode 是进程退出码（stopped 时无意义）。
	ExitCode int
	// ErrMsg 是失败原因（failed 时非空，其余为空）。
	ErrMsg string
	// Duration 是命令运行时长。
	Duration time.Duration
	// OutputBytes 是盘上输出文件的字节数。
	OutputBytes int64
	// OutputPath 是输出文件路径。
	OutputPath string
}

// SetJobDoneCallback 注册后台 job 终态回调：job 进入 completed/failed/stopped
// 终态时以元数据快照回调一次（幂等）。宿主用于把终态注入原会话的唤醒回合。
// 传 nil 注销，运行期可随时更换。
func (rt *Runtime) SetJobDoneCallback(fn func(BashJobDoneEvent)) {
	if rt == nil || rt.bash == nil {
		return
	}
	if fn == nil {
		rt.bash.SetJobDoneCallback(nil)
		return
	}
	rt.bash.SetJobDoneCallback(func(e toolbuiltin.BashJobDoneEvent) {
		fn(BashJobDoneEvent{
			JobID:       e.JobID,
			SessionID:   e.SessionID,
			Command:     e.Command,
			Status:      e.Status,
			ExitCode:    e.ExitCode,
			ErrMsg:      e.ErrMsg,
			Duration:    e.Duration,
			OutputBytes: e.OutputBytes,
			OutputPath:  e.OutputPath,
		})
	})
}
