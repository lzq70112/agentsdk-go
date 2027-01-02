package middleware

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func logSetOutput(w *syncBuffer) {
	if w == nil {
		log.SetOutput(os.Stderr)
	} else {
		log.SetOutput(w)
	}
}

// 票 40 #101：超限后 sessions/events 条目数封顶断言。
func TestTraceSessionAndEventLimits(t *testing.T) {
	dir := t.TempDir()
	mw := NewTraceMiddleware(dir)
	mw.sessionLimit = 3
	mw.eventLimit = 5
	mw.renderEveryN = 1

	// 4 个会话 → sessions 封顶 3（LRU 淘汰最久未用）。
	for i := 0; i < 4; i++ {
		id := fmt.Sprintf("sess-%d", i)
		_ = mw.sessionFor(id)
		mw.record(context.WithValue(context.Background(), TraceSessionIDContextKey, id),
			StageBeforeAgent, &State{Iteration: i})
	}
	mw.mu.Lock()
	nSessions := len(mw.sessions)
	mw.mu.Unlock()
	if nSessions > 3 {
		t.Fatalf("sessions leaked: %d > 3", nSessions)
	}
	if len(mw.sessionEvict) != nSessions {
		t.Fatalf("sessionEvict out of sync: %d vs %d", len(mw.sessionEvict), nSessions)
	}

	// 单会话灌 20 条事件 → events 封顶 5。
	sess := mw.sessionFor("sess-flood")
	for i := 0; i < 20; i++ {
		sess.append(TraceEvent{Stage: "before_agent"}, mw)
	}
	sess.mu.Lock()
	nEvents := len(sess.events)
	sess.mu.Unlock()
	if nEvents != 5 {
		t.Fatalf("events not capped: %d != 5", nEvents)
	}
	mw.Close()
}

// 票 40 #111：含 "</script>" 的事件 JSON 注入后不提前闭合 script。
// 说明：json.Marshal 默认把 < > & 转义为 \u003c，本身已安全；转义层
// （"</"→"<\/"）是 Marshal 转义被关闭时的纵深防御。此处断言最终输出不
// 含可闭合的 </script> 注入序列。
func TestTraceEventsJSONScriptEscape(t *testing.T) {
	// 自管目录：Windows 下 -race 偶发句柄关闭滞后会让 t.TempDir 清理报错，
	// 与被测行为无关，这里容忍 RemoveAll 失败。
	dir, _ := os.MkdirTemp("", "trace-xss-test")
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	mw := NewTraceMiddleware(dir)
	sess, err := mw.newSessionLocked("xss")
	if err != nil {
		t.Fatalf("newSessionLocked: %v", err)
	}
	sess.events = []TraceEvent{{Stage: `</script><img src=x onerror=alert(1)>`}}
	if err := mw.renderHTML(sess); err != nil {
		t.Fatalf("renderHTML: %v", err)
	}
	mw.Close() // 先关 jsonl 句柄，TempDir 清理才不会撞 Windows 文件占用。
	html := readFile(t, sess.htmlPath)
	if strings.Contains(html, "</script><img") {
		t.Fatalf("unescaped </script> injection survived")
	}
}

// 票 40 #112：chain 超时错误信息含超时值。
func TestChainTimeoutErrorContainsDuration(t *testing.T) {
	slow := Funcs{
		Identifier:    "slow",
		OnBeforeAgent: func(ctx context.Context, st *State) error { time.Sleep(200 * time.Millisecond); return nil },
	}
	c := NewChain([]Middleware{slow}, WithTimeout(20*time.Millisecond))
	err := c.Execute(context.Background(), StageBeforeAgent, &State{})
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !strings.Contains(err.Error(), "20ms") {
		t.Fatalf("timeout error missing duration: %v", err)
	}
}

// 票 40 #112：WriteHTTPTrace 失败记 warn 日志（不静默吞）——通过注入一个
// 会失败的 writer 验证 Wrap 不中断响应即可（日志面用 log.SetOutput 捕获）。
func TestHTTPTraceWriteFailureLogged(t *testing.T) {
	var buf syncBuffer
	logSetOutput(&buf)
	defer logSetOutput(nil)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	failing := &failingWriter{}
	mw := NewHTTPTraceMiddleware(failing)
	req := httptest.NewRequest(http.MethodGet, srv.URL, nil)
	rec := httptest.NewRecorder()
	mw.Wrap(http.NotFoundHandler()).ServeHTTP(rec, req)
	if !strings.Contains(buf.String(), "write trace failed") {
		t.Fatalf("expected warn log for failed write, got %q", buf.String())
	}
}

type failingWriter struct{}

func (f *failingWriter) WriteHTTPTrace(event *HTTPTraceEvent) error { return errors.New("disk full") }

// 票 40 #113：并发 Set/Get -race 干净。
func TestStateSetGetConcurrent(t *testing.T) {
	st := &State{}
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := fmt.Sprintf("k%d", i%4)
			st.Set(key, i)
			st.Get(key)
			st.Delete(key)
		}(i)
	}
	wg.Wait()
}

// 票 40 #115：HideConsole 与既有 SysProcAttr 标志叠加不丢失（Windows）。

