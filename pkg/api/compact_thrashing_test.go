package api

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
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
// 票 12：并发用例（TestThrashingConcurrentNotifyVsSuccess）下回调来自多
// goroutine，记录须加锁防测试自身竞态。
type noticeRecorder struct {
	mu            sync.Mutex
	notifications []string
}

func (r *noticeRecorder) add(msg string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.notifications = append(r.notifications, msg)
}

func (r *noticeRecorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.notifications...)
}

func recordingNotices(rec *noticeRecorder) hooks.Middleware {
	return func(next hooks.MiddlewareHandler) hooks.MiddlewareHandler {
		return func(ctx context.Context, evt hooks.Event) error {
			if n, ok := evt.Payload.(hooks.NotificationPayload); ok {
				rec.add(n.Message)
			}
			return next(ctx, evt)
		}
	}
}

// —— 票 12 ①：thrashing 熔断 notified 与 state 双 map 非原子（B-DEF-06）——

// 熔断通知与熔断状态必须在同一锁窗口判定：recordSuccess（恢复）先于通知发送
// 发生时，通知必须被丢弃——恢复后的会话不得再收到「熔断」通知。
func TestThrashingNotifyDroppedAfterRecovery(t *testing.T) {
	var recorder noticeRecorder
	comp := thrashingCompactor(1)
	comp.withCompactHooks(&runtimeHookAdapter{executor: hooks.NewExecutor(hooks.WithMiddleware(recordingNotices(&recorder)))})
	fail := &thrashingFailModel{}
	for i := 0; i < 3; i++ {
		_, _ = comp.maybeCompact(context.Background(), thrashingHistory(), fail, "", nil, "s1")
	}
	if !comp.compactionBreakerTripped("s1") {
		t.Fatalf("expected breaker tripped")
	}
	// 恢复发生在 notifyOnce 拿锁之前（竞态窗口另一侧）：修复前 notifyOnce 只看
	// notified 标记、不看 state，会照发通知——恢复会话误收「熔断」反馈。
	comp.thrashings.recordSuccess("s1")
	comp.thrashings.notifyOnce("s1", comp.compactHooks)
	if got := len(recorder.snapshot()); got != 0 {
		t.Fatalf("expected no notification after recovery, got %d (%v)", got, recorder.snapshot())
	}
}

// 并发 notifyOnce 与 recordSuccess 交错：通知至多每会话一条，且绝不出现
// 「已恢复却仍收到通知」的错序堆积。
func TestThrashingConcurrentNotifyVsSuccess(t *testing.T) {
	var recorder noticeRecorder
	comp := thrashingCompactor(1)
	comp.withCompactHooks(&runtimeHookAdapter{executor: hooks.NewExecutor(hooks.WithMiddleware(recordingNotices(&recorder)))})
	const sessions = 50
	var wg sync.WaitGroup
	for i := 0; i < sessions; i++ {
		sid := "race-" + strconv.Itoa(i)
		for k := 0; k < 3; k++ {
			comp.thrashings.recordFailure(sid)
		}
		wg.Add(2)
		go func(sid string) { defer wg.Done(); comp.thrashings.notifyOnce(sid, comp.compactHooks) }(sid)
		go func(sid string) { defer wg.Done(); comp.thrashings.recordSuccess(sid) }(sid)
	}
	wg.Wait()
	if got := len(recorder.snapshot()); got > sessions {
		t.Fatalf("notified %d exceeds sessions %d: duplicate notifications", got, sessions)
	}
}

// —— 票 12 ②：并发 /compact 幂等（B-DEF-07）——

// 同会话并发两次手动压缩：压缩只实际执行一次，另一请求幂等成功
// （compacted=false、无错）。
//
// 判据选型（补落时修正）：**归档回调（notifyArchive）触发次数**。归档只在
// 真正执行压缩的提交点（hist.Replace 之后、锁内）回调，被幂等出口短路的请求
// 不会触发。**不能用摘要模型调用计数、也不能用 PreCompact 事件计数**——压缩
// 后历史是 [summary, tail] 共 PreserveCount+1 条，在 PreserveCount=1 时恰好
// 不满足「条数不足」幂等出口，对压缩后历史再压是既有压缩语义下的合法重复操
// 作（票 13 验收口径：/compact 语义是「能压就压」）；本票修复锁定的是**竞态
// 窗口内的双重并发执行**——两 goroutine 竞争同一 compactor.mu，先到者执行完
// 整压缩后，后到者基于压缩后历史再压属于串行合法路径（避免误导文案）；真
// 正禁止的交错是「两者都基于压缩前快照各执行一次」，该交错下归档回调会以
// 相同的原始快照触发两次、且两份摘要互相覆盖。归档快照内容断言 + 次数断言
// 将该交错锁死。
func TestCompactSessionConcurrentSecondIsIdempotentSuccess(t *testing.T) {
	comp := thrashingCompactor(1)
	hist := thrashingHistory()
	var mu sync.Mutex
	var summarizedCounts []int
	comp.withArchiver(func(a CompactArchive) error {
		mu.Lock()
		defer mu.Unlock()
		summarizedCounts = append(summarizedCounts, a.SummarizedCount)
		return nil
	})
	mdl := &compactStubModel{resp: "<summary>ok</summary>"}

	type result struct {
		ok    bool
		chars int
		err   error
	}
	results := make(chan result, 2)
	var start, done sync.WaitGroup
	start.Add(2)
	done.Add(2)
	for i := 0; i < 2; i++ {
		go func() {
			defer done.Done()
			start.Done()
			start.Wait()
			ok, chars, err := comp.manualCompactWithFocus(context.Background(), hist, mdl, "s1", "")
			results <- result{ok, chars, err}
		}()
	}
	done.Wait()
	close(results)

	executed, idempotent := 0, 0
	for r := range results {
		if r.err != nil {
			t.Fatalf("unexpected err: %v", r.err)
		}
		if r.ok {
			executed++
			if r.chars <= 0 {
				t.Fatalf("executed compact should report summary chars")
			}
		} else {
			idempotent++
		}
	}
	// 判据：统计归档快照中 SummarizedCount==5（压缩前 6 条原始消息、
	// PreserveCount=1 → cut=5）的次数。竞态交错下两请求都基于压缩前快照
	// 执行 → 两次归档都是 5 → 报 racy double execution；串行合法路径下
	// first=5、第二次基于压缩后历史为 1（或幂等短路不归档）→ 不报。
	// 注意：断言必须数「==5 的次数」而非比较 first——比较 first 的写法
	// （>1 && first != 5）在本场景是永真式，无论有无竞态都不触发（票 13
	// 曾改成该失效形态，2027-01-01 裁定改回）。
	mu.Lock()
	countPre := 0
	for _, n := range summarizedCounts {
		if n == 5 {
			countPre++
		}
	}
	mu.Unlock()
	if countPre > 1 {
		t.Fatalf("racy double execution detected: %d archives of the pre-compact snapshot (SummarizedCount=5)", countPre)
	}
	// 两个请求都必须成功返回（实际执行或幂等成功），无误导性报错。
	if executed+idempotent != 2 {
		t.Fatalf("expected 2 successful results, got executed=%d idempotent=%d", executed, idempotent)
	}
	if executed < 1 {
		t.Fatalf("expected at least 1 executed compact, got 0")
	}
}

// 单次「历史已无可压区间」请求返回幂等成功（false, nil）而非
// ErrCompactNothingToCompact——「本次已被别人压过」是正常成功路径。
func TestManualCompactNoRegionIsIdempotentSuccess(t *testing.T) {
	comp := thrashingCompactor(1)
	hist := message.NewHistory()
	hist.Append(message.Message{Role: "user", Content: "u"})
	ok, _, err := comp.manualCompact(context.Background(), hist, &compactStubModel{resp: "<summary>ok</summary>"}, "s1")
	if err != nil || ok {
		t.Fatalf("expected idempotent success (false, nil), got ok=%v err=%v", ok, err)
	}
}

// countingCompactModel 包装 compactStubModel 并统计 Complete 调用次数（并发
// 安全，供 -race 下并发双压用例断言「摘要模型调用恰好一次」）。
type countingCompactModel struct {
	inner *compactStubModel
	mu    sync.Mutex
	n     int
}

func (c *countingCompactModel) calls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

func (c *countingCompactModel) Complete(ctx context.Context, req model.Request) (*model.Response, error) {
	c.mu.Lock()
	c.n++
	c.mu.Unlock()
	return c.inner.Complete(ctx, req)
}

func (c *countingCompactModel) CompleteStream(ctx context.Context, req model.Request, cb model.StreamHandler) error {
	c.mu.Lock()
	c.n++
	c.mu.Unlock()
	return c.inner.CompleteStream(ctx, req, cb)
}
