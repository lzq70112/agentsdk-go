package toolbuiltin

import (
	"context"
	"testing"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// 票 T27/#74：emitTaskEvent 按实际事件类型传 Name（TaskUpdate 触发的事件
// Name 不再错标为 TaskCreate）。
func TestEmitTaskEventNameMatchesEventType(t *testing.T) {
	store := NewSharedTaskStore()
	var created, completed tool.ToolEvent
	ctx := tool.WithToolEventSink(context.Background(), func(_ context.Context, ev tool.ToolEvent) {
		switch ev.Type {
		case TaskCreatedEventType:
			created = ev
		case TaskCompletedEventType:
			completed = ev
		}
	})

	create := NewTaskCreateTool(store)
	if _, err := create.Execute(ctx, map[string]interface{}{"subject": "调研"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if created.Name != "TaskCreate" {
		t.Fatalf("TaskCreated 事件 Name = %q, 期望 TaskCreate", created.Name)
	}

	entry, _ := created.Payload.(TaskEntry)
	update := NewTaskUpdateTool(store)
	if _, err := update.Execute(ctx, map[string]interface{}{
		"task_id": entry.ID,
		"status":  string(TaskEntryStatusCompleted),
	}); err != nil {
		t.Fatalf("update: %v", err)
	}
	if completed.Name != "TaskUpdate" {
		t.Fatalf("TaskCompleted 事件 Name = %q, 期望 TaskUpdate（不得错标 TaskCreate）", completed.Name)
	}
}

// 票 T27/#74：monitorIdleLimit 死代码接线——monitor 连续无新增输出超
// monitorIdleLimit（10min）即提前结束。任务须静默超过 10min 才能触发 idle
// 退出且不被 bash 60min 封顶拦截，用 sleep 640（>10min idle、<60min 上限），
// 断言监视在 idle 上限（约 10min+少量轮次）处退出而非等任务终态（640s）
// 或 timeout（默认/600s 之后才可能——timeout 传 601s 排除 timeout 先行）。
func TestMonitorIdleExitsBeforeDeadline(t *testing.T) {
	if testing.Short() {
		t.Skip("idle 接线验证需 >10min 真实静默，short 模式跳过")
	}
	bash := NewBashTool()
	res, err := bash.Execute(context.Background(), map[string]interface{}{
		"command":           "sleep 640",
		"run_in_background": true,
	})
	if err != nil {
		t.Fatalf("bg start: %v", err)
	}
	data, _ := res.Data.(map[string]interface{})
	jobID, _ := data["job_id"].(string)
	if jobID == "" {
		t.Fatalf("no job id: %v", res.Output)
	}

	monitor := NewMonitorTool(bash)
	start := time.Now()
	// timeout=601s > idle=10min：只有 idle 接线生效才能在 ~10min 退出。
	mres, merr := monitor.Execute(context.Background(), map[string]interface{}{
		"job_id":   jobID,
		"timeout":  601,
		"interval": 0.5,
	})
	elapsed := time.Since(start)
	if merr != nil {
		t.Fatalf("monitor: %v", merr)
	}
	// idle=10min 退出 < 640s 任务终态 < 601s timeout（timeout 601 也大于
	// 10min）——退出时刻应落在 [9min, 11.5min] 窗口。
	if elapsed < 9*time.Minute || elapsed > 11*time.Minute+30*time.Second {
		t.Fatalf("monitor 挂了 %s，期望 idle(10min) 提前退出；output=%q", elapsed.Truncate(time.Second), mres.Output)
	}
	if mres.Data != nil {
		if d, ok := mres.Data.(map[string]any); ok && d["idle_exited"] != true {
			t.Fatalf("期望 idle_exited 标记, data=%v", d)
		}
	}
}
