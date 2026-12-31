package api

import (
	"strings"
	"testing"
	"time"
)

// 内存治理（qa-2026-12-31）：subSessions 缓存与 asyncTask 终态表随派发次数
// 只增不减（终态记录含 output 全文驻留到 Runtime 关闭），长寿命进程线性增长。
// 这里钉住上限语义：超限即淘汰最旧条目，防止泄漏。

func newMemGovernanceTool(t *testing.T) *subagentTool {
	t.Helper()
	st := newSubagentTool(Options{ProjectRoot: t.TempDir()})
	if st == nil {
		t.Fatal("newSubagentTool returned nil")
	}
	return st
}

func TestStoreSubSessionEvictsOldest(t *testing.T) {
	st := newMemGovernanceTool(t)
	for i := 0; i < defaultSubSessionCacheSize+5; i++ {
		st.storeSubSession("main-sub-"+strings.Repeat("a", 1)+string(rune('a'+i%26))+"-"+memGovItoa(i), AgentType{}, nil)
	}
	st.subMu.Lock()
	size := len(st.subSessions)
	st.subMu.Unlock()
	if size != defaultSubSessionCacheSize {
		t.Fatalf("subSessions cache size = %d, want %d (oldest evicted)", size, defaultSubSessionCacheSize)
	}
	// 最旧的 0 号条目应已被淘汰
	st.subMu.Lock()
	_, ok := st.subSessions["main-sub-a-0"]
	st.subMu.Unlock()
	if ok {
		t.Fatal("oldest sub session entry was not evicted")
	}
}

func TestStoreSubSessionCacheDisabledWhenNonPositive(t *testing.T) {
	st := newSubagentTool(Options{ProjectRoot: t.TempDir(), SubSessionCacheSize: -1})
	for i := 0; i < 10; i++ {
		st.storeSubSession("main-sub-x-"+memGovItoa(i), AgentType{}, nil)
	}
	st.subMu.Lock()
	size := len(st.subSessions)
	st.subMu.Unlock()
	if size != 10 {
		t.Fatalf("cache size with SubSessionCacheSize=-1 = %d, want 10 (unbounded opt-out)", size)
	}
}

func TestFinishTaskEvictsOldestFinished(t *testing.T) {
	st := newMemGovernanceTool(t)
	for i := 0; i < defaultAsyncTaskRetainLimit+5; i++ {
		id := "main-sub-b-" + memGovItoa(i)
		st.registerTask(&asyncTask{id: id, sessionID: "s", name: "n", status: asyncTaskRunning, startedAt: timeNowForTest(i)})
		st.finishTask(id, "output-"+memGovItoa(i), nil)
	}
	st.taskMu.Lock()
	size := len(st.tasks)
	st.taskMu.Unlock()
	if size != defaultAsyncTaskRetainLimit {
		t.Fatalf("tasks table size = %d, want %d (oldest finished evicted)", size, defaultAsyncTaskRetainLimit)
	}
	// 最早的终态任务应被淘汰；在途任务不受影响（单独验证）
	st.taskMu.Lock()
	_, ok := st.tasks["main-sub-b-0"]
	st.taskMu.Unlock()
	if ok {
		t.Fatal("oldest finished task was not evicted")
	}
}

func TestFinishTaskKeepsRunningTasks(t *testing.T) {
	st := newMemGovernanceTool(t)
	// 派发大量在途任务（超过终态保留上限），再收尾若干——在途任务绝不能被淘汰
	runningCount := defaultAsyncTaskRetainLimit + 3
	for i := 0; i < runningCount; i++ {
		st.registerTask(&asyncTask{id: "main-sub-r-" + memGovItoa(i), sessionID: "s", name: "n", status: asyncTaskRunning, startedAt: timeNowForTest(i)})
	}
	for i := 0; i < 5; i++ {
		st.finishTask("main-sub-r-"+memGovItoa(i), "done", nil)
	}
	st.taskMu.Lock()
	running := 0
	for _, task := range st.tasks {
		if task.status == asyncTaskRunning {
			running++
		}
	}
	st.taskMu.Unlock()
	if running != runningCount-5 {
		t.Fatalf("running tasks after cleanup = %d, want %d (running must never be evicted)", running, runningCount-5)
	}
}

func memGovItoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

// timeNowForTest 生成按序号递增的时间戳，保证 finishTask 淘汰按结束时间有序。
func timeNowForTest(i int) time.Time {
	return time.Unix(1700000000+int64(i), 0).UTC()
}
