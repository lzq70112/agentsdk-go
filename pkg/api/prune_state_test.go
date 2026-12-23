package api

import (
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
)

// 票 01（Transcript/Context 分离）地基：修剪状态模型把「改写历史」变成「记账」。
// 决策是消息 UID 的纯函数：一旦做出即固定、只随时间单调向前扩展、不回弹——
// 这是 KV cache 四铁律（只追加、决策单调复用、绝不回弹）在状态层的落点。
// 无 UID 的消息（旧历史加载）一律豁免修剪（保守口径）。
// 第三类动作（ReasoningContent 已清）由空闲修剪记账（micro_compact.go）与组装层
// 过滤（context_assembler.go）生效（票 07 收尾）；落盘本体不动。

func TestPruneStateRecordAndQuery(t *testing.T) {
	ps := NewPruneState()
	if err := ps.Record("msg-a", PruneActionImageBlocks); err != nil {
		t.Fatalf("record: %v", err)
	}

	if !ps.Has("msg-a", PruneActionImageBlocks) {
		t.Fatal("recorded action not queryable via Has")
	}
	actions := ps.Actions("msg-a")
	if len(actions) != 1 || actions[0] != PruneActionImageBlocks {
		t.Fatalf("Actions = %v, want [image_blocks_stripped]", actions)
	}
	if ps.Has("msg-a", PruneActionToolResult) {
		t.Fatal("unrecorded action reported as present")
	}
}

func TestPruneStateRecordIdempotent(t *testing.T) {
	// 重复决策必须幂等：同一消息同一动作记两遍，集合不重复、状态不变。
	ps := NewPruneState()
	if err := ps.Record("msg-a", PruneActionImageBlocks); err != nil {
		t.Fatalf("first record: %v", err)
	}
	if err := ps.Record("msg-a", PruneActionImageBlocks); err != nil {
		t.Fatalf("repeat record must stay idempotent, got %v", err)
	}
	if got := ps.Actions("msg-a"); len(got) != 1 {
		t.Fatalf("Actions after duplicate record = %v, want single entry", got)
	}
}

func TestPruneStateMonotonicNoRebound(t *testing.T) {
	// 决策只随时间单调向前扩展：逐条累积新动作，先做出的决策永远可查，
	// 不存在任何「撤销」路径（不回弹是修剪状态的核心不变量）。
	ps := NewPruneState()
	sequence := []PruneAction{PruneActionImageBlocks, PruneActionToolResult, PruneActionReasoning}
	for i, action := range sequence {
		if err := ps.Record("msg-a", action); err != nil {
			t.Fatalf("record %d (%s): %v", i, action, err)
		}
		for _, prior := range sequence[:i+1] {
			if !ps.Has("msg-a", prior) {
				t.Fatalf("prior decision %s vanished after recording %s; prune state rebounded", prior, action)
			}
		}
	}
}

func TestPruneStateEmptyUIDAlwaysExempt(t *testing.T) {
	// 保守口径钉死：无 UID 的消息一律豁免修剪——Record 拒绝、Has 恒否、
	// Actions 恒空，且拒绝时状态不得有任何变化。
	ps := NewPruneState()
	if err := ps.Record("", PruneActionImageBlocks); !errors.Is(err, ErrPruneUIDRequired) {
		t.Fatalf("Record with empty UID err = %v, want ErrPruneUIDRequired", err)
	}
	if err := ps.Record("   ", PruneActionToolResult); !errors.Is(err, ErrPruneUIDRequired) {
		t.Fatalf("Record with blank UID err = %v, want ErrPruneUIDRequired", err)
	}
	if ps.Has("", PruneActionImageBlocks) {
		t.Fatal("empty UID must never report a recorded action")
	}
	if got := ps.Actions(""); got != nil {
		t.Fatalf("Actions for empty UID = %v, want nil", got)
	}
	if ps.Len() != 0 {
		t.Fatalf("rejected records mutated state: Len = %d, want 0", ps.Len())
	}
}

func TestPruneStateUnknownActionRejected(t *testing.T) {
	// Record 是本代码主动记账入口，动作枚举必须封闭（fail fast）；
	// 未知值只允许经 Restore 进入（跨版本保留，见恢复测试）。
	ps := NewPruneState()
	if err := ps.Record("msg-a", PruneAction("reasoning_archived")); !errors.Is(err, ErrPruneUnknownAction) {
		t.Fatalf("unknown action err = %v, want ErrPruneUnknownAction", err)
	}
	if ps.Len() != 0 {
		t.Fatalf("rejected record mutated state: Len = %d, want 0", ps.Len())
	}
}

func TestPruneStateSnapshotRestoreRoundTrip(t *testing.T) {
	// 快照/恢复是票 05 主仓 sidecar 持久化的唯二接缝（SDK 不碰磁盘）：
	// 内存态 → 序列化 → 恢复后修剪决策必须全量保真，重启后不回弹。
	src := NewPruneState()
	mustRecord(t, src, "msg-a", PruneActionImageBlocks)
	mustRecord(t, src, "msg-b", PruneActionToolResult)
	mustRecord(t, src, "msg-b", PruneActionReasoning)
	mustRecord(t, src, "msg-c", PruneActionReasoning)

	data, err := src.Snapshot()
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	dst, err := RestorePruneState(data)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}

	for _, uid := range []string{"msg-a", "msg-b", "msg-c"} {
		want := src.Actions(uid)
		got := dst.Actions(uid)
		if len(want) != len(got) {
			t.Fatalf("uid %s actions after restore = %v, want %v", uid, got, want)
		}
		for i := range want {
			if want[i] != got[i] {
				t.Fatalf("uid %s actions after restore = %v, want %v", uid, got, want)
			}
		}
	}
	if dst.Len() != src.Len() {
		t.Fatalf("restore Len = %d, want %d", dst.Len(), src.Len())
	}

	// 恢复不是重置：在恢复态上继续记账必须同样单调。
	if err := dst.Record("msg-a", PruneActionToolResult); err != nil {
		t.Fatalf("record on restored state: %v", err)
	}
	if !dst.Has("msg-a", PruneActionImageBlocks) || !dst.Has("msg-a", PruneActionToolResult) {
		t.Fatal("restored state lost monotonic extension")
	}
}

func TestPruneStateSnapshotDeterministicBytes(t *testing.T) {
	// 同一内存态两次快照必须字节相同（动作排序 + Go map 键序稳定），
	// 主仓 sidecar 落盘才不会因序列化抖动产生无意义 diff。
	ps := NewPruneState()
	mustRecord(t, ps, "msg-b", PruneActionToolResult)
	mustRecord(t, ps, "msg-b", PruneActionImageBlocks)
	mustRecord(t, ps, "msg-a", PruneActionReasoning)

	first, err := ps.Snapshot()
	if err != nil {
		t.Fatalf("snapshot 1: %v", err)
	}
	second, err := ps.Snapshot()
	if err != nil {
		t.Fatalf("snapshot 2: %v", err)
	}
	if string(first) != string(second) {
		t.Fatalf("snapshot bytes not deterministic:\n%s\n%s", first, second)
	}

	// 落盘形态自检：version 字段 + 动作列表按键与值双排序。
	var decoded struct {
		Version int                      `json:"version"`
		Entries map[string][]PruneAction `json:"entries"`
	}
	if err := json.Unmarshal(first, &decoded); err != nil {
		t.Fatalf("snapshot not valid json: %v", err)
	}
	if decoded.Version != 1 {
		t.Fatalf("snapshot version = %d, want 1", decoded.Version)
	}
	if got := string(first); !strings.Contains(got, `"entries"`) {
		t.Fatalf("snapshot lacks entries object: %s", got)
	}
	if actions := decoded.Entries["msg-b"]; len(actions) != 2 || actions[0] != PruneActionImageBlocks || actions[1] != PruneActionToolResult {
		t.Fatalf("msg-b actions = %v, want sorted [image_blocks_stripped tool_result_truncated]", actions)
	}
}

func TestPruneStateRestoreToleratesFutureActionsAndSkipsEmptyUID(t *testing.T) {
	// 跨版本保守：未来版本写入的未知动作恢复时必须保留（降级升级往返回弹
	// 比丢弃决策更危险）；空 UID 条目违反不可修剪口径，恢复时跳过。
	raw := `{"version":1,"entries":{"msg-old":["image_blocks_stripped","reasoning_archived"],"":[],"msg-empty":["tool_result_truncated"]}}`
	ps, err := RestorePruneState([]byte(raw))
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if got := ps.Actions("msg-old"); len(got) != 2 || got[0] != PruneActionImageBlocks || got[1] != PruneAction("reasoning_archived") {
		t.Fatalf("future action dropped during restore: %v", got)
	}
	if ps.Len() != 2 {
		t.Fatalf("Len = %d, want 2 (empty-UID entries skipped)", ps.Len())
	}
}

func TestPruneStateRestoreRejectsMalformed(t *testing.T) {
	for name, raw := range map[string]string{
		"not json":       `{`,
		"wrong version":  `{"version":99,"entries":{}}`,
		"entries object": `{"version":1,"entries":[]}`,
	} {
		if _, err := RestorePruneState([]byte(raw)); err == nil {
			t.Fatalf("%s: restore accepted malformed snapshot", name)
		}
	}
}

func TestPruneStateConcurrentRecord(t *testing.T) {
	// -race 冒烟：多回合并发记账（微压缩与空闲修剪同批触发）不得竞争。
	ps := NewPruneState()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			_ = ps.Record("msg-a", PruneActionImageBlocks)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			_ = ps.Record("msg-a", PruneActionToolResult)
			_ = ps.Actions("msg-a")
			_, _ = ps.Snapshot()
		}
	}()
	wg.Wait()
	if !ps.Has("msg-a", PruneActionImageBlocks) || !ps.Has("msg-a", PruneActionToolResult) {
		t.Fatal("concurrent records lost a decision")
	}
}

func mustRecord(t *testing.T, ps *PruneState, uid string, action PruneAction) {
	t.Helper()
	if err := ps.Record(uid, action); err != nil {
		t.Fatalf("record %s on %s: %v", action, uid, err)
	}
}
