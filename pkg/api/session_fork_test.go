package api

import (
	"context"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/model"
)

// 票 10：会话 fork/branch——从既有会话历史复制出独立新会话（新 ID）分叉执行，
// 原会话不受影响。历史副本语义：新会话从源历史克隆起步，双方后续演化互不相干。

// TestForkSession_CopiesHistoryNewID_OriginalUntouched 守住验收 1：fork 后新
// 会话拥有源会话的完整历史副本且拿到全新 ID，在它上面继续 Run 时模型请求带着
// fork 过来的历史 + 新 prompt；源会话历史字节不动（分叉试错不污染主线）。
func TestForkSession_CopiesHistoryNewID_OriginalUntouched(t *testing.T) {
	mdl := &historyCaptureModel{content: "ok"}
	rt, err := New(context.Background(), Options{
		ProjectRoot:         t.TempDir(),
		Model:               mdl,
		EnabledBuiltinTools: []string{},
		RulesEnabled:        boolPtr(false),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if _, err := rt.Run(context.Background(), Request{SessionID: "s1", Prompt: "first"}); err != nil {
		t.Fatalf("Run s1: %v", err)
	}
	before, ok := rt.SessionHistory("s1")
	if !ok || len(before) != 2 {
		t.Fatalf("source history = %+v, ok=%v", before, ok)
	}

	forkID, err := rt.ForkSession("s1")
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	if !strings.HasPrefix(forkID, "s1-fork-") {
		t.Fatalf("fork id = %q, want s1-fork-* prefix", forkID)
	}
	forked, ok := rt.SessionHistory(forkID)
	if !ok {
		t.Fatal("fork session history missing")
	}
	if len(forked) != len(before) {
		t.Fatalf("fork history len = %d, want %d", len(forked), len(before))
	}
	for i := range before {
		if forked[i].Content != before[i].Content || forked[i].Role != before[i].Role {
			t.Fatalf("fork history diverges at %d: %+v vs %+v", i, forked[i], before[i])
		}
		if forked[i].UID != before[i].UID {
			t.Fatalf("fork history UID mismatch at %d: fork 复制应保留 UID 以衔接修剪账本", i)
		}
	}

	// 在 fork 会话上继续执行：模型请求 = fork 历史 + 新 prompt。
	if _, err := rt.Run(context.Background(), Request{SessionID: forkID, Prompt: "continue here"}); err != nil {
		t.Fatalf("Run fork: %v", err)
	}
	last := mdl.requests[len(mdl.requests)-1]
	if len(last.Messages) != 3 || last.Messages[0].Content != "first" || last.Messages[2].Content != "continue here" {
		t.Fatalf("fork run messages = %+v", last.Messages)
	}

	// 源会话不受 fork 后续执行影响。
	after, ok := rt.SessionHistory("s1")
	if !ok || len(after) != len(before) {
		t.Fatalf("source history mutated by fork: before=%d after len=%d ok=%v", len(before), len(after), ok)
	}
}

// TestForkSessionAt_PrefixBranchPoint 守住"从任意历史点分支"：keepMessages=N
// 只保留开头 N 条消息作为分叉点，源会话完整历史不动。
func TestForkSessionAt_PrefixBranchPoint(t *testing.T) {
	mdl := &historyCaptureModel{content: "ok"}
	rt, err := New(context.Background(), Options{
		ProjectRoot:         t.TempDir(),
		Model:               mdl,
		EnabledBuiltinTools: []string{},
		RulesEnabled:        boolPtr(false),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if _, err := rt.Run(context.Background(), Request{SessionID: "s1", Prompt: "m1"}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, err := rt.Run(context.Background(), Request{SessionID: "s1", Prompt: "m2"}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	forkID, err := rt.ForkSessionAt("s1", 1)
	if err != nil {
		t.Fatalf("ForkSessionAt: %v", err)
	}
	forked, ok := rt.SessionHistory(forkID)
	if !ok || len(forked) != 1 || forked[0].Content != "m1" {
		t.Fatalf("prefix fork history = %+v, ok=%v", forked, ok)
	}
	if src, ok := rt.SessionHistory("s1"); !ok || len(src) != 4 {
		t.Fatalf("source history = %d msgs, ok=%v, want 4 untouched", len(src), ok)
	}
}

// TestForkSession_MissingSourceFails 守住错误面：源会话不存在（且宿主 loader
// 也拿不到）时明确报错，不返回半初始化的新会话 ID。
func TestForkSession_MissingSourceFails(t *testing.T) {
	rt := newTestRuntime(t, staticModel{content: "ok"}, CompactConfig{})
	if _, err := rt.ForkSession("no-such-session"); err == nil {
		t.Fatal("expected error for missing source session")
	}
}

// TestForkSession_CopiesPruneState 守住上下文口径一致：修剪账本按消息 UID 记账，
// fork 复制历史必须连带复制修剪决策，否则被裁剪过的工具结果在新会话里复活，
// 模型看到与源会话不同的上下文（长会话分叉的上下文口径错误）。
func TestForkSession_CopiesPruneState(t *testing.T) {
	mdl := &historyCaptureModel{content: "ok"}
	rt, err := New(context.Background(), Options{
		ProjectRoot:         t.TempDir(),
		Model:               mdl,
		EnabledBuiltinTools: []string{},
		RulesEnabled:        boolPtr(false),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if _, err := rt.Run(context.Background(), Request{SessionID: "s1", Prompt: "hello"}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	hist, err := rt.histories.Get("s1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	target := hist.All()[0].UID
	if err := rt.prunes.forSession("s1").Record(target, PruneActionToolResult); err != nil {
		t.Fatalf("Record: %v", err)
	}

	forkID, err := rt.ForkSession("s1")
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	if !rt.prunes.forSession(forkID).Has(target, PruneActionToolResult) {
		t.Fatal("prune decisions not copied to fork session")
	}
}

// TestForkSession_DoesNotResurrectThroughLoader 守住一个隐性坑：fork 的新会话
// ID 对宿主 HistoryLoader 而言是全新标识（宿主尚未持久化它）。fork 后立即被
// LRU 逐出再 Run，会从 loader 拿到空历史——这里验证 fork 出的会话在未逐出窗口
// 内自洽，并把"宿主须持久化 fork 会话"写成文档约束（见实现笔记）。
func TestForkSession_RunAfterForkKeepsHistory(t *testing.T) {
	loaderCalls := map[string]int{}
	mdl := &historyCaptureModel{content: "ok"}
	rt, err := New(context.Background(), Options{
		ProjectRoot:         t.TempDir(),
		Model:               mdl,
		EnabledBuiltinTools: []string{},
		RulesEnabled:        boolPtr(false),
		HistoryLoader: func(sid string) ([]message.Message, error) {
			loaderCalls[sid]++
			return nil, nil
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if _, err := rt.Run(context.Background(), Request{SessionID: "s1", Prompt: "base"}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	forkID, err := rt.ForkSession("s1")
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	if _, err := rt.Run(context.Background(), Request{SessionID: forkID, Prompt: "again"}); err != nil {
		t.Fatalf("Run fork: %v", err)
	}
	// fork 会话在缓存内自带历史：第二轮请求应含 fork 历史（2 条）+ 新 prompt
	//（1 条）= 3 条消息，而不是 loader 空历史 + 新 prompt（历史丢失）。
	last := mdl.requests[len(mdl.requests)-1]
	if len(last.Messages) != 3 {
		t.Fatalf("fork second-run messages = %d, want 4 (2 fork + 2 new)", len(last.Messages))
	}
	if loaderCalls[forkID] != 0 {
		t.Fatalf("loader called for fork session %d times; in-cache fork must not reload empty history", loaderCalls[forkID])
	}
}

var _ = message.Message{}
var _ = model.Response{}
