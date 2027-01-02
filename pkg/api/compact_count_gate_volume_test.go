package api

import (
	"context"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/message"
)

// 票 compact-count-gate-volume-blind-spot：压缩「无可压区间」判定纯条数的盲区。
// 生产实证（2027-01-02，coord-8eea780547b65573）：旧注入 bug 把会话打成
// [摘要, system 巨45.1万, assistant 小, user 巨44.9万] 共 4 条、90.6 万字符，
// used=277,906 > limit=262,144 tokens；手动 /compact 回「没有可以压缩」、阈值
// 自动压缩同样静默跳过——preserve(5) >= len(4) 的纯条数门槛在体积走查之前
// 短路，票 C 的 32K 保留窗口护栏根本执行不到，会话永久卡死在超限水位。
// 本文件固化修复契约：
// ①条数不足但体积超窗的历史必须能压：cut 下探钳 0 后体积走查无条件执行，
//   巨消息整体挤出进归档，压缩后历史只剩摘要；
// ②条数不足且体积不超窗的小历史保持幂等（compacted=false、零归档、零改动）；
// ③阈值路径同形态可压（同一盲区的 threshold 面）。

// blindSpotHistory 构造生产事故形态：4 条消息、两条 45 万字符量级巨消息、
// 总体积 ~90 万字符，条数少于 PreserveCount=5。
func blindSpotHistory() *message.History {
	hist := message.NewHistory()
	hist.Append(message.Message{Role: "assistant", Content: "old summary of earlier turns"})
	hist.Append(giantMessage("giant-sys:", 450_000))
	hist.Append(message.Message{Role: "assistant", Content: "ok"})
	hist.Append(giantMessage("giant-user:", 449_000))
	return hist
}

func TestCompactCountGateFewMessagesHugeVolumeManual(t *testing.T) {
	t.Parallel()

	rec := &archiveRecorder{}
	comp := newCompactor(CompactConfig{Enabled: true, PreserveCount: 5, Threshold: 0.1}, 1).
		withArchiver(rec.archiver)
	hist := blindSpotHistory()

	ok, _, err := comp.manualCompactWithFocus(context.Background(), hist, &compactStubModel{resp: "summary"}, "sess-blind-manual", "")
	if err != nil || !ok {
		t.Fatalf("manualCompactWithFocus: ok=%v err=%v（条数少体积巨的历史必须可压）", ok, err)
	}

	msgs := hist.All()
	if len(msgs) != 1 {
		t.Fatalf("expected summary-only history, got %d msgs", len(msgs))
	}
	if msgs[0].Role != "assistant" || !strings.Contains(msgs[0].Content, compactSummaryWrapper) {
		t.Fatalf("expected summary message, got role=%s content=%.80q", msgs[0].Role, msgs[0].Content)
	}
	// 归档零丢失：两条巨消息原文完整进归档。
	if len(rec.calls) != 1 {
		t.Fatalf("expected 1 archive call, got %d", len(rec.calls))
	}
	got := rec.calls[0]
	var archivedSys, archivedUser bool
	for _, m := range got.Messages {
		if len(m.Content) == len("giant-sys:")+450_000 {
			archivedSys = true
		}
		if len(m.Content) == len("giant-user:")+449_000 {
			archivedUser = true
		}
	}
	if !archivedSys || !archivedUser {
		t.Fatalf("giant messages missing from archive: sys=%v user=%v", archivedSys, archivedUser)
	}
	if got.SummarizedCount+got.PreserveCount != 4 {
		t.Fatalf("archive accounting: summarized=%d preserved=%d, want sum=4", got.SummarizedCount, got.PreserveCount)
	}
}

func TestCompactCountGateSmallHistoryStaysIdempotent(t *testing.T) {
	t.Parallel()

	rec := &archiveRecorder{}
	comp := newCompactor(CompactConfig{Enabled: true, PreserveCount: 5, Threshold: 0.1}, 1).
		withArchiver(rec.archiver)
	hist := message.NewHistory()
	for i := 0; i < 3; i++ {
		hist.Append(message.Message{Role: "user", Content: "small message"})
	}
	before := hist.All()

	ok, _, err := comp.manualCompactWithFocus(context.Background(), hist, &compactStubModel{resp: "summary"}, "sess-blind-idem", "")
	if err != nil {
		t.Fatalf("expected idempotent success, got err %v", err)
	}
	if ok {
		t.Fatalf("small history must stay idempotent (compacted=false), got true")
	}
	if len(hist.All()) != len(before) {
		t.Fatalf("history must be unchanged: before=%d after=%d", len(before), len(hist.All()))
	}
	if len(rec.calls) != 0 {
		t.Fatalf("no archive call expected, got %d", len(rec.calls))
	}
}

func TestCompactCountGateFewMessagesHugeVolumeThreshold(t *testing.T) {
	t.Parallel()

	rec := &archiveRecorder{}
	comp := newCompactor(CompactConfig{Enabled: true, PreserveCount: 5, Threshold: 0.1}, 1).
		withArchiver(rec.archiver)
	hist := blindSpotHistory()

	ok, err := comp.maybeCompact(context.Background(), hist, &compactStubModel{resp: "summary"}, "", nil, "sess-blind-threshold")
	if err != nil || !ok {
		t.Fatalf("maybeCompact: ok=%v err=%v（超限且体积超窗时阈值路径必须可压）", ok, err)
	}
	msgs := hist.All()
	if len(msgs) != 1 || msgs[0].Role != "assistant" {
		t.Fatalf("expected summary-only history, got %d msgs, first role=%s", len(msgs), msgs[0].Role)
	}
	if got := historyCharSize(msgs); got >= 40000 {
		t.Fatalf("compacted context volume = %d bytes, want < 40000", got)
	}
}
