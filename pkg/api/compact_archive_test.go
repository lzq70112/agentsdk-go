package api

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/message"
)

// archiveRecorder 捕获归档回调收到的全部载荷，可注入固定错误。
type archiveRecorder struct {
	calls []CompactArchive
	fail  error
}

func (r *archiveRecorder) archiver(a CompactArchive) error {
	r.calls = append(r.calls, a)
	return r.fail
}

// newArchiveHistory 构造 n 条 user 消息的会话历史（u0..u{n-1}）。
func newArchiveHistory(n int) *message.History {
	hist := message.NewHistory()
	for i := 0; i < n; i++ {
		hist.Append(message.Message{Role: "user", Content: fmt.Sprintf("u%d", i)})
	}
	return hist
}

// TestCompactArchiveCallback 表驱动固化归档回调核心语义：两条压缩路径（水位
// 阈值压缩、prompt-too-long 反应式压缩——含 AutoCompact 未配置时的兜底构造）
// 在提交点把被替换的原始消息切片与边界元数据递给宿主注入的回调。注入即开启，
// SDK 不落盘，存哪里怎么存由宿主决定。
func TestCompactArchiveCallback(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		run            func(t *testing.T, rec *archiveRecorder) *message.History // 驱动一次压缩
		wantSessionID  string
		wantTrigger    string
		wantSummarized int // 被摘要掉的消息条数
		wantPreserved  int // 压缩后保留的条数
		wantFirstMsg   string
	}{
		{
			name: "阈值压缩触发归档回调且载荷完整",
			run: func(t *testing.T, rec *archiveRecorder) *message.History {
				comp := newCompactor(CompactConfig{Enabled: true, PreserveCount: 1, Threshold: 0.1}, 1).
					withArchiver(rec.archiver)
				hist := newArchiveHistory(5)
				ok, err := comp.maybeCompact(context.Background(), hist, &compactStubModel{resp: "summary"}, "", nil, "sess-threshold")
				if err != nil || !ok {
					t.Fatalf("maybeCompact ok=%v err=%v", ok, err)
				}
				return hist
			},
			wantSessionID:  "sess-threshold",
			wantTrigger:    CompactTriggerThreshold,
			wantSummarized: 4,
			wantPreserved:  1,
			wantFirstMsg:   "u0",
		},
		{
			name: "反应式压缩触发归档回调且载荷完整",
			run: func(t *testing.T, rec *archiveRecorder) *message.History {
				comp := newCompactor(CompactConfig{Enabled: true, PreserveCount: 2, Threshold: 0.1}, 1).
					withArchiver(rec.archiver)
				hist := newArchiveHistory(5)
				ok, err := comp.reactiveCompact(context.Background(), hist, &compactStubModel{resp: "summary"}, "sess-reactive")
				if err != nil || !ok {
					t.Fatalf("reactiveCompact ok=%v err=%v", ok, err)
				}
				return hist
			},
			wantSessionID:  "sess-reactive",
			wantTrigger:    CompactTriggerReactive,
			wantSummarized: 4,
			wantPreserved:  1,
			wantFirstMsg:   "u0",
		},
		{
			name: "AutoCompact未配置时兜底构造的compactor同样携带归档回调",
			run: func(t *testing.T, rec *archiveRecorder) *message.History {
				rt := &Runtime{opts: Options{CompactArchiver: rec.archiver}}
				comp := rt.reactiveCompactor() // rt.compactor == nil → 兜底构造路径
				if comp == nil {
					t.Fatal("expected fallback compactor")
				}
				hist := newArchiveHistory(5)
				ok, err := comp.reactiveCompact(context.Background(), hist, &compactStubModel{resp: "summary"}, "sess-fallback")
				if err != nil || !ok {
					t.Fatalf("reactiveCompact ok=%v err=%v", ok, err)
				}
				return hist
			},
			wantSessionID:  "sess-fallback",
			wantTrigger:    CompactTriggerReactive,
			wantSummarized: 3, // 兜底 PreserveCount 默认 5 → preserve=5/2=2 → cut=3
			wantPreserved:  2,
			wantFirstMsg:   "u0",
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rec := &archiveRecorder{}
			hist := tt.run(t, rec)
			if len(rec.calls) != 1 {
				t.Fatalf("expected exactly 1 archive call, got %d", len(rec.calls))
			}
			got := rec.calls[0]
			if got.SessionID != tt.wantSessionID {
				t.Fatalf("SessionID = %q, want %q", got.SessionID, tt.wantSessionID)
			}
			if got.Trigger != tt.wantTrigger {
				t.Fatalf("Trigger = %q, want %q", got.Trigger, tt.wantTrigger)
			}
			if got.SummarizedCount != tt.wantSummarized {
				t.Fatalf("SummarizedCount = %d, want %d", got.SummarizedCount, tt.wantSummarized)
			}
			if got.PreserveCount != tt.wantPreserved {
				t.Fatalf("PreserveCount = %d, want %d", got.PreserveCount, tt.wantPreserved)
			}
			if len(got.Messages) != tt.wantSummarized {
				t.Fatalf("len(Messages) = %d, want %d", len(got.Messages), tt.wantSummarized)
			}
			if got.Messages[0].Content != tt.wantFirstMsg {
				t.Fatalf("Messages[0].Content = %q, want %q", got.Messages[0].Content, tt.wantFirstMsg)
			}
			// 提交点语义：回调到达时压缩已提交——历史首条为摘要消息，其后为
			// 保留窗口原文。
			msgs := hist.All()
			if len(msgs) != 1+tt.wantPreserved {
				t.Fatalf("compacted history len = %d, want %d: %+v", len(msgs), 1+tt.wantPreserved, msgs)
			}
			if msgs[0].Role != "assistant" || !strings.Contains(msgs[0].Content, "summary") {
				t.Fatalf("expected summary message first, got %+v", msgs[0])
			}
		})
	}
}

// TestCompactArchiveCallbackErrorDoesNotBlockCompaction 固化：归档是旁路能力，
// 回调返回错误仅记日志，压缩照常提交，错误不向上传播、回合不受影响。
func TestCompactArchiveCallbackErrorDoesNotBlockCompaction(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		run  func(t *testing.T, rec *archiveRecorder) (*message.History, bool, error)
	}{
		{
			name: "阈值压缩路径",
			run: func(t *testing.T, rec *archiveRecorder) (*message.History, bool, error) {
				comp := newCompactor(CompactConfig{Enabled: true, PreserveCount: 1, Threshold: 0.1}, 1).
					withArchiver(rec.archiver)
				hist := newArchiveHistory(5)
				ok, err := comp.maybeCompact(context.Background(), hist, &compactStubModel{resp: "summary"}, "", nil, "sess-err")
				return hist, ok, err
			},
		},
		{
			name: "反应式压缩路径",
			run: func(t *testing.T, rec *archiveRecorder) (*message.History, bool, error) {
				comp := newCompactor(CompactConfig{Enabled: true, PreserveCount: 2}, 1).
					withArchiver(rec.archiver)
				hist := newArchiveHistory(5)
				ok, err := comp.reactiveCompact(context.Background(), hist, &compactStubModel{resp: "summary"}, "sess-err-reactive")
				return hist, ok, err
			},
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rec := &archiveRecorder{fail: errors.New("disk full")}
			hist, ok, err := tc.run(t, rec)
			if err != nil || !ok {
				t.Fatalf("compaction must proceed despite archiver failure: ok=%v err=%v", ok, err)
			}
			if len(rec.calls) != 1 {
				t.Fatalf("expected archiver invoked once, got %d", len(rec.calls))
			}
			msgs := hist.All()
			if len(msgs) == 0 || msgs[0].Role != "assistant" || !strings.Contains(msgs[0].Content, "summary") {
				t.Fatalf("expected compaction committed, got %+v", msgs)
			}
		})
	}
}

// TestCompactArchiveNilCallbackKeepsLegacyBehavior 固化：未注入回调（nil）时
// 压缩行为与旧版完全一致——不回调、不报错、摘要与保留窗口照常。
func TestCompactArchiveNilCallbackKeepsLegacyBehavior(t *testing.T) {
	t.Parallel()

	comp := newCompactor(CompactConfig{Enabled: true, PreserveCount: 1, Threshold: 0.1}, 1)
	hist := newArchiveHistory(5)
	ok, err := comp.maybeCompact(context.Background(), hist, &compactStubModel{resp: "summary"}, "", nil, "")
	if err != nil || !ok {
		t.Fatalf("maybeCompact ok=%v err=%v", ok, err)
	}
	msgs := hist.All()
	if len(msgs) != 2 {
		t.Fatalf("compacted history len = %d, want 2: %+v", len(msgs), msgs)
	}
	if msgs[0].Role != "assistant" || !strings.Contains(msgs[0].Content, "summary") {
		t.Fatalf("expected summary first, got %+v", msgs[0])
	}
	if msgs[1].Role != "user" || msgs[1].Content != "u4" {
		t.Fatalf("expected preserved tail u4, got %+v", msgs[1])
	}
}
