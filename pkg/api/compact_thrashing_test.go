package api

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/hooks"
	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/model"
)

// thrashingFailModel 是每次 Complete 都失败的摘要模型。
type thrashingFailModel struct{ calls int }

func (s *thrashingFailModel) Complete(_ context.Context, _ model.Request) (*model.Response, error) {
	s.calls++
	return nil, errors.New("boom")
}

func (s *thrashingFailModel) CompleteStream(ctx context.Context, req model.Request, cb model.StreamHandler) error {
	resp, err := s.Complete(ctx, req)
	if err != nil {
		return err
	}
	return cb(model.StreamResult{Final: true, Response: resp})
}

func thrashingHistory() *message.History {
	hist := message.NewHistory()
	for i := 0; i < 6; i++ {
		hist.Append(message.Message{Role: "user", Content: strings.Repeat("u", 300)})
	}
	return hist
}

func thrashingCompactor(limit int) *compactor {
	return newCompactor(CompactConfig{Enabled: true, PreserveCount: 1, Threshold: 0.1, ThrashingLimit: 3}, limit)
}

// 票 06：自动压缩连续失败 N 次后熔断——不再发起摘要调用（模型调用次数停在 N）、
// 返回 nil 错误（回合不因熔断失败），且用户收到 Notification 反馈（一次性）。
func TestCompactorThrashingBreaksAfterLimit(t *testing.T) {
	mdl := &thrashingFailModel{}
	var recorder noticeRecorder
	comp := thrashingCompactor(1)
	comp.withCompactHooks(&runtimeHookAdapter{executor: hooks.NewExecutor(hooks.WithMiddleware(recordingNotices(&recorder)))})

	for i := 0; i < 3; i++ {
		ok, err := comp.maybeCompact(context.Background(), thrashingHistory(), mdl, "", nil, "s1")
		if err != nil {
			t.Fatalf("iteration %d: unexpected err %v", i, err)
		}
		_ = ok
	}
	if mdl.calls != 3 {
		t.Fatalf("expected 3 summary calls before breaker, got %d", mdl.calls)
	}
	for i := 0; i < 3; i++ {
		ok, err := comp.maybeCompact(context.Background(), thrashingHistory(), mdl, "", nil, "s1")
		if err != nil {
			t.Fatalf("post-breaker iteration %d: unexpected err %v", i, err)
		}
		if ok {
			t.Fatalf("post-breaker iteration %d: unexpected compact", i)
		}
	}
	if mdl.calls != 3 {
		t.Fatalf("expected auto compact disabled after 3 failures, calls=%d", mdl.calls)
	}
	notices := recorder.notifications
	total := 0
	for _, n := range notices {
		if strings.Contains(n, "compact") || strings.Contains(n, "压缩") {
			total++
		}
	}
	if total != 1 {
		t.Fatalf("expected exactly one user notification, got %d (%v)", total, notices)
	}
}

// 熔断只限自动压缩：手动 CompactSession 不受限，且手动成功后计数清零、
// 自动压缩恢复工作。
func TestCompactorManualCompactBypassesBreakerAndResets(t *testing.T) {
	mdl := &thrashingFailModel{}
	comp := thrashingCompactor(1)
	for i := 0; i < 3; i++ {
		_, _ = comp.maybeCompact(context.Background(), thrashingHistory(), mdl, "", nil, "s1")
	}
	if !comp.compactionBreakerTripped("s1") {
		t.Fatalf("expected breaker tripped")
	}

	good := &compactStubModel{resp: "<summary>ok</summary>"}
	hist := thrashingHistory()
	ok, chars, err := comp.manualCompact(context.Background(), hist, good, "s1")
	if err != nil || !ok {
		t.Fatalf("manual compact should bypass breaker, ok=%v err=%v", ok, err)
	}
	if chars <= 0 {
		t.Fatalf("expected summary chars, got %d", chars)
	}
	if comp.compactionBreakerTripped("s1") {
		t.Fatalf("expected breaker reset after manual success")
	}

	// 自动压缩恢复：成功压缩计数清零后再次触发不再被拦。
	autoMdl := &compactStubModel{resp: "<summary>ok2</summary>"}
	ok, err = comp.maybeCompact(context.Background(), thrashingHistory(), autoMdl, "", nil, "s1")
	if err != nil || !ok {
		t.Fatalf("expected auto compact to work again, ok=%v err=%v", ok, err)
	}
}

// 成功的自动压缩清零计数：失败两次后成功，下次失败从头计（非累计熔断）。
func TestCompactorSuccessResetsFailureCount(t *testing.T) {
	comp := thrashingCompactor(1)
	fail := &thrashingFailModel{}
	for i := 0; i < 2; i++ {
		_, _ = comp.maybeCompact(context.Background(), thrashingHistory(), fail, "", nil, "s1")
	}
	if comp.failureCount("s1") != 2 {
		t.Fatalf("expected 2 failures, got %d", comp.failureCount("s1"))
	}
	ok, err := comp.maybeCompact(context.Background(), thrashingHistory(), &compactStubModel{resp: "<summary>ok</summary>"}, "", nil, "s1")
	if err != nil || !ok {
		t.Fatalf("unexpected compact result ok=%v err=%v", ok, err)
	}
	if comp.failureCount("s1") != 0 {
		t.Fatalf("expected counter reset after success, got %d", comp.failureCount("s1"))
	}
	// 清零后再失败一次不熔断。
	_, _ = comp.maybeCompact(context.Background(), thrashingHistory(), fail, "", nil, "s1")
	if comp.compactionBreakerTripped("s1") {
		t.Fatalf("expected breaker not tripped after reset+1 failure")
	}
}

// recordingNotices 经 hooks Middleware 记录 Notification 调用供断言（不触发
// 真实 hook 执行）。票 06 测试适配：Executor 是具体类型，观察点走 Middleware。
type noticeRecorder struct {
	notifications []string
}

func recordingNotices(rec *noticeRecorder) hooks.Middleware {
	return func(next hooks.MiddlewareHandler) hooks.MiddlewareHandler {
		return func(ctx context.Context, evt hooks.Event) error {
			if n, ok := evt.Payload.(hooks.NotificationPayload); ok {
				rec.notifications = append(rec.notifications, n.Message)
			}
			return next(ctx, evt)
		}
	}
}
