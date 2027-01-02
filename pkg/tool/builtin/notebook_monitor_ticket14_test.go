package toolbuiltin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

)

// 票 T14：#37 notebook_edit delete 不强制 new_source / cell_id 类型错显式报
// 错；#38 monitor timeout 封顶 / 非流式增量聚合。

func notebookTestFile(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "nb.ipynb")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestNotebookEditDeleteWithoutNewSource(t *testing.T) {
	// #37：delete 模式 new_source 可省（官方语义）——修复前 Required 强制报错。
	p := notebookTestFile(t, `{"cells":[{"cell_type":"code","id":"aaa11111","metadata":{},"source":["x=1"]}],"metadata":{},"nbformat":4,"nbformat_minor":5}`)
	tn := NewNotebookEditToolWithRoot(filepath.Dir(p))
	res, err := tn.Execute(context.Background(), map[string]interface{}{
		"notebook_path": p, "edit_mode": "delete", "cell_id": "aaa11111",
	})
	if err != nil {
		t.Fatalf("delete without new_source should succeed: %v", err)
	}
	if !res.Success {
		t.Fatalf("delete result not success: %s", res.Output)
	}
}

func TestNotebookEditDeleteWithNewSourceIgnored(t *testing.T) {
	// #37：delete 带 new_source 忽略不报错（按官方语义处理）。
	p := notebookTestFile(t, `{"cells":[{"cell_type":"code","id":"aaa11111","metadata":{},"source":["x=1"]}],"metadata":{},"nbformat":4,"nbformat_minor":5}`)
	tn := NewNotebookEditToolWithRoot(filepath.Dir(p))
	if _, err := tn.Execute(context.Background(), map[string]interface{}{
		"notebook_path": p, "edit_mode": "delete", "cell_id": "aaa11111", "new_source": "ignored",
	}); err != nil {
		t.Fatalf("delete with new_source should be ignored: %v", err)
	}
}

func TestNotebookEditCellIDTypeError(t *testing.T) {
	// #37：cell_id 非字符串显式报错（修复前静默 coerce 为空串）。
	p := notebookTestFile(t, `{"cells":[{"cell_type":"code","id":"aaa11111","metadata":{},"source":["x=1"]}],"metadata":{},"nbformat":4,"nbformat_minor":5}`)
	tn := NewNotebookEditToolWithRoot(filepath.Dir(p))
	_, err := tn.Execute(context.Background(), map[string]interface{}{
		"notebook_path": p, "cell_id": 123,
	})
	if err == nil || !strings.Contains(err.Error(), "cell_id must be string") {
		t.Fatalf("cell_id type error should be explicit, got %v", err)
	}
}

func TestNotebookEditInsertWithoutCellIDNotesPosition(t *testing.T) {
	// #37：insert 缺 cell_id 插开头（行为保留），结果注明位置。
	p := notebookTestFile(t, `{"cells":[{"cell_type":"code","id":"aaa11111","metadata":{},"source":["x=1"]}],"metadata":{},"nbformat":4,"nbformat_minor":5}`)
	tn := NewNotebookEditToolWithRoot(filepath.Dir(p))
	res, err := tn.Execute(context.Background(), map[string]interface{}{
		"notebook_path": p, "edit_mode": "insert", "cell_type": "markdown", "new_source": "hi",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Output, "inserted at the beginning") {
		t.Fatalf("insert without cell_id should note position, got: %s", res.Output)
	}
}

func TestMonitorTimeoutClamped(t *testing.T) {
	// #38：timeout=1h 被 clamp 到封顶（60min，与 bash 域同源）。
	params := map[string]interface{}{"timeout": float64(3600)}
	timeout, _, err := monitorParams(params)
	if err != nil {
		t.Fatal(err)
	}
	if timeout != monitorMaxTimeout {
		t.Fatalf("timeout=1h should clamp to %v, got %v", monitorMaxTimeout, timeout)
	}
	// 未传 timeout 取默认。
	timeout, _, err = monitorParams(map[string]interface{}{})
	if err != nil || timeout != monitorDefaultTimeout {
		t.Fatalf("default timeout: %v err=%v", timeout, err)
	}
	// 合法值不受影响。
	timeout, _, err = monitorParams(map[string]interface{}{"timeout": float64(30)})
	if err != nil || timeout != 30*time.Second {
		t.Fatalf("timeout=30s: %v err=%v", timeout, err)
	}
}

func TestMonitorNonStreamingAggregatesChunks(t *testing.T) {
	// #38：非流式 Execute 的最终输出包含增量内容（修复前 emit no-op 全丢）。
	b := NewBashToolWithRoot(t.TempDir())
	mt := NewMonitorTool(b)
	job, err := b.startBackgroundJob(context.Background(), "echo monitor-aggregate-evidence", t.TempDir(), 0, true)
	if err != nil {
		t.Fatal(err)
	}
	// 等 job 终态后 monitor 直接收尾读尾巴。
	deadline := time.Now().Add(10 * time.Second)
	for job.statusNow() == bashJobRunning && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	res, err := mt.Execute(context.Background(), map[string]interface{}{"job_id": job.id})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Output, "monitor-aggregate-evidence") {
		t.Fatalf("non-streaming result should contain aggregated chunk output, got: %s", res.Output)
	}
}
