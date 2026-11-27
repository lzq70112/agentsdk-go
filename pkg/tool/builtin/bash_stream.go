package toolbuiltin

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

func openCommandPipes(cmd *exec.Cmd) (io.ReadCloser, io.ReadCloser, error) {
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, fmt.Errorf("stdout pipe: %w", err)
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return nil, nil, fmt.Errorf("stderr pipe: %w", err)
	}
	return stdoutPipe, stderrPipe, nil
}

// StreamExecute runs the bash command while emitting incremental output. It
// preserves backwards compatibility by sharing validation and metadata with
// Execute, and spools output to disk after crossing the configured threshold.
func (b *BashTool) StreamExecute(ctx context.Context, params map[string]interface{}, emit func(chunk string, isStderr bool)) (*tool.ToolResult, error) {
	if ctx == nil {
		return nil, errors.New("context is nil")
	}
	if b == nil || b.validator == nil {
		return nil, errors.New("bash tool is not initialised")
	}

	// 后台分支与 Execute 同口径：run_in_background 命中即委托 Execute 走
	// executeBackground，启动 job 立即返回。流式分发的场景（StreamSink 非空）
	// 此前会静默丢弃该参数、前台跑满 timeout——后台结果是一行 job_id 确认，
	// 没有增量输出语义，委托后 StreamSink 在此路径不生效。
	if bashRunInBackground(params) {
		return b.Execute(ctx, params)
	}

	command, err := extractCommand(params)
	if err != nil {
		return nil, err
	}
	if err := b.validator.Validate(command); err != nil {
		return nil, err
	}
	workdir, err := b.resolveWorkdir(params)
	if err != nil {
		return nil, err
	}
	timeout, err := b.resolveTimeout(params)
	if err != nil {
		return nil, err
	}

	execCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		execCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	// 命令物化为临时脚本执行，与 Execute 共用同一通道（多行/超长脚本支持）。
	scriptPath, cleanupScript, err := bashMaterializeScript(command)
	if err != nil {
		return nil, err
	}
	defer cleanupScript()

	bashPath, _ := ResolveBashExecutable()
	cmd := exec.CommandContext(execCtx, bashPath, scriptPath)
	cmd.Env = b.childEnv(os.Environ())
	cmd.Dir = workdir

	openPipes := b.openPipes
	if openPipes == nil {
		openPipes = openCommandPipes
	}
	stdoutPipe, stderrPipe, err := openPipes(cmd)
	if err != nil {
		return nil, err
	}

	sessionDir := filepath.Join(bashOutputBaseDir(), sanitizePathComponent(bashSessionID(ctx)))
	spool := newBashOutputSpool(b.effectiveOutputThresholdBytes(), sessionDir)
	defer spool.cleanup()
	start := time.Now()
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start command: %w", err)
	}

	diskLimit := b.effectiveMaxDiskOutputBytes()
	stopWatch := spool.watchDiskLimit(execCtx, func() { _ = bashKillProcessTree(cmd.Process) }, diskLimit)

	readCtx, stopReads := context.WithCancel(execCtx)
	defer stopReads()
	defer stdoutPipe.Close()
	defer stderrPipe.Close()

	var closePipesOnce sync.Once
	closePipes := func() {
		closePipesOnce.Do(func() {
			_ = stdoutPipe.Close()
			_ = stderrPipe.Close()
		})
	}

	cancelWatcherDone := make(chan struct{})
	go func() {
		select {
		case <-execCtx.Done():
			// Unblock scanners promptly when timeout/cancel fires. This keeps the
			// old read-before-wait ordering (better output reliability) while
			// preventing wg.Wait from hanging on inherited child FDs.
			stopReads()
			closePipes()
		case <-cancelWatcherDone:
		}
	}()

	var stdoutErr, stderrErr error
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		stdoutErr = consumeStream(readCtx, stdoutPipe, emit, spool, false)
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		stderrErr = consumeStream(readCtx, stderrPipe, emit, spool, true)
	}()

	wg.Wait()
	close(cancelWatcherDone)
	waitErr := cmd.Wait()
	stopWatch()

	duration := time.Since(start)

	runErr := waitErr
	if stdoutErr != nil {
		runErr = errors.Join(runErr, fmt.Errorf("stdout read: %w", stdoutErr))
	}
	if stderrErr != nil {
		runErr = errors.Join(runErr, fmt.Errorf("stderr read: %w", stderrErr))
	}

	output, outputFile, spoolErr := spool.Finalize()

	exitCode := bashExitCode(runErr)

	data := map[string]interface{}{
		"workdir":     workdir,
		"duration_ms": duration.Milliseconds(),
		"timeout_ms":  timeout.Milliseconds(),
		"exit_code":   exitCode,
	}
	if outputFile != "" {
		data["output_file"] = outputFile
	}
	if spoolErr != nil {
		data["spool_error"] = spoolErr.Error()
	}

	result := &tool.ToolResult{
		Success: runErr == nil,
		Output:  output,
		Data:    data,
	}

	if spool.overflow.Load() {
		// 磁盘上限触发：watcher 已整树终止命令，输出按失败处理并报告已
		// 落盘路径（优先于超时/取消/非零退出判定——根因是输出失控）。
		return result, fmt.Errorf("command output exceeded disk limit of %d bytes; persisted output: %s", diskLimit, outputFile)
	}

	if runErr != nil {
		if errors.Is(execCtx.Err(), context.DeadlineExceeded) {
			return result, fmt.Errorf("command timeout after %s", timeout)
		}
		if errors.Is(execCtx.Err(), context.Canceled) {
			return result, execCtx.Err()
		}
		// 非零退出码全量统一，与 Execute 一致：任何非零退出一律正常返回并
		// 在输出末尾标注退出码，判断权交模型；超时/取消/无可靠退出码仍报错。
		if exitCode > 0 {
			result.Success = true
			result.Output = appendExitCodeNote(output, exitCode)
			return result, nil
		}
		return result, fmt.Errorf("command failed: %w", runErr)
	}
	return result, nil
}

func consumeStream(ctx context.Context, r io.ReadCloser, emit func(chunk string, isStderr bool), spool *bashOutputSpool, isStderr bool) error {
	defer r.Close()
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if emit != nil {
			emit(line, isStderr)
		}
		if spool != nil {
			_ = spool.Append(line, isStderr) //nolint:errcheck // best-effort spool
			_ = spool.Append("\n", isStderr) //nolint:errcheck // best-effort spool
		}
		if ctx.Err() != nil {
			break
		}
	}
	if err := scanner.Err(); err != nil && !errors.Is(err, io.EOF) {
		if ctx.Err() != nil || errors.Is(err, os.ErrClosed) || errors.Is(err, io.ErrClosedPipe) {
			return nil
		}
		return err
	}
	return nil
}
