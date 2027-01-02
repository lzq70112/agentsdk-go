package toolbuiltin

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// 后台 job 生命周期与主 runtime 绑定（不随单次工具调用结束取消），注册表
// 挂在 BashTool 实例上：主 runtime 关闭时经 ShutdownJobs 整树终止全部在跑
// job。自建注册表而非复用 subagent 的 asyncTask——那是 agent 会话语义，
// 这里是进程句柄语义。
const (
	bashJobRunning   = "running"
	bashJobCompleted = "completed"
	bashJobStopped   = "stopped"
	bashJobFailed    = "failed"

	// bashJobShutdownGrace 关闭/停止等待单个 job 退出的上限：树杀 +
	// WaitDelay(5s) 兜底应在此内完成。
	bashJobShutdownGrace = 10 * time.Second

	// bashJobReadLimit job_output 单次读取的增量上限，超出部分经 cursor 分页。
	bashJobReadLimit = maxBashOutputLen
)

type bashJob struct {
	id         string
	command    string
	outputPath string
	startedAt  time.Time
	sessionID  string // 发起回合的会话 ID（bashSessionID(ctx)）；按会话盘点/终止后台 job 的归属依据

	// pid 是任务子进程 PID：cmd.Start 成功瞬间在 mu 下写入，0 表示尚未起跑
	// 或启动失败。宿主（Admin 侧）对重启遗留任务做孤儿进程存活探测的数据源。
	pid int

	cancel context.CancelFunc
	done   chan struct{}

	overflow atomic.Bool

	// suppressNotify 终态通知抑制位：以转前台语义启动的 job（promote 窗口
	// 内前台完成/调用方取消）结果已同步给模型，不重复通知；promotedResult
	// 转后台语义生效时清除。
	suppressNotify atomic.Bool

	mu       sync.Mutex
	status   string
	exitCode int
	errMsg   string
	duration time.Duration
}

// snapshot 返回状态快照；done 已关闭时必取终态（goroutine 写终态先于 close）。
func (j *bashJob) snapshot() (status string, exitCode int, errMsg string, duration time.Duration) {
	select {
	case <-j.done:
		j.mu.Lock()
		defer j.mu.Unlock()
		return j.status, j.exitCode, j.errMsg, j.duration
	default:
		j.mu.Lock()
		defer j.mu.Unlock()
		if j.status == bashJobRunning {
			return bashJobRunning, 0, "", time.Since(j.startedAt)
		}
		return j.status, j.exitCode, j.errMsg, j.duration
	}
}

// readFrom 从 cursor 偏移读取增量输出，单次上限 bashJobReadLimit。
// 读回文本经 redactSecrets（票 13 GA-S3-09）：job_output 是模型直接看到的
// 呈现面，密钥不得原样透出。脱敏可能改变字节长度，cursor 仍按盘上原始偏移
// 推进（连续读取的拼接以脱敏后文本为准，不影响 hasMore 判定）。
func (j *bashJob) readFrom(cursor int64) (chunk string, newCursor int64, hasMore bool, err error) {
	f, err := os.Open(j.outputPath)
	if err != nil {
		return "", cursor, false, err
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Seek(cursor, io.SeekStart); err != nil {
		return "", cursor, false, err
	}
	data, err := io.ReadAll(io.LimitReader(f, bashJobReadLimit+1))
	if err != nil {
		return "", cursor, false, err
	}
	if len(data) > bashJobReadLimit {
		return redactSecrets(string(data[:bashJobReadLimit])), cursor + bashJobReadLimit, true, nil
	}
	return redactSecrets(string(data)), cursor + int64(len(data)), false, nil
}

// stop 终止 job 的整棵进程树并限时等待退出，返回是否由 running 转出。
func (j *bashJob) stop() bool {
	j.mu.Lock()
	running := j.status == bashJobRunning
	j.mu.Unlock()
	if !running {
		return false
	}
	j.cancel()
	select {
	case <-j.done:
	case <-time.After(bashJobShutdownGrace):
	}
	return true
}

type bashJobRegistry struct {
	mu   sync.Mutex
	jobs map[string]*bashJob
}

// bashJobRegistryMaxSize 终态 job 在注册表中的保留上限（票 #33）：终态 job
// 永久驻留 map 会无界增长；LRU 封顶，超限淘汰最旧的终态条目。运行中 job
// 永不淘汰。
const bashJobRegistryMaxSize = 256

func newBashJobRegistry() *bashJobRegistry {
	return &bashJobRegistry{jobs: map[string]*bashJob{}}
}

func (r *bashJobRegistry) add(job *bashJob) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.jobs[job.id] = job
	r.evictTerminalLocked()
}

// evictTerminalLocked LRU 封顶（票 #33）：终态条目超限淘汰最旧（按 startedAt）；
// 只淘汰终态（done 已关），运行中 job 永不淘汰。调用方持 r.mu。
func (r *bashJobRegistry) evictTerminalLocked() {
	if len(r.jobs) <= bashJobRegistryMaxSize {
		return
	}
	var victims []*bashJob
	for _, j := range r.jobs {
		select {
		case <-j.done:
			victims = append(victims, j)
		default:
		}
	}
	if len(victims) == 0 {
		return
	}
	// 最旧优先淘汰；一次最多淘汰到上限以内。
	sort.Slice(victims, func(i, k int) bool { return victims[i].startedAt.Before(victims[k].startedAt) })
	excess := len(r.jobs) - bashJobRegistryMaxSize
	for i := 0; i < excess && i < len(victims); i++ {
		delete(r.jobs, victims[i].id)
	}
}

func (r *bashJobRegistry) get(id string) (*bashJob, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	job, ok := r.jobs[id]
	return job, ok
}

func (r *bashJobRegistry) runningJobs() []*bashJob {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*bashJob
	for _, j := range r.jobs {
		j.mu.Lock()
		running := j.status == bashJobRunning
		j.mu.Unlock()
		if running {
			out = append(out, j)
		}
	}
	return out
}

// runningJobsBySession 返回指定会话名下仍在运行的 job（按注册顺序）。
func (r *bashJobRegistry) runningJobsBySession(sessionID string) []*bashJob {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*bashJob
	for _, j := range r.jobs {
		if j.sessionID != sessionID {
			continue
		}
		j.mu.Lock()
		running := j.status == bashJobRunning
		j.mu.Unlock()
		if running {
			out = append(out, j)
		}
	}
	return out
}

// stopBySession 终止指定会话名下全部在跑 job，返回成功发起终止的数量。
// 单个 stop 失败不阻断其余 job 的终止。
func (r *bashJobRegistry) stopBySession(sessionID string) int {
	jobs := r.runningJobsBySession(sessionID)
	stopped := 0
	for _, j := range jobs {
		if j.stop() {
			stopped++
		}
	}
	return stopped
}

// stopJob 终止指定会话名下的单个在跑 job：仅当 job 在册、归属该会话且仍在
// 跑时发起终止并返回 true；不在册、不属于该会话或已结束时返回 false，上层
// 据此提示"任务已结束"。
func (r *bashJobRegistry) stopJob(sessionID, jobID string) bool {
	r.mu.Lock()
	job, ok := r.jobs[jobID]
	var owned bool
	if ok {
		job.mu.Lock()
		owned = job.sessionID == sessionID && job.status == bashJobRunning
		job.mu.Unlock()
	}
	r.mu.Unlock()
	if !ok || !owned {
		return false
	}
	return job.stop()
}

func bashJobID() string {
	var randBuf [4]byte
	ts := time.Now().UnixNano()
	if _, err := bashRandRead(randBuf[:]); err == nil {
		return fmt.Sprintf("job-%d-%s", ts, hex.EncodeToString(randBuf[:]))
	}
	return fmt.Sprintf("job-%d", ts)
}

// executeBackground 启动后台 job 并立即返回。后台 job 不受默认超时约束
// （长命令本就跑得久），仅在显式传 timeout 参数时生效。
func (b *BashTool) executeBackground(ctx context.Context, command, workdir string, params map[string]interface{}) (*tool.ToolResult, error) {
	var jobTimeout time.Duration
	if raw, ok := params["timeout"]; ok && raw != nil {
		// 票 22 #65：后台 job 显式传 timeout:"0" 语义为无限制（对齐 schema
		// 描述），不回落默认 600s；非零值沿用前台换算与 3600s 上限。
		dur, err := durationFromParam(raw)
		if err != nil {
			return nil, fmt.Errorf("invalid timeout: %w", err)
		}
		if dur > maxBashTimeout {
			dur = maxBashTimeout
		}
		jobTimeout = dur
	}
	job, err := b.startBackgroundJob(ctx, command, workdir, jobTimeout, false)
	if err != nil {
		return nil, err
	}
	return &tool.ToolResult{
		Success: true,
		Output: fmt.Sprintf("后台任务已启动：job_id=%s。命令在后台继续运行；任务结束（完成/失败/停止）时会收到完成通知，届时再用 job_output 读取增量输出并收尾——等待期间不要 sleep 或轮询，结束回合即可。runtime 关闭时会终止在跑任务。",
			job.id),
		Data: map[string]interface{}{
			"job_id":            job.id,
			"run_in_background": true,
			"output_file":       job.outputPath,
		},
	}, nil
}

// startBackgroundJob 启动后台 job；suppressNotify 置位时不发终态通知
// （转前台语义：结果经 executeWithPromotion 同步给模型）。
func (b *BashTool) startBackgroundJob(ctx context.Context, command, workdir string, timeout time.Duration, suppressNotify bool) (*bashJob, error) {
	// 资源限流（票 06）：后台 job 与前台共用并发命令名额，启动前占坑——
	// 超限即拒绝，不产生 job。job 终态（done 关闭）时释放。
	releaseSlot, err := b.acquireCommandSlot()
	if err != nil {
		return nil, err
	}
	sessionDir := filepath.Join(bashOutputBaseDir(), sanitizePathComponent(bashSessionID(ctx)))
	if err := ensureBashOutputDir(sessionDir); err != nil {
		releaseSlot()
		return nil, err
	}
	outputPath := filepath.Join(sessionDir, bashOutputFilename())
	file, err := os.OpenFile(outputPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		releaseSlot()
		return nil, err
	}

	scriptPath, cleanupScript, err := bashMaterializeScript(command)
	if err != nil {
		releaseSlot()
		_ = bashFileClose(file)
		_ = os.Remove(outputPath)
		return nil, err
	}
	// 脚本文件由 job 结束时清理：bash 流式读取脚本，工具调用返回时命令
	// 可能仍在解析多行脚本，提前删除会让后台命令中途失败。

	bashPath, _ := ResolveBashExecutable()
	rootCtx, rootCancel := context.WithCancel(context.Background())
	jobCtx := rootCtx
	var timeoutCancel context.CancelFunc
	if timeout > 0 {
		jobCtx, timeoutCancel = context.WithTimeout(rootCtx, timeout)
	}
	cancel := func() {
		if timeoutCancel != nil {
			timeoutCancel()
		}
		rootCancel()
	}

	cmd := exec.CommandContext(jobCtx, bashPath, scriptPath)
	cmd.Env = b.childEnv(ctx, os.Environ())
	cmd.Dir = workdir
	// 超时/停止整树终止 + WaitDelay 兜底，与前台 Execute 同一套语义。
	bashConfigureProcessGroup(cmd)
	cmd.Cancel = func() error {
		_ = bashKillProcessTree(cmd.Process)
		return nil
	}
	cmd.WaitDelay = 5 * time.Second
	// stdout/stderr 指向同一文件：子进程 fd 1/2 同源，交错顺序天然保留，
	// cursor 续读按单文件偏移推进。
	cmd.Stdout = file
	cmd.Stderr = file

	job := &bashJob{
		id:         bashJobID(),
		command:    command,
		outputPath: outputPath,
		startedAt:  time.Now(),
		sessionID:  bashSessionID(ctx),
		cancel:     cancel,
		done:       make(chan struct{}),
		status:     bashJobRunning,
	}
	// goroutine 启动前置位，杜绝"终态先写入、抑制位后设置"的漏抑制竞态。
	job.suppressNotify.Store(suppressNotify)
	b.jobs.add(job)

	limit := b.effectiveMaxDiskOutputBytes()
	go func() {
		defer close(job.done)
		defer releaseSlot()
		defer cleanupScript()
		defer func() { _ = bashFileClose(file) }()

		stopWatch := watchFileLimit(jobCtx, []*os.File{file}, func() { _ = bashKillProcessTree(cmd.Process) }, limit, &job.overflow)
		start := time.Now()
		// Start/Wait 拆分与 cmd.Run() 等价（Cancel/WaitDelay 语义不变），只为
		// 在进程起跑瞬间把 PID 记入 job 供宿主探测失联孤儿进程。
		runErr := cmd.Start()
		if runErr == nil {
			job.mu.Lock()
			job.pid = cmd.Process.Pid
			job.mu.Unlock()
			runErr = cmd.Wait()
		}
		stopWatch()
		duration := time.Since(start)

		job.mu.Lock()
		job.duration = duration
		job.exitCode = bashExitCode(runErr)
		switch {
		case job.overflow.Load():
			job.status = bashJobFailed
			job.errMsg = fmt.Sprintf("command output exceeded disk limit of %d bytes", limit)
		case errors.Is(jobCtx.Err(), context.Canceled):
			job.status = bashJobStopped
		case errors.Is(jobCtx.Err(), context.DeadlineExceeded):
			job.status = bashJobFailed
			job.errMsg = fmt.Sprintf("command timeout after %s", timeout)
		case runErr == nil, job.exitCode > 0:
			// 非零退出不算失败（与前台语义一致），注解由 job_output 输出。
			job.status = bashJobCompleted
		default:
			job.status = bashJobFailed
			job.errMsg = fmt.Sprintf("command failed: %v", runErr)
		}
		job.mu.Unlock()
		// 终态写入后触发一次（幂等由"终态只在此处写一次"保证）；通知分发
		// 异步进行，不阻塞 close(done) 与脚本/文件清理。
		b.notifyJobDone(job)
	}()
	return job, nil
}

// ShutdownJobs 终止全部在跑后台 job 并限时等待退出（主 runtime 关闭时调用）。
func (b *BashTool) ShutdownJobs() {
	if b == nil || b.jobs == nil {
		return
	}
	running := b.jobs.runningJobs()
	if len(running) == 0 {
		return
	}
	var wg sync.WaitGroup
	for _, job := range running {
		wg.Add(1)
		go func(j *bashJob) {
			defer wg.Done()
			j.stop()
		}(job)
	}
	wg.Wait()
}

// BashJobInfo 是运行中后台 job 的对外快照。
type BashJobInfo struct {
	ID        string
	Command   string
	StartedAt time.Time
	// Pid 是任务子进程 PID（0 表示未知：进程尚未起跑或启动失败）。
	Pid int
}

// RunningJobsBySession 返回指定会话名下仍在运行的后台 job 快照。
func (b *BashTool) RunningJobsBySession(sessionID string) []BashJobInfo {
	if b == nil || b.jobs == nil {
		return nil
	}
	jobs := b.jobs.runningJobsBySession(sessionID)
	out := make([]BashJobInfo, 0, len(jobs))
	for _, j := range jobs {
		j.mu.Lock()
		pid := j.pid
		j.mu.Unlock()
		out = append(out, BashJobInfo{ID: j.id, Command: j.command, StartedAt: j.startedAt, Pid: pid})
	}
	return out
}

// StopJobsBySession 终止指定会话名下全部在跑后台 job，返回成功发起终止的
// 数量；不触碰其他会话的 job。
func (b *BashTool) StopJobsBySession(sessionID string) int {
	if b == nil || b.jobs == nil {
		return 0
	}
	return b.jobs.stopBySession(sessionID)
}

// StopJob 终止指定会话名下的单个在跑后台 job，返回是否成功发起终止；不在册、
// 不属于该会话或已结束时返回 false。
func (b *BashTool) StopJob(sessionID, jobID string) bool {
	if b == nil || b.jobs == nil {
		return false
	}
	return b.jobs.stopJob(sessionID, jobID)
}

// BashJobDoneEvent 后台 job 终态通知的元数据快照。只带元数据不带输出正文
// （正文可能巨大，留在盘上按需经 job_output cursor 读取），对齐宿主"完成
// 通知仅元数据"的唤醒回合契约。
type BashJobDoneEvent struct {
	// JobID 是任务 ID（job_output / job_stop 的入参）。
	JobID string
	// SessionID 是发起回合的会话 ID（bashSessionID 语义）。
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

// BashJobDoneFunc 宿主注册的 job 终态回调。每个 job 终态只触发一次；回调
// 在独立 goroutine 中执行，阻塞或 panic 不影响 job 收尾。
type BashJobDoneFunc func(BashJobDoneEvent)

// SetJobDoneCallback 注册后台 job 终态回调：job 进入 completed/failed/stopped
// 时以元数据快照回调一次（幂等，防 stop 与自然终态竞态重复触发）。传 nil
// 注销，运行期可随时更换。
func (b *BashTool) SetJobDoneCallback(fn BashJobDoneFunc) {
	if b == nil {
		return
	}
	if fn == nil {
		b.jobDone.Store(nil)
		return
	}
	b.jobDone.Store(&fn)
}

// notifyJobDone 在 job 终态写入后分发通知：事件快照在当前 goroutine 组装
// （终态已写入，快照必为终态），触发放独立 goroutine 并 recover——宿主回调
// 的阻塞/panic 不反噬 job 收尾（close(done)、脚本清理仍在后面排队）。
func (b *BashTool) notifyJobDone(job *bashJob) {
	if b == nil {
		return
	}
	fn := b.jobDone.Load()
	if fn == nil || *fn == nil {
		return
	}
	if job.suppressNotify.Load() {
		return
	}
	status, exitCode, errMsg, duration := job.snapshot()
	// 时序加固（票 18 GA-S4-19）：抑制位检查与快照之间存在窗口，若终态已
	// 写入但抑制位被并发清除，仍不应发出事件（快照守卫兜底：仅终态分发）。
	switch status {
	case bashJobCompleted, bashJobFailed, bashJobStopped:
	default:
		return
	}
	var outputBytes int64
	if info, err := os.Stat(job.outputPath); err == nil {
		outputBytes = info.Size()
	}
	event := BashJobDoneEvent{
		JobID:       job.id,
		SessionID:   job.sessionID,
		Command:     job.command,
		Status:      status,
		ExitCode:    exitCode,
		ErrMsg:      errMsg,
		Duration:    duration,
		OutputBytes: outputBytes,
		OutputPath:  job.outputPath,
	}
	go func() {
		defer func() { _ = recover() }()
		(*fn)(event)
	}()
}

// executeWithPromotion 超时转后台（默认关闭）：命令以后台 job 形态启动，
// 同步等待到超时点——超时不杀树而是转注册表继续跑，返回 jobId 与已产出
// 输出；正常完成按前台语义收尾，调用方取消则终止命令（不转后台）。
func (b *BashTool) executeWithPromotion(ctx context.Context, command, workdir string, timeout time.Duration) (*tool.ToolResult, error) {
	// 转前台语义启动：超时前完成/调用方取消时结果同步返回给模型，不发终态
	// 通知；超时转后台后由 promotedResult 清除抑制位，恢复通知。
	job, err := b.startBackgroundJob(ctx, command, workdir, 0, true)
	if err != nil {
		return nil, err
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-job.done:
		return b.foregroundResultFromJob(job, timeout)
	case <-ctx.Done():
		job.stop()
		text, path, readErr := jobForegroundOutput(job, b.effectiveOutputThresholdBytes())
		if readErr != nil {
			text, path = "", ""
		}
		data := map[string]interface{}{
			"job_id":      job.id,
			"duration_ms": time.Since(job.startedAt).Milliseconds(),
			"timeout_ms":  timeout.Milliseconds(),
		}
		if path != "" {
			data["output_file"] = path
		}
		return &tool.ToolResult{Success: false, Output: text, Data: data}, fmt.Errorf("command canceled: %w", ctx.Err())
	case <-timer.C:
		return b.promotedResult(job, timeout), nil
	}
}

// foregroundResultFromJob job 在超时点前自然结束：按前台语义组装结果
// （completed 非零退出附注解不算失败、failed 报错、stopped 如实报告）。
func (b *BashTool) foregroundResultFromJob(job *bashJob, timeout time.Duration) (*tool.ToolResult, error) {
	status, exitCode, errMsg, duration := job.snapshot()
	text, path, readErr := jobForegroundOutput(job, b.effectiveOutputThresholdBytes())
	if readErr != nil {
		text, path = "", ""
	}
	data := map[string]interface{}{
		"duration_ms": duration.Milliseconds(),
		"timeout_ms":  timeout.Milliseconds(),
		"exit_code":   exitCode,
	}
	if path != "" {
		data["output_file"] = path
	}
	result := &tool.ToolResult{Output: text, Data: data}
	switch status {
	case bashJobCompleted:
		result.Success = true
		if exitCode > 0 {
			result.Output = appendExitCodeNote(text, exitCode)
		}
		return result, nil
	case bashJobFailed:
		result.Success = false
		return result, errors.New(errMsg)
	default:
		// stopped 透出 errMsg 细节（票 18 GA-S4-19）：统一文案丢失失败原因
		//（如磁盘超限/超时路径标注），模型排障需要细节。
		detail := errMsg
		if detail == "" {
			detail = "command stopped before completion"
		}
		result.Success = false
		return result, errors.New(detail)
	}
}

// promotedResult 超时点组装转后台结果：jobId+已产出输出（超阈值给头部
// 预览并标注体量）+续读/停止指引，命令在注册表里继续跑。
func (b *BashTool) promotedResult(job *bashJob, timeout time.Duration) *tool.ToolResult {
	// 转后台语义生效：模型已拿到"继续在后台跑"的回执，恢复终态通知。
	job.suppressNotify.Store(false)
	threshold := b.effectiveOutputThresholdBytes()
	var preview string
	var total int64
	if f, err := os.Open(job.outputPath); err == nil {
		data, readErr := io.ReadAll(io.LimitReader(f, int64(threshold)))
		if readErr == nil {
			preview = strings.TrimRight(redactSecrets(string(data)), "\r\n")
		}
		if info, statErr := f.Stat(); statErr == nil {
			total = info.Size()
		}
		_ = bashFileClose(f)
	}

	var bld strings.Builder
	fmt.Fprintf(&bld, "命令在 %s 超时，已转为后台任务继续运行：job_id=%s。", timeout, job.id)
	if preview != "" {
		if total > int64(threshold) {
			fmt.Fprintf(&bld, "\n已产出输出（前 %d 字节，共 %d 字节）：\n%s", threshold, total, preview)
		} else {
			fmt.Fprintf(&bld, "\n已产出输出：\n%s", preview)
		}
	}
	bld.WriteString("\n之后任务结束时（含停止）会收到完成通知，届时用 job_output 读取增量输出收尾——等待期间不要 sleep 或轮询。如需提前停止用 job_stop。")
	return &tool.ToolResult{
		Success: true,
		Output:  bld.String(),
		Data: map[string]interface{}{
			"job_id":                 job.id,
			"promoted_to_background": true,
			"output_file":            job.outputPath,
		},
	}
}

// jobForegroundOutput job 结束后的前台语义输出：体量超阈值给盘上引用，
// 否则全文读回（尾部换行规整与 combineOutput 一致）。呈现面一律经
// redactSecrets（票 13 GA-S3-09）：密钥不得经读回文本或预览泄漏；盘上文件
// 保持原样，取回指引依赖完整文件。
func jobForegroundOutput(job *bashJob, threshold int) (string, string, error) {
	f, err := os.Open(job.outputPath)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return "", "", err
	}
	if info.Size() > int64(threshold) {
		// 与前台溢写占位符同构（头尾预览 + 取回指引）；job 输出是 exec 直写
		// fd（磁盘上限 watcher 依赖），不经过前台的落盘脱敏包装。
		head, tail := bashPreviewHeadTail(f, info.Size())
		return formatBashOutputReference(job.outputPath, info.Size(), redactSecrets(head), redactSecrets(tail)), job.outputPath, nil
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return "", "", err
	}
	return strings.TrimRight(redactSecrets(string(data)), "\r\n"), "", nil
}

func bashRunInBackground(params map[string]interface{}) bool {
	raw, ok := params["run_in_background"]
	if !ok || raw == nil {
		return false
	}
	switch v := raw.(type) {
	case bool:
		return v
	case string:
		b, err := strconv.ParseBool(strings.TrimSpace(v))
		return err == nil && b
	}
	return false
}

func jobIDParam(params map[string]interface{}) (string, error) {
	raw, ok := params["job_id"]
	if !ok || raw == nil {
		return "", errors.New("job_id is required")
	}
	id, err := coerceString(raw)
	if err != nil {
		return "", fmt.Errorf("job_id must be string: %w", err)
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return "", errors.New("job_id cannot be empty")
	}
	return id, nil
}

func cursorParam(params map[string]interface{}) (int64, error) {
	raw, ok := params["cursor"]
	if !ok || raw == nil {
		return 0, nil
	}
	switch v := raw.(type) {
	case int:
		if v < 0 {
			return 0, errors.New("cursor must be a non-negative integer")
		}
		return int64(v), nil
	case int64:
		if v < 0 {
			return 0, errors.New("cursor must be a non-negative integer")
		}
		return v, nil
	case float64:
		if v < 0 || v != float64(int64(v)) {
			return 0, errors.New("cursor must be a non-negative integer")
		}
		return int64(v), nil
	case json.Number:
		n, err := v.Int64()
		if err != nil || n < 0 {
			return 0, errors.New("cursor must be a non-negative integer")
		}
		return n, nil
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil || n < 0 {
			return 0, errors.New("cursor must be a non-negative integer")
		}
		return n, nil
	default:
		return 0, fmt.Errorf("cursor must be a non-negative integer, got %T", raw)
	}
}

// BashJobOutputTool 读取后台 job 的增量输出（cursor 消费式续读）与状态。
type BashJobOutputTool struct {
	owner *BashTool
}

func NewBashJobOutputTool(owner *BashTool) *BashJobOutputTool {
	return &BashJobOutputTool{owner: owner}
}

func (t *BashJobOutputTool) Name() string { return "job_output" }

func (t *BashJobOutputTool) Description() string {
	return `读取后台 bash 任务（run_in_background 启动）的增量输出与状态。
带 cursor 消费式续读：每次返回自上次 cursor 以来的新增输出；任务完成后返回最终状态与退出码注解（非零退出不算失败）。`
}

func (t *BashJobOutputTool) Schema() *tool.JSONSchema {
	return &tool.JSONSchema{
		Type: "object",
		Properties: map[string]interface{}{
			"job_id": map[string]interface{}{
				"type":        "string",
				"description": "后台任务标识（启动返回的 job_id）",
			},
			"cursor": map[string]interface{}{
				"type":        "number",
				"description": "上次读取返回的 cursor（默认 0，从头读取）",
			},
		},
		Required: []string{"job_id"},
	}
}

func (t *BashJobOutputTool) Metadata() tool.Metadata { return tool.Metadata{} }

func (t *BashJobOutputTool) Execute(ctx context.Context, params map[string]interface{}) (*tool.ToolResult, error) {
	if t == nil || t.owner == nil || t.owner.jobs == nil {
		return nil, errors.New("job_output tool is not initialised")
	}
	id, err := jobIDParam(params)
	if err != nil {
		return nil, err
	}
	cursor, err := cursorParam(params)
	if err != nil {
		return nil, err
	}
	job, ok := t.owner.jobs.get(id)
	if !ok {
		return nil, fmt.Errorf("background job %s not found (already cleaned up or never started)", id)
	}

	status, exitCode, errMsg, duration := job.snapshot()
	chunk, newCursor, hasMore, readErr := job.readFrom(cursor)
	if readErr != nil {
		return nil, fmt.Errorf("read job output: %w", readErr)
	}

	data := map[string]interface{}{
		"job_id":      id,
		"status":      status,
		"cursor":      newCursor,
		"output_file": job.outputPath,
	}

	var bld strings.Builder
	switch status {
	case bashJobRunning:
		fmt.Fprintf(&bld, "后台任务 %s 仍在运行（已运行 %s）。", id, duration.Truncate(time.Second))
	case bashJobCompleted:
		fmt.Fprintf(&bld, "后台任务 %s 已完成（耗时 %s）。", id, duration.Truncate(time.Millisecond))
		data["exit_code"] = exitCode
	case bashJobStopped:
		fmt.Fprintf(&bld, "后台任务 %s 已停止。", id)
	case bashJobFailed:
		fmt.Fprintf(&bld, "后台任务 %s 失败：%s。", id, errMsg)
		data["exit_code"] = exitCode
	}

	if chunk != "" {
		fmt.Fprintf(&bld, "\n新增输出（cursor %d → %d）：\n%s", cursor, newCursor, chunk)
	} else if status == bashJobRunning {
		bld.WriteString("\n暂无新增输出。")
	}
	if hasMore {
		fmt.Fprintf(&bld, "\n输出未读完：用 cursor=%d 继续读取。", newCursor)
	}
	if status == bashJobCompleted && exitCode > 0 {
		// 与前台一致：非零退出不是工具失败，附注解交模型判断。
		fmt.Fprintf(&bld, "\nExit code: %d", exitCode)
	}

	return &tool.ToolResult{
		Success: status != bashJobFailed,
		Output:  bld.String(),
		Data:    data,
	}, nil
}

// BashJobStopTool 停止一个在跑的后台 job（整树终止，可附带原因）。
type BashJobStopTool struct {
	owner *BashTool
}

func NewBashJobStopTool(owner *BashTool) *BashJobStopTool {
	return &BashJobStopTool{owner: owner}
}

func (t *BashJobStopTool) Name() string { return "job_stop" }

func (t *BashJobStopTool) Description() string {
	return `停止一个在跑的后台 bash 任务（run_in_background 启动）。
整树终止任务的全部进程（含后代），已产出输出保留在盘，可继续用 job_output 读取。`
}

func (t *BashJobStopTool) Schema() *tool.JSONSchema {
	return &tool.JSONSchema{
		Type: "object",
		Properties: map[string]interface{}{
			"job_id": map[string]interface{}{
				"type":        "string",
				"description": "要停止的后台任务标识",
			},
			"reason": map[string]interface{}{
				"type":        "string",
				"description": "可选的停止原因，随结果回传",
			},
		},
		Required: []string{"job_id"},
	}
}

func (t *BashJobStopTool) Metadata() tool.Metadata { return tool.Metadata{IsDestructive: true} }

func (t *BashJobStopTool) Execute(ctx context.Context, params map[string]interface{}) (*tool.ToolResult, error) {
	if t == nil || t.owner == nil || t.owner.jobs == nil {
		return nil, errors.New("job_stop tool is not initialised")
	}
	id, err := jobIDParam(params)
	if err != nil {
		return nil, err
	}
	reason := ""
	if raw, ok := params["reason"]; ok && raw != nil {
		if text, cerr := coerceString(raw); cerr == nil {
			reason = strings.TrimSpace(text)
		}
	}

	job, ok := t.owner.jobs.get(id)
	if !ok {
		return nil, fmt.Errorf("background job %s not found (already cleaned up or never started)", id)
	}

	status, _, _, _ := job.snapshot()
	if status != bashJobRunning {
		return &tool.ToolResult{
			Success: true,
			Output:  fmt.Sprintf("后台任务 %s 已结束（status=%s），无需停止。", id, status),
		}, nil
	}
	job.stop()

	status, _, _, _ = job.snapshot()
	if status == bashJobRunning {
		// 树杀后仍未退出：等待超时（极罕见，taskkill/kill 失败），如实报告。
		return &tool.ToolResult{
			Success: false,
			Output:  fmt.Sprintf("已请求停止后台任务 %s，但进程在宽限期内未退出，稍后用 job_output 复核。", id),
		}, nil
	}

	var bld strings.Builder
	fmt.Fprintf(&bld, "已停止后台任务 %s。", id)
	if reason != "" {
		fmt.Fprintf(&bld, "原因：%s。", reason)
	}
	fmt.Fprintf(&bld, "已产出输出保留在 %s，可用 job_output 读取。", job.outputPath)
	return &tool.ToolResult{Success: true, Output: bld.String()}, nil
}
