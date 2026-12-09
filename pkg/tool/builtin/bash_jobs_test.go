package toolbuiltin

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/middleware"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// pollJobStatus 轮询 job_output 直到状态离开 running（或超时失败）。
func pollJobStatus(t *testing.T, outputTool *BashJobOutputTool, jobID string) *tool.ToolResult {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		res, err := outputTool.Execute(context.Background(), map[string]interface{}{"job_id": jobID})
		if err != nil {
			t.Fatalf("job_output: %v", err)
		}
		if status, _ := res.Data.(map[string]interface{})["status"].(string); status != bashJobRunning {
			return res
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for job to finish: %q", res.Output)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func startBackgroundJobForTest(t *testing.T, bashTool *BashTool, command string) string {
	t.Helper()
	res, err := bashTool.Execute(context.Background(), map[string]interface{}{
		"command":           command,
		"workdir":           ".",
		"run_in_background": true,
	})
	if err != nil {
		t.Fatalf("start background job: %v", err)
	}
	data, ok := res.Data.(map[string]interface{})
	if !ok {
		t.Fatalf("data=%T", res.Data)
	}
	jobID, _ := data["job_id"].(string)
	if jobID == "" {
		t.Fatalf("expected job_id in data: %v", data)
	}
	if !strings.Contains(res.Output, jobID) {
		t.Fatalf("expected job_id %s in output: %q", jobID, res.Output)
	}
	return jobID
}

// TestBashToolRunInBackgroundReturnsImmediately 启动即返回：长命令不阻塞
// 工具调用，立即拿到 job_id 与提示文本。
func TestBashToolRunInBackgroundReturnsImmediately(t *testing.T) {
	dir := cleanTempDir(t)
	bashTool := NewBashToolWithRoot(dir)
	bashTool.AllowShellMetachars(true)
	defer bashTool.ShutdownJobs()

	start := time.Now()
	jobID := startBackgroundJobForTest(t, bashTool, "sleep 30")
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("expected immediate return, took %v", elapsed)
	}
	_ = jobID
}

// TestBashJobOutputCursorReadsIncrementally 游标消费式续读：第二次读取只
// 返回自上次 cursor 以来的新增输出，cursor 单调推进。
func TestBashJobOutputCursorReadsIncrementally(t *testing.T) {
	dir := cleanTempDir(t)
	bashTool := NewBashToolWithRoot(dir)
	bashTool.AllowShellMetachars(true)
	defer bashTool.ShutdownJobs()
	outputTool := NewBashJobOutputTool(bashTool)

	jobID := startBackgroundJobForTest(t, bashTool, "while true; do echo tick; sleep 0.2; done")

	// 等到第一批输出落盘。
	var first *tool.ToolResult
	deadline := time.Now().Add(15 * time.Second)
	for {
		res, err := outputTool.Execute(context.Background(), map[string]interface{}{"job_id": jobID})
		if err != nil {
			t.Fatalf("job_output: %v", err)
		}
		first = res
		if strings.Contains(res.Output, "tick") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for output: %q", res.Output)
		}
		time.Sleep(100 * time.Millisecond)
	}
	cursor1, _ := first.Data.(map[string]interface{})["cursor"].(int64)
	if cursor1 <= 0 {
		t.Fatalf("expected advanced cursor after first read, got %v", first.Data)
	}

	time.Sleep(700 * time.Millisecond)
	second, err := outputTool.Execute(context.Background(), map[string]interface{}{
		"job_id": jobID,
		"cursor": cursor1,
	})
	if err != nil {
		t.Fatalf("job_output with cursor: %v", err)
	}
	cursor2, _ := second.Data.(map[string]interface{})["cursor"].(int64)
	if cursor2 <= cursor1 {
		t.Fatalf("expected cursor to advance %d -> %d", cursor1, cursor2)
	}
	if !strings.Contains(second.Output, "tick") {
		t.Fatalf("expected incremental output, got %q", second.Output)
	}

	stopTool := NewBashJobStopTool(bashTool)
	stopRes, err := stopTool.Execute(context.Background(), map[string]interface{}{"job_id": jobID})
	if err != nil || !stopRes.Success {
		t.Fatalf("job_stop: res=%v err=%v", stopRes, err)
	}
}

// TestBashJobStopKillsProcessTree 停止即整树终止：job 内的后代进程在
// 停止后不会再写 marker（等过 marker 计划时刻断言不存在）。
func TestBashJobStopKillsProcessTree(t *testing.T) {
	dir := cleanTempDir(t)
	marker := filepath.Join(dir, "done.marker")
	bashTool := NewBashToolWithRoot(dir)
	bashTool.AllowShellMetachars(true)
	defer bashTool.ShutdownJobs()

	jobID := startBackgroundJobForTest(t, bashTool, "( sleep 3; touch done.marker ) & wait")

	stopTool := NewBashJobStopTool(bashTool)
	stopRes, err := stopTool.Execute(context.Background(), map[string]interface{}{
		"job_id": jobID,
		"reason": "测试停止",
	})
	if err != nil || !stopRes.Success {
		t.Fatalf("job_stop: res=%v err=%v", stopRes, err)
	}
	if !strings.Contains(stopRes.Output, "已停止") || !strings.Contains(stopRes.Output, "测试停止") {
		t.Fatalf("expected stop confirmation with reason, got %q", stopRes.Output)
	}

	// 等过后代计划写 marker 的时刻（sleep 3），树杀生效则 marker 永不出现。
	time.Sleep(4 * time.Second)
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("expected marker absent after tree kill, stat err=%v", statErr)
	}
}

// TestBashToolShutdownJobsKillsRunningJobs 关闭清理：ShutdownJobs 终止全部
// 在跑 job（阻塞到退出），状态转 stopped 且后代不再存活。
func TestBashToolShutdownJobsKillsRunningJobs(t *testing.T) {
	dir := cleanTempDir(t)
	marker := filepath.Join(dir, "done.marker")
	bashTool := NewBashToolWithRoot(dir)
	bashTool.AllowShellMetachars(true)
	outputTool := NewBashJobOutputTool(bashTool)

	jobID := startBackgroundJobForTest(t, bashTool, "( sleep 3; touch done.marker ) & wait")

	bashTool.ShutdownJobs()

	res, err := outputTool.Execute(context.Background(), map[string]interface{}{"job_id": jobID})
	if err != nil {
		t.Fatalf("job_output after shutdown: %v", err)
	}
	if status, _ := res.Data.(map[string]interface{})["status"].(string); status != bashJobStopped {
		t.Fatalf("expected status stopped after shutdown, got %v", res.Data)
	}

	time.Sleep(4 * time.Second)
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("expected marker absent after shutdown, stat err=%v", statErr)
	}
}

// TestBashJobOutputNonZeroExitSemantics 后台完成语义与前台一致：非零退出
// 不算失败，正常返回并附 Exit code 注解。
func TestBashJobOutputNonZeroExitSemantics(t *testing.T) {
	dir := cleanTempDir(t)
	bashTool := NewBashToolWithRoot(dir)
	bashTool.AllowShellMetachars(true)
	defer bashTool.ShutdownJobs()
	outputTool := NewBashJobOutputTool(bashTool)

	jobID := startBackgroundJobForTest(t, bashTool, "exit 3")
	res := pollJobStatus(t, outputTool, jobID)

	if !res.Success {
		t.Fatalf("non-zero exit must not be a tool failure: %q", res.Output)
	}
	if !strings.Contains(res.Output, "Exit code: 3") {
		t.Fatalf("expected exit code note, got %q", res.Output)
	}
	if code, _ := res.Data.(map[string]interface{})["exit_code"].(int); code != 3 {
		t.Fatalf("expected exit_code 3 in data: %v", res.Data)
	}
}

// TestBashJobOutputUnknownID 查询不存在的 job 报错（而非静默空结果）。
func TestBashJobOutputUnknownID(t *testing.T) {
	dir := cleanTempDir(t)
	bashTool := NewBashToolWithRoot(dir)
	outputTool := NewBashJobOutputTool(bashTool)

	if _, err := outputTool.Execute(context.Background(), map[string]interface{}{"job_id": "job-nope"}); err == nil {
		t.Fatal("expected error for unknown job id")
	}
}

// TestBashJobOutputLargeOutputPaginates 超单次上限的输出经 cursor 分页拉全。
func TestBashJobOutputLargeOutputPaginates(t *testing.T) {
	dir := cleanTempDir(t)
	bashTool := NewBashToolWithRoot(dir)
	bashTool.AllowShellMetachars(true)
	defer bashTool.ShutdownJobs()
	outputTool := NewBashJobOutputTool(bashTool)

	// 产出 40000 字节（> 30000 单次上限），完成后从 0 分页读。
	jobID := startBackgroundJobForTest(t, bashTool, fmt.Sprintf("head -c %d /dev/zero | tr '\\0' x", 40000))
	res := pollJobStatus(t, outputTool, jobID)
	if status, _ := res.Data.(map[string]interface{})["status"].(string); status != bashJobCompleted {
		t.Fatalf("expected completed, got %q", res.Output)
	}

	cursor := int64(0)
	total := 0
	rounds := 0
	for {
		page, err := outputTool.Execute(context.Background(), map[string]interface{}{
			"job_id": jobID,
			"cursor": cursor,
		})
		if err != nil {
			t.Fatalf("job_output cursor=%d: %v", cursor, err)
		}
		data := page.Data.(map[string]interface{})
		newCursor, _ := data["cursor"].(int64)
		if newCursor <= cursor && total == 0 {
			t.Fatalf("expected cursor advance on first page, got %d", newCursor)
		}
		read := int(newCursor - cursor)
		total += read
		cursor = newCursor
		rounds++
		if read < bashJobReadLimit || rounds > 5 {
			break
		}
	}
	if total != 40000 {
		t.Fatalf("expected 40000 bytes read across pages, got %d", total)
	}
}

// TestBashJobsSessionScopedQueries 守住会话隔离的意图：按会话盘点/终止必须
// 以发起回合的会话 ID 归属 job——清空一个会话绝不能碰到别的会话还在跑的
// 后台任务（charger /clear 确认弹窗的数据源）。
func TestBashJobsSessionScopedQueries(t *testing.T) {
	dir := t.TempDir()
	bashTool := NewBashToolWithRoot(dir)
	defer bashTool.ShutdownJobs()

	sessionCtx := func(sessionID string) context.Context {
		st := &middleware.State{Values: map[string]any{"session_id": sessionID}}
		return context.WithValue(context.Background(), model.MiddlewareStateKey, st)
	}

	jobA, err := bashTool.startBackgroundJob(sessionCtx("sess-a"), "sleep 30", ".", 0)
	if err != nil {
		t.Fatalf("start job A: %v", err)
	}
	jobB, err := bashTool.startBackgroundJob(sessionCtx("sess-b"), "sleep 30", ".", 0)
	if err != nil {
		t.Fatalf("start job B: %v", err)
	}

	jobsA := bashTool.RunningJobsBySession("sess-a")
	if len(jobsA) != 1 || jobsA[0].ID != jobA.id {
		t.Fatalf("RunningJobsBySession(sess-a) = %+v, want [%s]", jobsA, jobA.id)
	}
	if jobsA[0].Command != "sleep 30" {
		t.Fatalf("expected command snapshot, got %q", jobsA[0].Command)
	}
	if jobs := bashTool.RunningJobsBySession("sess-b"); len(jobs) != 1 || jobs[0].ID != jobB.id {
		t.Fatalf("RunningJobsBySession(sess-b) = %+v, want [%s]", jobs, jobB.id)
	}
	if jobs := bashTool.RunningJobsBySession("sess-other"); len(jobs) != 0 {
		t.Fatalf("RunningJobsBySession(sess-other) = %+v, want empty", jobs)
	}

	if n := bashTool.StopJobsBySession("sess-a"); n != 1 {
		t.Fatalf("StopJobsBySession(sess-a) = %d, want 1", n)
	}
	// A 的 job 应离开 running；B 的 job 必须仍在跑。
	outputTool := NewBashJobOutputTool(bashTool)
	resA := pollJobStatus(t, outputTool, jobA.id)
	if status, _ := resA.Data.(map[string]interface{})["status"].(string); status != bashJobStopped {
		t.Fatalf("job A status = %s, want stopped", status)
	}
	if jobs := bashTool.RunningJobsBySession("sess-b"); len(jobs) != 1 || jobs[0].ID != jobB.id {
		t.Fatalf("job B must keep running after stopping session A: %+v", jobs)
	}
	if n := bashTool.StopJobsBySession("sess-a"); n != 0 {
		t.Fatalf("repeated StopJobsBySession(sess-a) = %d, want 0", n)
	}
}
