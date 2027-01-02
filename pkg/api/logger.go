package api

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// apiLogConfig 是 apiLogger 的不可变配置快照：文件路径与 verbose 级别打包
// 同源更新。printf/warnf 经 atomic.Pointer.Load 取到一致组合——单次日志调用
// 内级别与去向不会错配（票 2026-12-20-runtime-efficiency-15）。
type apiLogConfig struct {
	path    string
	verbose bool
}

// emptyAPILogConfig：未 init 时的默认配置——无文件 sink（printf 静默、
// warnf 走 stderr），与治理前 `&apiLogger{verbose: false}` 初始语义一致。
// 创建后只读，跨 goroutine 共享安全。
var emptyAPILogConfig = &apiLogConfig{}

// apiLogger writes runtime diagnostics to an optional file sink and stderr.
// Routine diagnostics go to the file; warnings/errors are also mirrored to
// stderr so operators still see critical problems without the full stream.
//
// The logger opens the file for each write and closes it immediately so that
// tests and short-lived Runtimes do not hold handles that block temp-directory
// cleanup (notably on Windows).
//
// 并发模型（票 2026-12-20-runtime-efficiency-15）：实例经进程级共享，配置
// (path, verbose) 为不可变快照经 atomic.Pointer 存取——initRuntimeLogger
// 重配与任意 goroutine 的日志读并发安全；mu 只串行化同一文件的追加写。
type apiLogger struct {
	mu  sync.Mutex
	cfg atomic.Pointer[apiLogConfig]
	// capture 非空时启用内存 sink（测试注入）：printf/warnf 把日志追加进
	// 切片而不落文件，便于断言日志同构性。
	capture *[]string
	// fileFailed 标记最近一次文件写失败已提示（写失败提示只发一次，防刷屏）。
	fileFailed bool
}

// config 返回当前配置快照；未 init 时返回默认空配置（语义同原初始实例）。
func (l *apiLogger) config() *apiLogConfig {
	if c := l.cfg.Load(); c != nil {
		return c
	}
	return emptyAPILogConfig
}

// newAPILogConfig constructs the config for a logger that appends to
// <dir>/agentsdk-YYYYMMDD.log. If dir is empty there is no file sink and logs
// are only written through warnf. Production callers typically set dir to
// <ProjectRoot>/.agents/logs.
func newAPILogConfig(dir string, verbose bool) (*apiLogConfig, error) {
	cfg := &apiLogConfig{verbose: verbose}
	if dir == "" {
		return cfg, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create log dir %s: %w", dir, err)
	}
	cfg.path = filepath.Join(dir, fmt.Sprintf("agentsdk-%s.log", time.Now().Format("20060102")))
	return cfg, nil
}

// printf writes a routine diagnostic to the file sink, and to stderr only
// when verbose mode is enabled.
func (l *apiLogger) printf(format string, args ...any) {
	if l == nil {
		return
	}
	msg := fmt.Sprintf(format, args...)
	cfg := l.config()
	if cfg.verbose {
		log.Printf("%s", msg)
	}
	l.writeToFile(cfg, msg)
}

// warnf writes a warning or error to both the file sink and stderr.
func (l *apiLogger) warnf(format string, args ...any) {
	if l == nil {
		log.Printf(format, args...)
		return
	}
	msg := fmt.Sprintf(format, args...)
	log.Printf("%s", msg)
	l.writeToFile(l.config(), msg)
}

func (l *apiLogger) writeToFile(cfg *apiLogConfig, msg string) {
	if l.capture != nil {
		l.mu.Lock()
		*l.capture = append(*l.capture, msg)
		l.mu.Unlock()
		return
	}
	if cfg.path == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := os.OpenFile(cfg.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		// 写文件失败至少提示一次（票 33 #97）：原实现完全静默，日志文件坏了
		// 运营无从知晓。只提示一次防每条日志刷屏；再次成功写文件后重新武装。
		if !l.fileFailed {
			l.fileFailed = true
			log.Printf("api: log file write failed (path=%s): %v (further failures silenced)", cfg.path, err)
		}
		return
	}
	l.fileFailed = false
	defer f.Close()
	fmt.Fprintf(f, "%s %s\n", time.Now().Format(time.RFC3339), msg)
}

// runtimeLogger is the process-wide logging sink used by pkg/api. 实例进程级
// 单例，配置由 initRuntimeLogger 就地重配（atomic 快照，race-free）。
//
// Because it is process-wide, the last configured Runtime controls the log
// destination. Production deployments typically create one Runtime per process,
// so this is acceptable. Tests that create many Runtimes with different
// ProjectRoot values may share the same log file.
var runtimeLogger = &apiLogger{}

// initRuntimeLogger reconfigures the process-wide logger in place: the last
// successful init wins（原「最后构造者替换实例」语义的 race-free 等价——
// 读点全部即时经全局取用，无实例长期持有）。Failures are logged to stderr
// and keep the previous configuration, do not prevent runtime construction.
func initRuntimeLogger(dir string, verbose bool) {
	cfg, err := newAPILogConfig(dir, verbose)
	if err != nil {
		log.Printf("api: logger init failed: %v", err)
		return
	}
	runtimeLogger.cfg.Store(cfg)
}

// stringLen returns the length of s in characters (runes).
func stringLen(s string) int {
	return len([]rune(s))
}

// summarize returns a compact representation of a payload: rune count and,
// when small enough, the full text. The goal is to avoid dumping large
// contexts into logs while still keeping short values readable.
func summarize(label, s string, maxChars int) string {
	n := stringLen(s)
	if n <= maxChars {
		return fmt.Sprintf("%s=%d(%q)", label, n, s)
	}
	runes := []rune(s)
	return fmt.Sprintf("%s=%d(%q...%q)", label, n, string(runes[:maxChars/2]), string(runes[n-maxChars/2:]))
}
