package api

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/message"
)

// TestSubagentsRunningAndCancelSubagent 守住 Runtime 层后台子任务查询与单任务
// 取消的外部契约：列表只含本会话在途任务；取消仅对在途任务生效且真实触发
// 取消；终态、不存在、跨会话三种情形一律 false（会话归属校验防误伤）。
func TestSubagentsRunningAndCancelSubagent(t *testing.T) {
	ctx := context.Background()
	rt, err := New(ctx, Options{
		ModelFactory: recordingMockModelFactory{model: &recordingMockModel{}},
		ProjectRoot:  t.TempDir(),
	})
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	defer rt.Close()

	if got := rt.SubagentsRunning("s1"); len(got) != 0 {
		t.Fatalf("expected empty running list, got %+v", got)
	}

	taskCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rt.subagent.registerTask(&asyncTask{
		id: "s1-sub-1", sessionID: "s1", name: "task-a", instruction: "do a",
		status: asyncTaskRunning, startedAt: time.Now(), cancel: cancel,
	})
	rt.subagent.registerTask(&asyncTask{
		id: "s2-sub-1", sessionID: "s2", name: "task-b",
		status: asyncTaskRunning, startedAt: time.Now(), cancel: func() {},
	})
	rt.subagent.registerTask(&asyncTask{
		id: "s1-sub-2", sessionID: "s1", name: "task-done",
		status: asyncTaskSuccess, startedAt: time.Now(),
	})

	running := rt.SubagentsRunning("s1")
	if len(running) != 1 {
		t.Fatalf("expected 1 running task for s1, got %+v", running)
	}
	if running[0].ID != "s1-sub-1" || running[0].Name != "task-a" || running[0].Status != asyncTaskRunning {
		t.Fatalf("unexpected task info: %+v", running[0])
	}

	if !rt.CancelSubagent("s1", "s1-sub-1") {
		t.Fatal("canceling a running task should report true")
	}
	if taskCtx.Err() != context.Canceled {
		t.Fatal("task context was not canceled")
	}

	if rt.CancelSubagent("s1", "s1-sub-2") {
		t.Fatal("canceling a finished task should report false")
	}
	if rt.CancelSubagent("s1", "nope") {
		t.Fatal("canceling a missing task should report false")
	}
	if rt.CancelSubagent("s1", "s2-sub-1") {
		t.Fatal("cross-session cancel must be rejected")
	}
}

// TestSubagentsRecent 守住「在途 + 最近终态」查询契约：recent 返回本会话在途
// 任务与最近结束的 finishedLimit 个终态任务（按派发时间升序），终态附结束时刻
// 与结果摘要（成功=输出前缀、失败=错误信息、取消=空）；跨会话任务不混入；
// SubagentsRunning 仍只含在途任务——悬浮条取消语义依赖这一口径。
func TestSubagentsRecent(t *testing.T) {
	ctx := context.Background()
	rt, err := New(ctx, Options{
		ModelFactory: recordingMockModelFactory{model: &recordingMockModel{}},
		ProjectRoot:  t.TempDir(),
	})
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	defer rt.Close()

	start := time.Now()
	finished := start.Add(-time.Hour)
	rt.subagent.registerTask(&asyncTask{
		id: "s1-sub-1", sessionID: "s1", name: "task-run",
		status: asyncTaskRunning, startedAt: start, cancel: func() {},
	})
	rt.subagent.registerTask(&asyncTask{
		id: "s1-sub-2", sessionID: "s1", name: "task-ok",
		status: asyncTaskSuccess, startedAt: start.Add(-2 * time.Hour), finishedAt: finished,
		output: strings.Repeat("好", subagentSummaryMaxRunes+10),
	})
	rt.subagent.registerTask(&asyncTask{
		id: "s1-sub-3", sessionID: "s1", name: "task-bad",
		status: asyncTaskError, startedAt: start.Add(-3 * time.Hour), finishedAt: finished.Add(-time.Minute),
		err: "boom",
	})
	rt.subagent.registerTask(&asyncTask{
		id: "s1-sub-4", sessionID: "s1", name: "task-stale",
		status: asyncTaskSuccess, startedAt: start.Add(-9 * time.Hour), finishedAt: finished.Add(-8 * time.Hour),
	})
	rt.subagent.registerTask(&asyncTask{
		id: "s2-sub-1", sessionID: "s2", name: "task-other",
		status: asyncTaskSuccess, startedAt: start.Add(-time.Hour), finishedAt: finished,
	})

	// SubagentsRunning 契约不变：只含在途，终态任务不出现
	running := rt.SubagentsRunning("s1")
	if len(running) != 1 || running[0].ID != "s1-sub-1" {
		t.Fatalf("SubagentsRunning 应只含在途任务，got %+v", running)
	}

	// limit=2：按结束时间取最近两个终态（s1-sub-2、s1-sub-3），加上在途共 3 条
	recent := rt.SubagentsRecent("s1", 2)
	if len(recent) != 3 {
		t.Fatalf("expected 3 recent tasks, got %+v", recent)
	}
	if recent[0].ID != "s1-sub-3" || recent[1].ID != "s1-sub-2" || recent[2].ID != "s1-sub-1" {
		t.Fatalf("应按派发时间升序排列，got %+v", recent)
	}
	ok := recent[1]
	if ok.Status != asyncTaskSuccess || ok.FinishedAt != finished {
		t.Fatalf("终态任务应带状态与结束时刻，got %+v", ok)
	}
	if want := strings.Repeat("好", subagentSummaryMaxRunes) + "…"; ok.Summary != want {
		t.Fatalf("成功摘要应为输出前缀截断，got len=%d", len([]rune(ok.Summary)))
	}
	bad := recent[0]
	if bad.Summary != "boom" {
		t.Fatalf("失败摘要应为错误信息，got %q", bad.Summary)
	}
	run := recent[2]
	if !run.FinishedAt.IsZero() || run.Summary != "" {
		t.Fatalf("在途任务不应带终态字段，got %+v", run)
	}

	// limit<=0 等价于只查在途
	if got := rt.SubagentsRecent("s1", 0); len(got) != 1 || got[0].ID != "s1-sub-1" {
		t.Fatalf("limit=0 应等价于在途查询，got %+v", got)
	}
	// 跨会话不混入
	for _, t2 := range rt.SubagentsRecent("s1", 10) {
		if t2.ID == "s2-sub-1" {
			t.Fatalf("跨会话任务混入: %+v", t2)
		}
	}
}

// TestRunLoopStampsMessageTimestamps 守住历史消息时间戳约定：runLoop 写入的
// user/assistant 消息与 Inject 写入的注入消息都带 api.timestamp（UnixMilli），
// 上层据此渲染时间分隔线；无此键的旧历史由上层降级，SDK 不回填。
func TestRunLoopStampsMessageTimestamps(t *testing.T) {
	ctx := context.Background()
	rt, err := New(ctx, Options{
		ModelFactory: recordingMockModelFactory{model: &recordingMockModel{}},
		ProjectRoot:  t.TempDir(),
	})
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	defer rt.Close()

	sessionID := "ts-session"
	events, err := rt.RunStream(ctx, Request{SessionID: sessionID, Prompt: "hello"})
	if err != nil {
		t.Fatalf("run stream: %v", err)
	}
	for range events { // 消费事件流：回合收尾后历史才可见
	}

	hist, ok := rt.SessionHistory(sessionID)
	if !ok || len(hist) == 0 {
		t.Fatalf("expected non-empty history, got ok=%v len=%d", ok, len(hist))
	}
	now := time.Now().UnixMilli()
	sawUser, sawAssistant := false, false
	for _, m := range hist {
		if m.Role != "user" && m.Role != "assistant" {
			continue
		}
		v, exists := m.Metadata[metadataTimestamp]
		if !exists {
			t.Fatalf("%s message missing %s: %+v", m.Role, metadataTimestamp, m.Metadata)
		}
		ts, isInt64 := v.(int64)
		if !isInt64 || ts <= 0 || ts > now+1000 {
			t.Fatalf("%s message has invalid timestamp %v (now=%d)", m.Role, v, now)
		}
		if m.Role == "user" {
			sawUser = true
		} else {
			sawAssistant = true
		}
	}
	if !sawUser || !sawAssistant {
		t.Fatalf("expected both user and assistant messages, sawUser=%v sawAssistant=%v", sawUser, sawAssistant)
	}

	if err := rt.Inject(sessionID, Injection{
		Kind:    InjectionKindReminder,
		Message: message.Message{Role: "user", Content: "injected reminder"},
	}); err != nil {
		t.Fatalf("inject: %v", err)
	}
	hist, _ = rt.SessionHistory(sessionID)
	last := hist[len(hist)-1]
	if v, exists := last.Metadata[metadataTimestamp]; !exists {
		t.Fatalf("injected message missing %s", metadataTimestamp)
	} else if _, isInt64 := v.(int64); !isInt64 {
		t.Fatalf("injected message timestamp is not int64: %T", v)
	}
}

// TestRunLoopMergesUserMetadataIntoHistory 守住 Request.UserMetadata 约定：
// 宿主随请求提供的用户级元数据（如附件摘要）合并进本回合 user 消息的
// Metadata 并随历史落盘读回，供上层渲染消息附件；不影响后续 assistant 消息。
func TestRunLoopMergesUserMetadataIntoHistory(t *testing.T) {
	ctx := context.Background()
	rt, err := New(ctx, Options{
		ModelFactory: recordingMockModelFactory{model: &recordingMockModel{}},
		ProjectRoot:  t.TempDir(),
	})
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	defer rt.Close()

	sessionID := "um-session"
	events, err := rt.RunStream(ctx, Request{
		SessionID: sessionID,
		Prompt:    "看这张图",
		UserMetadata: map[string]any{
			"attachments": []map[string]string{
				{"kind": "image", "name": "a.png", "mediaType": "image/png"},
			},
		},
	})
	if err != nil {
		t.Fatalf("run stream: %v", err)
	}
	for range events {
	}

	hist, ok := rt.SessionHistory(sessionID)
	if !ok || len(hist) == 0 {
		t.Fatalf("expected non-empty history, got ok=%v len=%d", ok, len(hist))
	}
	var userMsg *message.Message
	for i := range hist {
		if hist[i].Role == "user" {
			userMsg = &hist[i]
			break
		}
	}
	if userMsg == nil {
		t.Fatal("no user message in history")
	}
	atts, ok := userMsg.Metadata["attachments"]
	if !ok {
		t.Fatalf("user message missing attachments metadata: %+v", userMsg.Metadata)
	}
	list, ok := atts.([]map[string]string)
	if !ok || len(list) != 1 || list[0]["name"] != "a.png" {
		t.Fatalf("attachments metadata mismatch: %#v", atts)
	}
	if _, ok := userMsg.Metadata[metadataTimestamp]; !ok {
		t.Fatal("user metadata merge must not clobber framework timestamp")
	}
	// assistant 消息不受影响
	for _, m := range hist {
		if m.Role == "assistant" {
			if _, exists := m.Metadata["attachments"]; exists {
				t.Fatal("assistant message should not carry user metadata")
			}
			break
		}
	}
}
