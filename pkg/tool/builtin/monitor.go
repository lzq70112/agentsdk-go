package toolbuiltin

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// MonitorToolName 是 monitor 工具的注册名。
const MonitorToolName = "monitor"

// monitorPollInterval 是流式订阅的输出采样间隔：job 输出落盘由子进程追加，
// 订阅按间隔 tail 文件增量并经事件通道推送，间隔取值在实时性与开销间折衷
//（对齐官方 Monitor 的长时命令监视场景，秒级延迟足够）。
const monitorPollInterval = 500 * time.Millisecond

// monitorDefaultTimeout 是未显式传 timeout 时的监视时长上限：官方语义监视
// 5-30min 长时命令，默认 10 分钟与 bash 默认超时同源，防无人值守悬挂。
const monitorDefaultTimeout = 10 * time.Minute

// monitorMaxOutputChunk 是单次事件推送的输出块上限：超过按尾部截断保留最新
// 内容（监视场景关注最新进展，头部旧数据可经 job_output 补读）。
const monitorMaxOutputChunk = 16000

// monitorIdleLimit 是连续无新增输出的静默上限：超过即结束监视并返回当前
// 状态摘要——长时命令的输出天然稀疏，无限等 EOF 会让监视挂满 timeout。
const monitorIdleLimit = 10 * time.Minute

// monitorMaxTimeout 是显式 timeout 的封顶（票 T14/#38）：复用 bash 工具域
// 的 maxBashTimeout（60min）——monitor 的一次调用会挂住整个回合直至终态，
// 超长 timeout 等同无限期占用回合，封顶与 bash 同源。
const monitorMaxTimeout = maxBashTimeout // 60min，与 bash 工具域封顶同源（票 T14/#38）

const monitorDescription = `监视一个后台 bash 任务（run_in_background 启动）直到其结束、超时或被取消。
流式推送增量输出（事件通道，非轮询心智）；任务终态（completed/failed/stopped）后返回最终状态与退出码注解。`
const monitorSchemaJSON = `{"job_id":{"type":"string","description":"要监视的后台任务标识（启动返回的 job_id）"},"timeout":{"type":"number","description":"可选监视时长上限（秒），默认 600，到点结束监视并返回当前状态"},"interval":{"type":"number","description":"可选输出采样间隔（秒），最小 0.1，默认 0.5"}}`

// MonitorTool 流式监视后台 job：订阅 job 输出文件增量并逐块推送（经
// StreamingTool 的 emit 通道复用既有 StreamEvent 管道），job 终态/超时/取消
// 即返回。与 job_output 的差异：job_output 是模型主动轮询的单次快照，monitor
// 是一次调用挂住直到终态——模型无需反复调 job_output 空转回合。
type MonitorTool struct {
	owner *BashTool
}

func NewMonitorTool(owner *BashTool) *MonitorTool {
	return &MonitorTool{owner: owner}
}

func (t *MonitorTool) Name() string { return MonitorToolName }

func (t *MonitorTool) Description() string { return monitorDescription }

func (t *MonitorTool) Schema() *tool.JSONSchema {
	return &tool.JSONSchema{
		Type: "object",
		Properties: map[string]any{
			"job_id": map[string]any{
				"type":        "string",
				"description": "要监视的后台任务标识（启动返回的 job_id）",
			},
			"timeout": map[string]any{
				"type":        "number",
				"description": "可选监视时长上限（秒），默认 600，到点结束监视并返回当前状态",
			},
			"interval": map[string]any{
				"type":        "number",
				"description": "可选输出采样间隔（秒），最小 0.1，默认 0.5",
			},
		},
		Required: []string{"job_id"},
	}
}

func (t *MonitorTool) Metadata() tool.Metadata { return tool.Metadata{IsReadOnly: true} }

// jobStatusSnapshot 暴露内部 job 状态给 monitor（同包直读，最小面）。
func (j *bashJob) statusNow() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.status
}

func (t *MonitorTool) Execute(ctx context.Context, params map[string]interface{}) (*tool.ToolResult, error) {
	if ctx == nil {
		return nil, errors.New("context is nil")
	}
	if t == nil || t.owner == nil || t.owner.jobs == nil {
		return nil, errors.New("monitor tool is not initialised")
	}
	jobID, err := jobIDParam(params)
	if err != nil {
		return nil, err
	}
	job, ok := t.owner.jobs.get(jobID)
	if !ok {
		return nil, fmt.Errorf("background job %s not found (already cleaned up or never started)", jobID)
	}

	// 票 T14/#38：timeout/interval 解析抽一处（Execute 与 StreamExecute 共用），
	// timeout 统一 clamp 封顶。
	timeout, interval, err := monitorParams(params)
	if err != nil {
		return nil, err
	}

	// 票 T14/#38：非流式路径 emit 缺省为 no-op，增量会丢——聚合进缓存，
	// 终态时随结果输出（最终输出包含增量内容，不再只给状态尾块）。
	var chunks []string
	collect := func(chunk string) { chunks = append(chunks, chunk) }
	result, mErr := t.monitor(ctx, job, timeout, interval, collect)
	if mErr == nil && len(chunks) > 0 {
		var agg strings.Builder
		agg.WriteString(result.Output)
		agg.WriteString("\n监视期间捕获的增量输出：\n")
		for _, c := range chunks {
			agg.WriteString(c)
		}
		result.Output = agg.String()
	}
	return result, mErr
}

// monitorParams 解析并 clamp timeout/interval（票 T14/#38：Execute 与
// StreamExecute 的两份重复逻辑抽此处）。
func monitorParams(params map[string]interface{}) (timeout, interval time.Duration, err error) {
	timeout = monitorDefaultTimeout
	if raw, ok := params["timeout"]; ok && raw != nil {
		dur, derr := durationFromParam(raw)
		if derr != nil {
			return 0, 0, fmt.Errorf("invalid timeout: %w", derr)
		}
		if dur > 0 {
			// 封顶 clamp：超上限取上限（含负值外已由 durationFromParam 拒绝）。
			if dur > monitorMaxTimeout {
				dur = monitorMaxTimeout
			}
			timeout = dur
		}
	}
	interval = monitorPollInterval
	if raw, ok := params["interval"]; ok && raw != nil {
		dur, derr := durationFromParam(raw)
		if derr != nil {
			return 0, 0, fmt.Errorf("invalid interval: %w", derr)
		}
		if dur > 0 {
			interval = dur
		}
	}
	return timeout, interval, nil
}

// StreamExecute 实现 StreamingTool：monitor 的增量输出经既有 StreamEvent
// 管道实时推送（runtime_tool_executor 注入的 StreamSink），模型/用户侧看到
// 的是事件流而非轮询快照——官方 A19「事件流监视」语义的落地通道。
func (t *MonitorTool) StreamExecute(ctx context.Context, params map[string]interface{}, emit func(chunk string, isStderr bool)) (*tool.ToolResult, error) {
	if ctx == nil {
		return nil, errors.New("context is nil")
	}
	if t == nil || t.owner == nil || t.owner.jobs == nil {
		return nil, errors.New("monitor tool is not initialised")
	}
	jobID, err := jobIDParam(params)
	if err != nil {
		return nil, err
	}
	job, ok := t.owner.jobs.get(jobID)
	if !ok {
		return nil, fmt.Errorf("background job %s not found (already cleaned up or never started)", jobID)
	}

	// 票 T14/#38：timeout/interval 解析抽一处（Execute 与 StreamExecute 共用），
	// timeout 统一 clamp 封顶。
	timeout, interval, err := monitorParams(params)
	if err != nil {
		return nil, err
	}
	push := func(chunk string) {
		if emit != nil {
			emit(chunk, false)
		}
	}
	return t.monitor(ctx, job, timeout, interval, push)
}

// monitor 订阅循环：tail 输出文件增量推送，终态/超时/取消返回。
// idle 接线（票 T27/#74）：连续无新增输出的时长累计达 monitorIdleLimit 时
// 提前结束监视并返回状态摘要——长时命令的输出天然稀疏，无限等 EOF 会让
// 监视挂满 timeout；遇新输出或任务终态即清零/退出。
func (t *MonitorTool) monitor(ctx context.Context, job *bashJob, timeout, interval time.Duration, emit func(string)) (*tool.ToolResult, error) {
	deadline := time.Now().Add(timeout)
	cursor := int64(0)
	idle := time.Duration(0)

	for {
		// 终态优先检查：终态后文件不再追加，读完剩余增量即收尾。
		status := job.statusNow()
		chunk, newCursor, hasMore, readErr := job.readFrom(cursor)
		if readErr != nil {
			return nil, fmt.Errorf("read job output: %w", readErr)
		}
		cursor = newCursor
		if chunk != "" {
			idle = 0
			emit(monitorClip(chunk))
		} else {
			idle += interval
		}

		if status != bashJobRunning {
			return monitorResult(job, status, chunk, hasMore, cursor), nil
		}
		if idle >= monitorIdleLimit {
			return monitorIdleResult(job, cursor, idle), nil
		}
		if !deadline.After(time.Now()) {
			return monitorTimeoutResult(job, cursor, timeout), nil
		}

		wait := interval
		if hasMore {
			// 输出洪峰：立即续读不空等，但每批都过 emit 通道，不憋爆内存。
			select {
			case <-job.done:
			case <-ctx.Done():
				return monitorCanceledResult(job, cursor), context.Canceled
			default:
			}
			continue
		}
		select {
		case <-job.done:
			continue // 终态，下轮读尾巴收尾
		case <-ctx.Done():
			return monitorCanceledResult(job, cursor), context.Canceled
		case <-time.After(wait):
		}
	}
}

// monitorClip 按尾部截断单次推送块：保留最新内容（监视关注最新进展）。
func monitorClip(chunk string) string {
	if len(chunk) <= monitorMaxOutputChunk {
		return chunk
	}
	return "…[earlier output truncated]…" + chunk[len(chunk)-monitorMaxOutputChunk:]
}

func monitorResult(job *bashJob, status, chunk string, hasMore bool, cursor int64) *tool.ToolResult {
	_, exitCode, errMsg, duration := job.snapshot()
	var bld strings.Builder
	switch status {
	case bashJobCompleted:
		fmt.Fprintf(&bld, "监视的后台任务 %s 已完成（耗时 %s）。", job.id, duration.Truncate(time.Millisecond))
	case bashJobStopped:
		fmt.Fprintf(&bld, "监视的后台任务 %s 已停止。", job.id)
	case bashJobFailed:
		fmt.Fprintf(&bld, "监视的后台任务 %s 失败：%s。", job.id, errMsg)
	}
	if exitCode > 0 {
		fmt.Fprintf(&bld, "\nExit code: %d", exitCode)
	}
	data := map[string]any{
		"job_id":      job.id,
		"status":      status,
		"cursor":      cursor,
		"output_file": job.outputPath,
	}
	if exitCode != 0 || status == bashJobFailed {
		data["exit_code"] = exitCode
	}
	if hasMore {
		fmt.Fprintf(&bld, "\n输出未读完：用 job_output cursor=%d 继续读取。", cursor)
	}
	return &tool.ToolResult{Success: status != bashJobFailed, Output: bld.String(), Data: data}
}

// monitorIdleResult 静默超限收尾：任务仍在运行，监视因连续无新增输出达
// monitorIdleLimit 提前结束（票 T27/#74 idle 接线），任务本身不受影响。
func monitorIdleResult(job *bashJob, cursor int64, idle time.Duration) *tool.ToolResult {
	return &tool.ToolResult{
		Success: true,
		Output: fmt.Sprintf("监视静默超限（连续 %s 无新增输出）：任务 %s 仍在运行，监控已提前退出但任务不受影响（可用 job_output / monitor 后续跟进）。",
			idle.Truncate(time.Second), job.id),
		Data: map[string]any{
			"job_id": job.id, "status": bashJobRunning, "cursor": cursor, "idle_exited": true,
			"output_file": job.outputPath,
		},
	}
}

func monitorTimeoutResult(job *bashJob, cursor int64, timeout time.Duration) *tool.ToolResult {
	bld := fmt.Sprintf("监视超时（%s）：任务 %s 仍在运行，监控已退出但任务不受影响（可用 job_output / job_stop 后续跟进）。",
		timeout.Truncate(time.Second), job.id)
	return &tool.ToolResult{
		Success: true,
		Output:  bld,
		Data: map[string]any{
			"job_id": job.id, "status": bashJobRunning, "cursor": cursor, "timed_out": true,
			"output_file": job.outputPath,
		},
	}
}

func monitorCanceledResult(job *bashJob, cursor int64) *tool.ToolResult {
	return &tool.ToolResult{
		Success: true,
		Output:  fmt.Sprintf("监视已取消：任务 %s 仍在运行，监控退出不影响任务。", job.id),
		Data: map[string]any{
			"job_id": job.id, "status": bashJobRunning, "cursor": cursor, "canceled": true,
			"output_file": job.outputPath,
		},
	}
}

// monitorTool 测试接缝：MonitorTool 与 BashTool 同包，经 bash 实例取监视器。
func (b *BashTool) monitorTool() *MonitorTool { return NewMonitorTool(b) }
