package toolbuiltin

import (
	"context"
	"strings"
	"testing"
	"time"
)

// startMonitorTestJob 经真实 BashTool 后台通道起一个可受控的 job：
// 输出 token 后长期挂住（start-sleep），供监视语义测试消费。
func startMonitorTestJob(t *testing.T, b *BashTool, script string) (string, func()) {
	t.Helper()
	res, err := b.Execute(context.Background(), map[string]interface{}{
		"command":          script,
		"run_in_background": true,
	})
	if err != nil {
		t.Fatalf("start background job: %v", err)
	}
	data, _ := res.Data.(map[string]interface{})
	jobID, _ := data["job_id"].(string)
	if jobID == "" {
		t.Fatalf("expected job_id in result data: %+v", res.Data)
	}
	return jobID, func() { b.ShutdownJobs() }
}

// TestMonitorStreamsUntilCompletion 锁定官方 A19 语义对照（票14 验收②）：
// 监视短命后台 job——流式事件推送（StreamExecute 通道收到增量 chunk）且在
// job 终态后返回 completed 结果；这是「事件推送而非轮询」的落地断言。
func TestMonitorStreamsUntilCompletion(t *testing.T) {
	b := NewBashToolWithRoot(t.TempDir())
	b.AllowShellMetachars(true)
	jobID, cleanup := startMonitorTestJob(t, b, "echo monitor-probe-1 && echo monitor-probe-2")
	defer cleanup()

	var chunks []string
	res, err := b.monitorTool().StreamExecute(context.Background(), map[string]interface{}{
		"job_id": jobID, "timeout": 10, "interval": 0.1,
	}, func(chunk string, isStderr bool) {
		chunks = append(chunks, chunk)
	})
	if err != nil {
		t.Fatalf("monitor: %v", err)
	}
	joined := strings.Join(chunks, "")
	if !strings.Contains(joined, "monitor-probe-1") {
		t.Fatalf("incremental output not streamed: %q (result %q)", joined, res.Output)
	}
	if !strings.Contains(res.Output, "已完成") {
		t.Fatalf("expected completion summary, got %q", res.Output)
	}
	status, _ := res.Data.(map[string]interface{})["status"].(string)
	if status != bashJobCompleted {
		t.Fatalf("expected completed status, got %q", status)
	}
}

// TestMonitorInterruptible 锁定可中断性（票14 验收②）：监视一个长时 job，
// 调用方 ctx 取消后监视立即返回（不挂满 timeout），且 job 不受影响继续跑。
func TestMonitorInterruptible(t *testing.T) {
	b := NewBashToolWithRoot(t.TempDir())
	b.AllowShellMetachars(true)
	jobID, cleanup := startMonitorTestJob(t, b, "echo started && sleep 60")
	defer cleanup()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(700 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	res, err := b.monitorTool().Execute(ctx, map[string]interface{}{"job_id": jobID, "timeout": 30})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("canceled monitor must return context.Canceled, got nil with result %v", res)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("monitor not interruptible: ran %v", elapsed)
	}
	var canceled any
	if res != nil {
		canceled, _ = res.Data.(map[string]interface{})["canceled"]
	}
	if canceled != true {
		t.Fatalf("expected canceled result data, got %+v", res)
	}
}

// TestMonitorTimeoutLeavesJobRunning 锁定监视超时语义（对齐官方 A19）：
// 监视到点返回 timed_out 状态，被监视的 job 继续运行不受影响——监视器
// 退出 ≠ 任务终止。
func TestMonitorTimeoutLeavesJobRunning(t *testing.T) {
	b := NewBashToolWithRoot(t.TempDir())
	b.AllowShellMetachars(true)
	jobID, cleanup := startMonitorTestJob(t, b, "echo slow-job && sleep 30")
	defer cleanup()

	res, err := b.monitorTool().Execute(context.Background(), map[string]interface{}{
		"job_id": jobID, "timeout": 1, "interval": 0.1,
	})
	if err != nil {
		t.Fatalf("monitor: %v", err)
	}
	if res.Data.(map[string]interface{})["timed_out"] != true {
		t.Fatalf("expected timed_out result, got %+v", res.Data)
	}
	status, _ := res.Data.(map[string]interface{})["status"].(string)
	if status != bashJobRunning {
		t.Fatalf("job must still be running after monitor timeout, got %v", status)
	}
}

// TestMonitorNotFound 锁定未知 job_id 的明确错误语义。
func TestMonitorNotFound(t *testing.T) {
	b := NewBashToolWithRoot(t.TempDir())
	if _, err := b.monitorTool().Execute(context.Background(), map[string]interface{}{"job_id": "nope"}); err == nil {
		t.Fatal("expected error for unknown job_id")
	}
}
