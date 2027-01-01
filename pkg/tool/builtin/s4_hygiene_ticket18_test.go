package toolbuiltin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// 票 18（GA-S4-07）：grep offset 越界（纯翻页超尾）不应标 truncated——
// truncated 语义是「结果被裁剪，模型可能没看到全部命中」；翻页越界时
// 结果集本身完整（就是空的），标 truncated 会误导模型以为有更多命中。
func TestGrepOffsetOutOfRangeNotTruncated(t *testing.T) {
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(path, []byte("needle\nneedle\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	g := NewGrepToolWithRoot(dir)
	res, err := g.Execute(context.Background(), map[string]any{
		"pattern": "needle", "path": dir, "output_mode": "content",
		"offset": 10,
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if res.Data.(map[string]interface{})["truncated"] == true {
		t.Fatalf("offset beyond end must not set truncated: %v", res.Data)
	}
	if !strings.Contains(res.Output, "no more results") {
		t.Fatalf("expected explicit no-more-results note, got: %q", res.Output)
	}
}

// 正常翻页（窗口内裁剪）仍标 truncated，防止误伤既有语义。
func TestGrepPaginationStillTruncated(t *testing.T) {
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(path, []byte("needle\nneedle\nneedle\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	g := NewGrepToolWithRoot(dir)
	res, err := g.Execute(context.Background(), map[string]any{
		"pattern": "needle", "path": dir, "output_mode": "content",
		"offset": 1, "head_limit": 1,
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if res.Data.(map[string]interface{})["truncated"] != true {
		t.Fatalf("in-range pagination must keep truncated: %v", res.Data)
	}
}

// 票 18（GA-S4-08）：respectGitignore=false 时 grep 也不进入 .git 等版本
// 控制元数据目录（对齐 glob 的 vcsPruningFS）——.git/objects 体量巨大且无
// 搜索价值，任何 pattern 下都不应产生命中。
func TestGrepSkipsVCSDirsEvenWithoutGitignore(t *testing.T) {
	dir := cleanTempDir(t)
	if err := os.MkdirAll(filepath.Join(dir, ".git", "objects"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".git", "objects", "blob.txt"), []byte("secret\n"), 0o600); err != nil {
		t.Fatalf("write git blob: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "src.txt"), []byte("secret\n"), 0o600); err != nil {
		t.Fatalf("write src: %v", err)
	}
	g := NewGrepToolWithRoot(dir)
	g.SetRespectGitignore(false)
	res, err := g.Execute(context.Background(), map[string]any{
		"pattern": "secret", "path": dir, "output_mode": "files_with_matches",
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if strings.Contains(res.Output, ".git") {
		t.Fatalf(".git must be pruned from grep results: %q", res.Output)
	}
	if !strings.Contains(res.Output, "src.txt") {
		t.Fatalf("expected normal file match, got: %q", res.Output)
	}
}

// 票 18（GA-S4-09）：文件末尾行恰含行内截断标记（applyLineTruncation）时，
// 视图区间已覆盖到文末，fullRead 判定不得因 lineTruncation 被降级为部分
// 视图——否则重复读不命中复用桩，模型重复烧上下文。
func TestReadFullReadWithInlineTruncatedLastLine(t *testing.T) {
	dir := cleanTempDir(t)
	long := strings.Repeat("x", 5000)
	if err := os.WriteFile(filepath.Join(dir, "big.txt"), []byte(long+"\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	rd := NewReadToolWithRoot(dir)
	ctx := tool.WithFileState(context.Background(), tool.NewFileState())
	res, err := rd.Execute(ctx, map[string]any{"file_path": filepath.Join(dir, "big.txt")})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	// 行内截断经 line_truncations 透出，但视图区间已覆盖全文，
	// truncated 须为 false（整读语义，票 18 GA-S4-09）。
	if res.Data.(map[string]interface{})["truncated"] != false {
		t.Fatalf("full view with inline truncation must report truncated=false: %v", res.Data)
	}
	if res.Data.(map[string]interface{})["line_truncations"] != 1 {
		t.Fatalf("inline truncation must be counted: %v", res.Data)
	}
	res2, err := rd.Execute(ctx, map[string]any{"file_path": filepath.Join(dir, "big.txt")})
	if err != nil {
		t.Fatalf("repeat read: %v", err)
	}
	if !strings.Contains(res2.Output, "Wasted call") {
		t.Fatalf("full read (even with inline line truncation) must hit reuse stub on repeat, got: %q", res2.Output)
	}
}

// 票 18（GA-S4-11）：body 超 5MiB 上限被 LimitReader 截断时，结果须带截断
// 标记，模型才能区分「页面就这么多」与「被截断」。
func TestWebFetchBodyTruncationMarked(t *testing.T) {
	var hits atomic.Int64
	big := strings.Repeat("<p>filler text</p>", 400000) // ~7.2MB HTML
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(big))
	}))
	t.Cleanup(srv.Close)
	w := NewWebFetchTool()
	res, err := w.Execute(context.Background(), map[string]interface{}{
		"url": srv.URL, "prompt": "summarize",
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(res.Output, "truncated") {
		t.Fatalf("expected truncation marker in output, got len=%d", len(res.Output))
	}
}

// 票 18（GA-S4-11）审查补充：缓存命中路径同样透出截断标记——被截断页面
// 二次读取若静默显示完整正文，会误导模型以为内容就这么多。
func TestWebFetchCacheHitKeepsTruncationMark(t *testing.T) {
	big := strings.Repeat("<p>filler text</p>", 400000)
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(big))
	}))
	t.Cleanup(srv.Close)
	w := NewWebFetchTool()
	ctx := context.Background()
	if _, err := w.Execute(ctx, map[string]interface{}{"url": srv.URL, "prompt": "x"}); err != nil {
		t.Fatalf("first: %v", err)
	}
	res, err := w.Execute(ctx, map[string]interface{}{"url": srv.URL, "prompt": "x"})
	if err != nil {
		t.Fatalf("cached: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected cache hit (hits=%d)", hits.Load())
	}
	if !strings.Contains(res.Output, "truncated") {
		t.Fatalf("cached truncation mark lost: len=%d", len(res.Output))
	}
}

// 票 18（GA-S4-13）：notebook 存在重复 cell id 时编辑须告警列出重复项，
// 而不是静默只命中第一个。
func TestNotebookDuplicateCellIDWarned(t *testing.T) {
	dir := cleanTempDir(t)
	nb := `{"cells":[{"cell_type":"code","id":"dup","source":["a"],"metadata":{}},{"cell_type":"code","id":"dup","source":["b"],"metadata":{}}],"metadata":{}}`
	path := filepath.Join(dir, "notebook.ipynb")
	if err := os.WriteFile(path, []byte(nb), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	n := NewNotebookEditToolWithRoot(dir)
	res, err := n.Execute(context.Background(), map[string]any{
		"notebook_path": path, "edit_mode": "replace",
		"cell_id": "dup", "new_source": "z",
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(res.Output, "dup") || !strings.Contains(res.Output, "duplicate") {
		t.Fatalf("expected duplicate id warning, got: %q", res.Output)
	}
}

// 票 18（GA-S4-14）：newCellID 随机源失败时不再恒返回 "cell"（与既有 cell
// id 撞名），退化为确定性去重 id 仍由调用侧循环保证不撞既有 id。
func TestNotebookNewCellIDRandomFailureNoCellFallback(t *testing.T) {
	existing := []interface{}{}
	for i := 0; i < 3; i++ {
		existing = append(existing, &jsonObject{keys: []string{"id"}, vals: map[string]interface{}{"id": "cell"}})
	}
	got := newCellID(existing)
	if got == "cell" {
		t.Fatalf("newCellID must never return bare 'cell' fallback: %q", got)
	}
}

// 票 18（GA-S4-17）：超长 tool_search query 限长拒绝，防止正则回溯耗时面。
func TestToolSearchQueryLengthCap(t *testing.T) {
	ts := NewToolSearchTool(toolSearchTestTools())
	long := strings.Repeat("a", 4096)
	_, err := ts.Execute(context.Background(), map[string]any{"query": long})
	if err == nil {
		t.Fatalf("expected error for oversized query")
	}
	if !strings.Contains(err.Error(), "too long") {
		t.Fatalf("expected too-long error, got: %v", err)
	}
}

// 票 18（GA-S4-19）：stopped job 的错误信息须透出 errMsg 细节（如超时文案），
// 而非统一 "command stopped before completion"。
func TestForegroundResultFromJobStoppedKeepsErrMsg(t *testing.T) {
	b := NewBashToolWithRoot(cleanTempDir(t))
	job := &bashJob{
		id:         "test-job",
		outputPath: filepath.Join(cleanTempDir(t), "out.log"),
		startedAt:  time.Now(),
		done:       make(chan struct{}),
		status:     bashJobStopped,
		errMsg:     "command timeout after 2s",
	}
	res, err := b.foregroundResultFromJob(job, time.Second)
	if err == nil {
		t.Fatalf("expected error for stopped job")
	}
	if !strings.Contains(err.Error(), "command timeout after 2s") {
		t.Fatalf("stopped error must carry errMsg detail, got: %v", err)
	}
	if res == nil {
		t.Fatalf("expected result alongside error")
	}
}

// 票 18（GA-S4-19）：suppressNotify 置位时序加固——终态写入者不再依赖
// "置位先于 goroutine 启动" 的脆弱前置：notifyJobDone 分发前若抑制位被
// 后置清除，仍以事件快照时刻为准（此处验证置位期终态不触发回调）。
func TestNotifyJobDoneSuppressedDuringPromoteWindow(t *testing.T) {
	b := NewBashToolWithRoot(cleanTempDir(t))
	var fired atomic.Int64
	var fn BashJobDoneFunc = func(BashJobDoneEvent) { fired.Add(1) }
	b.SetJobDoneCallback(fn)
	tmp := cleanTempDir(t)
	job := &bashJob{
		id:         "test-job-2",
		outputPath: filepath.Join(tmp, "out.log"),
		startedAt:  time.Now(),
		done:       make(chan struct{}),
		status:     bashJobCompleted,
	}
	job.suppressNotify.Store(true)
	b.notifyJobDone(job)
	if fired.Load() != 0 {
		t.Fatalf("suppressed job must not notify, fired=%d", fired.Load())
	}
	job.suppressNotify.Store(false)
	job.status = bashJobRunning // 非终态仍不通知（快照守卫）
	b.notifyJobDone(job)
	if fired.Load() != 0 {
		t.Fatalf("non-terminal snapshot must not notify, fired=%d", fired.Load())
	}
}
