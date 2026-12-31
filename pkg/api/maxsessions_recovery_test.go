package api

import (
	"context"
	"testing"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/message"
)

// TestMaxSessionsEvictionRecoversFromDisk 内存治理（qa-2026-12-31）：MaxSessions
// 收紧后，被 LRU 淘汰的会话经 HistoryLoader 从宿主持久化原样恢复——钉住
// 「淘汰只丢内存加速、不丢数据」的核心承诺。淘汰动作本身由 historyStore.Get
// 内部触发，这里以 Runtime 公开面（SessionHistory + loader 计数）验证端到端。
func TestMaxSessionsEvictionRecoversFromDisk(t *testing.T) {
	disk := map[string][]message.Message{
		"s1": {{Role: "user", Content: "one"}},
		"s2": {{Role: "user", Content: "two"}},
	}
	loads := map[string]int{}
	ctx := context.Background()
	rt, err := New(ctx, Options{
		ModelFactory: recordingMockModelFactory{model: &recordingMockModel{}},
		ProjectRoot:  t.TempDir(),
		SystemPrompt: "you are helpful",
		MaxSessions:  1,
		HistoryLoader: func(sid string) ([]message.Message, error) {
			loads[sid]++
			return disk[sid], nil
		},
		AutoCompact: CompactConfig{Enabled: false},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer rt.Close()

	// s1 加载驻留；写入 s2 触发容量淘汰（s1 被 LRU 逐出）。
	if _, err := rt.getSessionHistoryForTest("s1"); err != nil {
		t.Fatalf("get s1: %v", err)
	}
	if _, err := rt.getSessionHistoryForTest("s2"); err != nil {
		t.Fatalf("get s2: %v", err)
	}
	// 淘汰后再次访问 s1：应经 loader 从磁盘恢复（loads[s1] == 2）且内容原样。
	if _, err := rt.getSessionHistoryForTest("s1"); err != nil {
		t.Fatalf("re-get s1: %v", err)
	}
	if loads["s1"] != 2 {
		t.Fatalf("s1 reload count = %d, want 2 (evicted then recovered from disk)", loads["s1"])
	}
	hist, ok := rt.SessionHistory("s1")
	if !ok {
		t.Fatal("s1 history not present after recovery")
	}
	if len(hist) != 1 || hist[0].Content != "one" {
		t.Fatalf("recovered s1 history = %v, want original disk content", hist)
	}
}

// getSessionHistoryForTest 以内部访问入口触发 historyStore.Get（含淘汰路径），
// 供本测试在不发模型回合的前提下驱动 LRU。
func (rt *Runtime) getSessionHistoryForTest(sessionID string) (*message.History, error) {
	return rt.histories.Get(sessionID)
}

// TestMaxSessionsLRUTiebreak 内存治理补充：同一时钟刻度写入的两个会话（Windows
// 计时粒度内），超限淘汰仍必须只保留最新写入的——钉住 evictOldest 平局时按
// map 序先删任意一个的缺陷（qa-2026-12-31 实测复现：主恢复用例 flaky 的根因）。
// 修复方向：lastUsed 相等时以插入序兜底。本测试当前红，随 evictOldest 平局
// 修复转绿。
func TestMaxSessionsLRUTiebreak(t *testing.T) {
	s := newHistoryStore(1, nil)
	h1, h2 := message.NewHistory(), message.NewHistory()
	s.mu.Lock()
	s.data["s1"] = h1
	s.lastUsed["s1"] = time.Now()
	s.data["s2"] = h2
	s.lastUsed["s2"] = time.Now()
	s.mu.Unlock()
	if ev := s.evictOldest(); ev != "s1" {
		t.Fatalf("tie-break evicted %q, want \"s1\" (insertion order fallback)", ev)
	}
}
