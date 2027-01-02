package api

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/message"
)

// T29 #78：storeSubSession 淘汰必须按写入序（FIFO）而非 id 字典序——字典序大的
// 先写入的条目应先被淘汰，否则注释声明与行为不符，最久未用的会话反被保留。
func TestStoreSubSession_EvictsOldestByInsertionOrder(t *testing.T) {
	st := &subagentTool{opts: Options{SubSessionCacheSize: 2}}
	at := AgentType{Name: "generic"}

	// 先写入 id 字典序大的，再写入字典序小的；超限时被淘汰的必须是先写入者。
	st.storeSubSession("z-sub-1", at, []message.Message{{Role: "user"}})
	st.storeSubSession("a-sub-2", at, []message.Message{{Role: "user"}})
	st.storeSubSession("m-sub-3", at, []message.Message{{Role: "user"}})

	st.subMu.Lock()
	_, zExists := st.subSessions["z-sub-1"]
	_, aExists := st.subSessions["a-sub-2"]
	_, mExists := st.subSessions["m-sub-3"]
	st.subMu.Unlock()

	if zExists {
		t.Fatal("先写入的 z-sub-1 应按写入序被淘汰（字典序淘汰则会保留它）")
	}
	if !aExists || !mExists {
		t.Fatalf("缓存条目不符预期：a=%v m=%v（应保留后写入的两条）", aExists, mExists)
	}
}

// T29 #78：同 id 重复 registerTask 必须拒绝覆盖——覆盖会丢失旧任务句柄（cancel 等），
// 旧任务从此无法被 subagent_stop 停止。
func TestRegisterTask_RejectsDuplicateID(t *testing.T) {
	st := newControlTestTool(t)
	first := &asyncTask{id: "dup-1", sessionID: "s1", name: "first", status: asyncTaskRunning, startedAt: time.Now(), cancel: func() {}}
	st.registerTask(first)

	second := &asyncTask{id: "dup-1", sessionID: "s1", name: "second", status: asyncTaskRunning, startedAt: time.Now()}
	st.registerTask(second)

	st.taskMu.Lock()
	got := st.tasks["dup-1"]
	st.taskMu.Unlock()
	if got != first {
		t.Fatal("同 id 重复注册覆盖了旧任务句柄：registerTask 必须拒绝覆盖")
	}
}

// T29 #81：双路径（带 id 查详情 / 不带 id 列表）交替轮询必须共用同一节流状态——
// 交替切换查询形态不能绕过 30 秒间隔。
func TestSubagentStatusPoll_ThrottleSharedAcrossPaths(t *testing.T) {
	st := newControlTestTool(t)
	st.tasks["sub-x"] = &asyncTask{id: "sub-x", sessionID: "s1", name: "x", status: asyncTaskRunning, startedAt: time.Now()}
	statusTool := &subagentStatusTool{owner: st}
	ctx := WithToolSessionID(context.Background(), "s1")

	// 路径 A（带 id）放行一次。
	res, err := statusTool.Execute(ctx, map[string]any{"sub_session_id": "sub-x"})
	if err != nil || !res.Success {
		t.Fatalf("first detail poll should pass: err=%v out=%s", err, res.Output)
	}
	// 路径 B（列表）在间隔内必须被节流（共用同一时间戳）。
	res, err = statusTool.Execute(ctx, map[string]any{})
	if err != nil || !res.Success || !strings.Contains(res.Output, "查询过于频繁") {
		t.Fatalf("list poll within interval must be throttled (shared throttle state): err=%v out=%s", err, res.Output)
	}
	// 再回路径 A 仍被节流。
	res, err = statusTool.Execute(ctx, map[string]any{"sub_session_id": "sub-x"})
	if err != nil || !res.Success || !strings.Contains(res.Output, "查询过于频繁") {
		t.Fatalf("detail poll within interval must be throttled: err=%v out=%s", err, res.Output)
	}
}

// T29 #81：StreamCancel 后 progress 事件被丢弃时必须有记账（可查询），不得静默。
func TestProgressEmitter_DroppedEventsAccountedOnCancel(t *testing.T) {
	ch := make(chan StreamEvent) // 无缓冲：消费方不读即阻塞
	e := progressEmitter{ch: ch, stats: &progressDropStats{}}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		e.emit(ctx, StreamEvent{Type: EventIterationStart})
	}()
	// 等 emit 阻塞在 send 上后取消 ctx，触发丢弃路径。
	time.Sleep(50 * time.Millisecond)
	cancel()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if n := e.stats.dropped.Load(); n > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("StreamCancel 后丢弃的 progress 事件未记账：dropped 计数应 > 0")
}

// 并发记账不加锁也必须无 race（-race 验证口径）。
func TestProgressEmitter_DroppedEventsConcurrent(t *testing.T) {
	stats := &progressDropStats{}
	e := progressEmitter{ch: make(chan StreamEvent), stats: stats}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e.emit(ctx, StreamEvent{Type: EventIterationStart})
		}()
	}
	wg.Wait()
}
