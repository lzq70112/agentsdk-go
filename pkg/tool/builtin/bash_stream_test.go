package toolbuiltin

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestBashToolStreamExecute(t *testing.T) {
	t.Parallel()

	tool := NewBashToolWithSandbox("", nil)
	tool.SetOutputThresholdBytes(1)

	var out []string
	res, err := tool.StreamExecute(context.Background(), map[string]interface{}{
		"command": "echo hello",
	}, func(chunk string, _ bool) {
		out = append(out, chunk)
	})
	if err != nil {
		t.Fatalf("stream execute failed: %v", err)
	}
	if !res.Success {
		t.Fatalf("expected success")
	}
	if res.Output == "" {
		data, ok := res.Data.(map[string]interface{})
		if !ok {
			t.Fatalf("expected data map, got %T", res.Data)
		}
		if _, ok := data["output_file"]; !ok {
			t.Fatalf("expected output text or output_file reference")
		}
	}
}

func TestBashToolStreamExecuteOpenPipesError(t *testing.T) {
	t.Parallel()

	tool := NewBashToolWithSandbox("", nil)
	tool.openPipes = func(*exec.Cmd) (io.ReadCloser, io.ReadCloser, func(), error) {
		return nil, nil, nil, errors.New("pipes failed")
	}
	if _, err := tool.StreamExecute(context.Background(), map[string]any{"command": "echo hi"}, nil); err == nil || !strings.Contains(err.Error(), "pipes failed") {
		t.Fatalf("expected open pipes error, got %v", err)
	}
}

func TestBashToolStreamExecuteJoinsReadErrors(t *testing.T) {
	t.Parallel()

	tool := NewBashToolWithSandbox("", nil)
	tool.openPipes = func(*exec.Cmd) (io.ReadCloser, io.ReadCloser, func(), error) {
		return &errReadCloser{err: errors.New("stdout failed")}, &errReadCloser{err: errors.New("stderr failed")}, func() {}, nil
	}
	_, err := tool.StreamExecute(context.Background(), map[string]any{"command": "echo hi"}, nil)
	if err == nil || !strings.Contains(err.Error(), "command failed") {
		t.Fatalf("expected command failed error, got %v", err)
	}
}

func TestBashToolStreamExecuteErrors(t *testing.T) {
	t.Parallel()

	if _, err := (*BashTool)(nil).StreamExecute(context.Background(), nil, nil); err == nil {
		t.Fatalf("expected nil tool error")
	}
	if _, err := NewBashToolWithSandbox("", nil).StreamExecute(nil, nil, nil); err == nil {
		t.Fatalf("expected nil context error")
	}
	if _, err := NewBashToolWithSandbox("", nil).StreamExecute(context.Background(), map[string]any{}, nil); err == nil {
		t.Fatalf("expected missing command error")
	}

	root := t.TempDir()
	if _, err := NewBashToolWithRoot(root).StreamExecute(context.Background(), map[string]any{
		"command": "echo ok | cat",
	}, nil); err == nil {
		t.Fatalf("expected command error")
	}

	if _, err := NewBashToolWithSandbox("", nil).StreamExecute(context.Background(), map[string]any{
		"command": "printf 'hi'",
		"timeout": "bad",
	}, nil); err == nil {
		t.Fatalf("expected timeout parsing error")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := NewBashToolWithSandbox("", nil).StreamExecute(ctx, map[string]interface{}{
		"command": "printf 'hi'",
	}, nil)
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled error, got %v", err)
	}
}

func TestBashToolStreamExecuteCancelAfterStart(t *testing.T) {
	t.Parallel()

	tool := NewBashToolWithSandbox("", nil)
	tool.AllowShellMetachars(true)

	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	errCh := make(chan error, 1)

	go func() {
		_, err := tool.StreamExecute(ctx, map[string]any{"command": "echo start; sleep 10"}, func(string, bool) {
			select {
			case <-started:
			default:
				close(started)
			}
		})
		errCh <- err
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatalf("command did not start producing output")
	}
	cancel()

	select {
	case err := <-errCh:
		if err == nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("expected canceled error, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("StreamExecute did not return after cancel")
	}
}

// 非零退出码全量统一（StreamExecute 与 Execute 一致）：exit 7 正常返回并标注。
func TestBashToolStreamExecuteNonZeroExitReturnsNormally(t *testing.T) {
	t.Parallel()

	tool := NewBashToolWithSandbox("", nil)
	res, err := tool.StreamExecute(context.Background(), map[string]any{"command": "exit 7"}, nil)
	if err != nil || res == nil {
		t.Fatalf("res=%v err=%v", res, err)
	}
	if !res.Success {
		t.Fatalf("expected Success=true, output=%q", res.Output)
	}
	if !strings.Contains(res.Output, "Exit code: 7") {
		t.Fatalf("expected exit code note, got %q", res.Output)
	}
}

func TestBashToolStreamExecuteTimeoutDoesNotHangWithBackgroundChild(t *testing.T) {
	t.Parallel()

	tool := NewBashToolWithSandbox("", nil)
	tool.AllowShellMetachars(true)

	started := time.Now()
	res, err := tool.StreamExecute(context.Background(), map[string]interface{}{
		"command": "sleep 6 & while true; do sleep 1; done",
		"timeout": 0.5,
	}, nil)
	elapsed := time.Since(started)

	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "timeout") {
		t.Fatalf("expected timeout error, got %v", err)
	}
	if res == nil || res.Success {
		t.Fatalf("expected failed result, got %#v", res)
	}
	if elapsed > 6*time.Second {
		t.Fatalf("stream execute drained too slowly after timeout: %s", elapsed)
	}
}

func TestConsumeStreamBreaksOnCanceledContext(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 10 {
			if _, err := pw.Write([]byte("line\n")); err != nil {
				return
			}
		}
		_ = pw.Close()
	}()

	seen := 0
	err := consumeStream(ctx, pr, func(string, bool) {
		seen++
		if seen == 2 {
			cancel()
		}
	}, nil, false)
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
	<-done
}

func TestBashToolStreamExecuteInvalidWorkdir(t *testing.T) {
	tool := NewBashToolWithSandbox("", nil)
	if _, err := tool.StreamExecute(context.Background(), map[string]interface{}{
		"command": "printf 'hi'",
		"workdir": "/path/does-not-exist",
	}, nil); err == nil {
		t.Fatalf("expected workdir error")
	}
}

func TestConsumeStreamReadError(t *testing.T) {
	reader := &errReadCloser{err: errors.New("read failed")}
	if err := consumeStream(context.Background(), reader, nil, nil, false); err == nil {
		t.Fatalf("expected read error")
	}
}

type errReadCloser struct {
	err error
}

func (e *errReadCloser) Read([]byte) (int, error) { return 0, e.err }
func (e *errReadCloser) Close() error             { return nil }

// 回归：流式分发（StreamSink 非空）是 IM/admin 等流式场景的唯一执行路径，
// run_in_background 此前在该路径被静默丢弃、长命令前台跑满 timeout 阻塞
// 整个回合。修复后必须与 Execute 同口径：启动 job 立即返回确认，不等待
// 命令完成、不产生流式输出。
func TestBashToolStreamExecuteRunInBackground(t *testing.T) {
	t.Parallel()

	tool := NewBashToolWithSandbox("", nil)
	for name, bg := range map[string]interface{}{"bool": true, "string": "true"} {
		streamed := false
		started := time.Now()
		res, err := tool.StreamExecute(context.Background(), map[string]interface{}{
			"command":           "sleep 30",
			"run_in_background": bg,
		}, func(string, bool) { streamed = true })
		elapsed := time.Since(started)
		if err != nil {
			t.Fatalf("%s: stream execute failed: %v", name, err)
		}
		if streamed {
			t.Fatalf("%s: background job must not stream output", name)
		}
		if !res.Success || !strings.Contains(res.Output, "job_id=") {
			t.Fatalf("%s: expected background ack, got success=%v output=%q", name, res.Success, res.Output)
		}
		if elapsed > 5*time.Second {
			t.Fatalf("%s: background dispatch waited for command completion: %s", name, elapsed)
		}
		data, ok := res.Data.(map[string]interface{})
		if !ok {
			t.Fatalf("%s: expected data map, got %T", name, res.Data)
		}
		id, _ := data["job_id"].(string)
		if id == "" {
			t.Fatalf("%s: expected job_id in data, got %#v", name, data)
		}
		job, ok := tool.jobs.get(id)
		if !ok {
			t.Fatalf("%s: job %s not registered", name, id)
		}
		if status, _, _, _ := job.snapshot(); status != bashJobRunning {
			t.Fatalf("%s: expected running job, got %s", name, status)
		}
		job.stop()
	}
}

// 回归哨兵（2026-12-07 charger 事故）：agent 用 powershell Start-Process 部署
// 常驻服务（im-robot.exe）后，分离进程继承管道写端、bash 退出后 EOF 永不到
// 来，StreamExecute 一路挂到默认 10 分钟超时、被用户手动取消（context
// canceled）。修复后：进程退出且输出停止超过 bashStreamEOFGrace 即强制收尾
// 正常返回，输出完整、分离进程不受影响继续跑。
func TestBashToolStreamExecuteDetachedProcessHoldsPipe(t *testing.T) {
	t.Parallel()

	tool := NewBashToolWithSandbox("", nil)
	tool.AllowShellMetachars(true)

	started := time.Now()
	res, err := tool.StreamExecute(context.Background(), map[string]interface{}{
		// sleep 与主命令分离且继承 stdout 写端：bash 退出后 sleep 仍握管道，
		// 复现"命令完成但 EOF 永不到来"的挂死形态。
		"command": "sleep 30 & echo done",
		"timeout": "60s",
	}, nil)
	elapsed := time.Since(started)

	if err != nil {
		t.Fatalf("stream execute failed: %v", err)
	}
	if !res.Success {
		t.Fatalf("expected success, got %#v", res)
	}
	if !strings.Contains(res.Output, "done") {
		t.Fatalf("expected full output, got %q", res.Output)
	}
	if elapsed > bashStreamEOFGrace+10*time.Second {
		t.Fatalf("detached child hung the stream path: %s", elapsed)
	}
}

// 无分离进程时 EOF 毫秒级到达，EOF 兜底不得拖慢正常完成路径。
func TestBashToolStreamExecuteNormalCompletionNotDelayed(t *testing.T) {
	t.Parallel()

	tool := NewBashToolWithSandbox("", nil)

	started := time.Now()
	res, err := tool.StreamExecute(context.Background(), map[string]interface{}{
		"command": "echo fast",
	}, nil)
	elapsed := time.Since(started)
	if err != nil || !res.Success {
		t.Fatalf("res=%#v err=%v", res, err)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("normal completion delayed: %s", elapsed)
	}
}
