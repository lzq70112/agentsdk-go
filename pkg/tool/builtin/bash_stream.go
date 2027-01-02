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
	"sync/atomic"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// bashStreamEOFGrace 是 bash 进程退出后等待输出管道 EOF 的空闲宽限：正常场景
// EOF 在进程退出后毫秒级到达；超期未到说明分离后代（Start-Process 启动的
// 常驻服务等）继承了管道写端并仍存活，此时强制断开读端解锁读循环——对齐
// Execute 路径 cmd.WaitDelay 的收尾语义（不挂死优先于等待全量 EOF）。
const bashStreamEOFGrace = 2 * time.Second

// openCommandPipes 为 cmd 挂接手动输出管道。不用 exec.Cmd 的 StdoutPipe：那会
// 把读端登记进 parentIOPipes，cmd.Wait 一旦执行就立即关闭读端，读循环与
// Wait 无法解耦。手动管道由本工具自管：cmd.Wait 只等进程退出（可尽早异步
// 调用以感知退出），读端收尾由 StreamExecute 的 EOF 兜底负责。
// 返回的 closeWriteEnds 必须在 cmd.Start 成功后立即调用：关闭父进程侧写端
// 副本，此后 EOF 只取决于子进程树（bash 及其后代）是否还持有写端。
func openCommandPipes(cmd *exec.Cmd) (io.ReadCloser, io.ReadCloser, func(), error) {
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("stdout pipe: %w", err)
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		return nil, nil, nil, fmt.Errorf("stderr pipe: %w", err)
	}
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW
	return stdoutR, stderrR, func() {
		_ = stdoutW.Close()
		_ = stderrW.Close()
	}, nil
}

// progressReader 在每次读到数据时刷新进度时间戳：EOF 兜底 watcher 据此区分
// "输出仍在推进"（不打断）与"进程已退出且输出停止超过宽限"（强制断开）。
type progressReader struct {
	r    io.ReadCloser
	last *int64 // atomic UnixNano
}

func (p *progressReader) Read(buf []byte) (int, error) {
	n, err := p.r.Read(buf)
	if n > 0 {
		atomic.StoreInt64(p.last, time.Now().UnixNano())
	}
	return n, err
}

func (p *progressReader) Close() error { return p.r.Close() }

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
	// 持久 cwd（票 03 遗留补接）：流式路径与前台 Execute 同口径——显式
	// workdir 一次性生效（不探测更新）；否则用会话持久 cwd 起步，结束时
	// 探测更新。
	startDir, explicitWorkdir, err := b.persistentWorkdir(ctx, params, b.root)
	if err != nil {
		return nil, err
	}
	var workdir string
	if explicitWorkdir {
		workdir, err = b.resolveWorkdir(params)
	} else {
		workdir, err = b.ensureDirectory(startDir)
	}
	if err != nil {
		return nil, err
	}
	// FS 边界守卫（票 06）：与 Execute 同口径，命令里的写目标出界即拒。
	if err := b.writeGuard.Check(command, b.root); err != nil {
		return nil, err
	}
	// 资源限流（票 06）：流式路径与前台共用并发命令名额。
	releaseSlot, err := b.acquireCommandSlot()
	if err != nil {
		return nil, err
	}
	defer releaseSlot()
	timeout, err := b.resolveTimeout(params)
	if err != nil {
		return nil, err
	}

	// 超时转后台（票 #35）：与 Execute 同口径接入 promoteOnTimeout——超时
	// 不杀树，命令转后台 job 继续跑，返回 jobId 与已有输出。
	if b.promoteOnTimeout && timeout > 0 {
		return b.executeWithPromotion(ctx, command, workdir, timeout)
	}

	execCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		execCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	// 命令物化为临时脚本执行，与 Execute 共用同一通道（多行/超长脚本支持）。
	// 非显式 workdir 的调用前置安装 EXIT trap pwd 探测（票 03 遗留补接），
	// 结束后提取最终目录更新持久 cwd。
	var scriptPath string
	var cleanupScript func()
	if explicitWorkdir {
		scriptPath, cleanupScript, err = bashMaterializeScript(command)
	} else {
		scriptPath, cleanupScript, err = bashMaterializeScriptWithProbe(command)
	}
	if err != nil {
		return nil, err
	}
	defer cleanupScript()

	bashPath, _ := ResolveBashExecutable()
	cmd := exec.CommandContext(execCtx, bashPath, scriptPath)
	cmd.Env = b.childEnv(ctx, os.Environ())
	cmd.Dir = workdir

	// 超时/取消整树终止 + WaitDelay 兜底，与 Execute 同一套语义（bash.go）。
	// 手动管道不登记进 exec 的 parentIOPipes，这些收尾碰不到读端；读端由
	// 下方 EOF 兜底 watcher 负责。
	bashConfigureProcessGroup(cmd)
	cmd.Cancel = func() error {
		_ = bashKillProcessTree(cmd.Process)
		return nil
	}
	cmd.WaitDelay = 5 * time.Second

	openPipes := b.openPipes
	if openPipes == nil {
		openPipes = openCommandPipes
	}
	stdoutPipe, stderrPipe, closeWriteEnds, err := openPipes(cmd)
	if err != nil {
		return nil, err
	}

	sessionDir := filepath.Join(bashOutputBaseDir(), sanitizePathComponent(bashSessionID(ctx)))
	spool := newBashOutputSpool(b.effectiveOutputThresholdBytes(), sessionDir)
	defer spool.cleanup()
	start := time.Now()
	if err := cmd.Start(); err != nil {
		_ = stdoutPipe.Close()
		_ = stderrPipe.Close()
		return nil, fmt.Errorf("start command: %w", err)
	}
	// 父进程侧写端副本立即关闭：此后 EOF 只取决于子进程树是否还持有写端。
	closeWriteEnds()

	diskLimit := b.effectiveMaxDiskOutputBytes()
	stopWatch := spool.watchDiskLimit(execCtx, func() { _ = bashKillProcessTree(cmd.Process) }, diskLimit)

	readCtx, stopReads := context.WithCancel(execCtx)
	defer stopReads()

	var closePipesOnce sync.Once
	closePipes := func() {
		closePipesOnce.Do(func() {
			_ = stdoutPipe.Close()
			_ = stderrPipe.Close()
		})
	}
	defer closePipes()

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

	// EOF 兜底：bash 退出后，分离后代握住管道写端时 EOF 永不到来，读循环会
	// 一路挂到超时/取消（未传 timeout 时是默认 10 分钟）。读端包一层进度
	// 心跳，进程退出后若输出停止超过 bashStreamEOFGrace 则强制断开读端解锁；
	// 输出仍在推进则不打断，不截断正常输出。
	var lastProgress int64 = time.Now().UnixNano()
	monitor := func(r io.ReadCloser) io.ReadCloser {
		return &progressReader{r: r, last: &lastProgress}
	}
	readersDone := make(chan struct{})

	var stdoutErr, stderrErr error
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		stdoutErr = consumeStream(readCtx, monitor(stdoutPipe), emit, spool, false)
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		stderrErr = consumeStream(readCtx, monitor(stderrPipe), emit, spool, true)
	}()

	go func() {
		wg.Wait()
		close(readersDone)
	}()

	// cmd.Wait 独立 goroutine 尽早调用：进程退出即被感知，不等读循环（手动
	// 管道不受 Wait 的 parentIOPipes 收尾影响）。结果单点记录，主流程经
	// waitRecorded 同步读取，退出码不丢。
	var (
		waitErr      error
		waitOnce     sync.Once
		waitRecorded = make(chan struct{})
	)
	recordWait := func(err error) {
		waitOnce.Do(func() {
			waitErr = err
			close(waitRecorded)
		})
	}
	waitDoneCh := make(chan error, 1)
	go func() { waitDoneCh <- cmd.Wait() }()

	eofWatcherDone := make(chan struct{})
	go func() {
		defer close(eofWatcherDone)
		select {
		case err := <-waitDoneCh:
			recordWait(err)
		case <-readersDone:
			return
		}
		for {
			select {
			case <-readersDone:
				return
			case <-time.After(100 * time.Millisecond):
				if time.Since(time.Unix(0, atomic.LoadInt64(&lastProgress))) > bashStreamEOFGrace {
					stopReads()
					closePipes()
					return
				}
			}
		}
	}()

	wg.Wait()
	close(cancelWatcherDone)

	// 取 cmd.Wait 结果：watcher 已记录则读记录；尚未记录（读循环先结束而
	// 进程未退，如超时杀树中）则从 channel 吸收，保证等进程退出拿到退出码。
	select {
	case err := <-waitDoneCh:
		recordWait(err)
	case <-waitRecorded:
	}
	<-eofWatcherDone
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

	// 提取探测 pwd 更新持久 cwd（票 03 遗留补接）：越界/不存在拒绝更新并
	// 记 note；非显式 workdir 才探测（与 Execute 同口径）。
	var cwdNote string
	if !explicitWorkdir {
		var cleaned string
		cleaned, cwdNote = b.updateSessionCwd(ctx, false, output)
		output = cleaned
	}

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
	if cwdNote != "" {
		data["cwd_note"] = cwdNote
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
