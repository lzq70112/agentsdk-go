package tool

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
)

// Executor wires tool registry lookup with sandbox enforcement.
// A nil sandbox manager disables enforcement.
type Executor struct {
	registry       *Registry
	sandbox        *sandbox.Manager
	persister      *OutputPersister
	maxOutputSize  int
	perToolTimeout time.Duration
}

const defaultMaxToolOutputSize = 100 * 1024

// truncationNoPersisterMarker 附加在「超出输出上限被截断、且未配置
// OutputPersister」的结果尾部（票 26 / GAP #73）——此前截断只有文本尾巴，
// 无结构化标记可判定。
const truncationNoPersisterMarker = "[truncated: no_persister]"

// TimeoutProvider 允许工具声明自身执行超时（优先于 Executor 兜底）。
type TimeoutProvider interface {
	Timeout() time.Duration
}

// perToolTimeoutOf 解析单次工具调用的有效超时：工具显式声明优先，未声明
// 时用 executor 兜底（<=0 表示不启用）。
func perToolTimeoutOf(tool Tool, fallback time.Duration) time.Duration {
	if provider, ok := tool.(TimeoutProvider); ok {
		if d := provider.Timeout(); d > 0 {
			return d
		}
	}
	return fallback
}

// NewExecutor constructs an executor backed by the provided registry. When
// registry is nil a fresh Registry is created so callers never receive a nil
// executor by accident.
func NewExecutor(registry *Registry, sb *sandbox.Manager) *Executor {
	if registry == nil {
		registry = NewRegistry()
	}
	return &Executor{registry: registry, sandbox: sb, maxOutputSize: defaultMaxToolOutputSize}
}

// Registry exposes the underlying registry primarily for tests.
func (e *Executor) Registry() *Registry { return e.registry }

// Sandbox exposes the configured sandbox manager (nil disables enforcement).
func (e *Executor) Sandbox() *sandbox.Manager {
	if e == nil {
		return nil
	}
	return e.sandbox
}

// Execute runs a single tool call. Parameters are shallow-cloned before being
// handed over to the tool to avoid concurrent callers mutating shared maps.
func (e *Executor) Execute(ctx context.Context, call Call) (*CallResult, error) {
	if e == nil || e.registry == nil {
		return nil, errors.New("executor is not initialised")
	}
	if strings.TrimSpace(call.Name) == "" {
		return nil, errors.New("tool name is empty")
	}

	if e.sandbox != nil {
		if err := e.sandbox.Enforce(call.Path, call.Host, call.Usage); err != nil {
			return nil, err
		}
	}

	tool, err := e.registry.Get(call.Name)
	if err != nil {
		return nil, err
	}

	// 票 11（gap-fix #9）：主链路 schema 校验。此前校验仅存于 Registry.Execute
	//（runtime_tool_executor 主链路经本方法直达工具实现，required/enum/type
	// 全不校验）。与本方法同一 registry 的 validator（DefaultValidator 缺省）
	// 同口径先校验，错误形态与 Registry.Execute 一致（"tool %s validation
	// failed: %w"）。Registry.Execute 自行校验、不经本方法，无双份开销。
	if schema := tool.Schema(); schema != nil {
		e.registry.mu.RLock()
		validator := e.registry.validator
		e.registry.mu.RUnlock()
		if validator != nil {
			if err := validator.Validate(call.Params, schema); err != nil {
				return nil, fmt.Errorf("tool %s validation failed: %w", call.Name, err)
			}
		}
	}

	params := call.cloneParams()
	started := time.Now()
	var (
		res     *ToolResult
		execErr error
	)
	// 票 26 / GAP #73：per-tool 超时兜底。工具显式声明的 Timeout（TimeoutProvider）
	// 优先；未声明时套 executor 兜底上限（未配置兜底则不包装）——防止单个工具
	// 卡死挂住整个回合。
	if timeout := perToolTimeoutOf(tool, e.perToolTimeout); timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	if streamingTool, ok := tool.(StreamingTool); ok && call.StreamSink != nil {
		res, execErr = streamingTool.StreamExecute(ctx, params, call.StreamSink)
	} else {
		res, execErr = tool.Execute(ctx, params)
	}
	if execErr != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) && perToolTimeoutOf(tool, e.perToolTimeout) > 0 {
		execErr = fmt.Errorf("tool %s timeout after %s: %w", call.Name, perToolTimeoutOf(tool, e.perToolTimeout), execErr)
	}
	if e.persister != nil && res != nil {
		// MaybePersist errors are logged internally; ignore return value
		e.persister.MaybePersist(call, res) //nolint:errcheck
	}
	if res != nil {
		truncatedNoPersister := e.persister == nil && res.OutputRef == nil
		applyOutputLimit(tool, res, e.maxOutputSize)
		// 票 26 / GAP #73：未配 persister 时截断只发生在 applyOutputLimit 的
		// 文本尾巴，无结构化标记——在截断说明行内附加常量标记供运行时/测试
		// 可靠判定（含在 `[truncated, ...]` 行内，不破坏既有尾部断言格式）。
		if truncatedNoPersister && strings.Contains(res.Output, "[truncated") {
			res.Output = strings.Replace(res.Output, "[truncated,", "[truncated: no_persister,", 1)
		}
	}
	cr := &CallResult{
		Call:        call,
		Result:      res,
		Err:         execErr,
		StartedAt:   started,
		CompletedAt: time.Now(),
	}
	return cr, execErr
}

// ExecuteAll runs the provided calls concurrently and preserves ordering in the
// returned slice. Each call is isolated with its own parameter copy. A call
// whose context is already cancelled before launch is skipped with ctx.Err();
// cancellation during a running call is only observed if the tool itself
// watches ctx (ExecuteAll does not abort running tools mid-flight).
func (e *Executor) ExecuteAll(ctx context.Context, calls []Call) []CallResult {
	results := make([]CallResult, len(calls))
	var wg sync.WaitGroup
	wg.Add(len(calls))

	for i := range calls {
		call := calls[i]
		go func(idx int) {
			defer wg.Done()
			if ctx != nil && ctx.Err() != nil {
				results[idx] = CallResult{Call: call, Err: ctx.Err()}
				return
			}
			cr, err := e.Execute(ctx, call)
			if cr != nil {
				results[idx] = *cr
				return
			}
			// When executor is nil, propagate error without result payload.
			results[idx] = CallResult{Call: call, Err: err}
		}(i)
	}

	wg.Wait()
	return results
}

// WithSandbox returns a shallow copy using the provided sandbox manager.
func (e *Executor) WithSandbox(sb *sandbox.Manager) *Executor {
	if e == nil {
		return NewExecutor(nil, sb)
	}
	clone := *e
	clone.sandbox = sb
	return &clone
}

// WithPerToolTimeout 设置 per-tool 超时兜底（票 26 / GAP #73）：工具显式
// 声明 Timeout 优先；<=0 关闭兜底。
func (e *Executor) WithPerToolTimeout(d time.Duration) *Executor {
	if e == nil {
		exec := NewExecutor(nil, nil)
		exec.perToolTimeout = d
		return exec
	}
	clone := *e
	clone.perToolTimeout = d
	return &clone
}

// WithOutputPersister returns a shallow copy using the provided persister.
func (e *Executor) WithOutputPersister(persister *OutputPersister) *Executor {
	if e == nil {
		exec := NewExecutor(nil, nil)
		exec.persister = persister
		return exec
	}
	clone := *e
	clone.persister = persister
	return &clone
}

func (e *Executor) WithMaxOutputSize(limit int) *Executor {
	if e == nil {
		exec := NewExecutor(nil, nil)
		exec.maxOutputSize = normalizeMaxOutputSize(limit)
		return exec
	}
	clone := *e
	clone.maxOutputSize = normalizeMaxOutputSize(limit)
	return &clone
}

func normalizeMaxOutputSize(limit int) int {
	if limit <= 0 {
		return defaultMaxToolOutputSize
	}
	return limit
}

func applyOutputLimit(tool Tool, result *ToolResult, fallback int) {
	if result == nil || result.OutputRef != nil || result.Output == "" {
		return
	}
	limit := MaxOutputSizeOf(tool, normalizeMaxOutputSize(fallback))
	if limit <= 0 || len(result.Output) <= limit {
		return
	}
	originalSize := len(result.Output)
	cut := limit
	for cut > 0 && !utf8.RuneStart(result.Output[cut]) {
		cut--
	}
	result.Output = result.Output[:cut] + "\n... [truncated, showing first " + strconv.Itoa(cut) + " of " + strconv.Itoa(originalSize) + " bytes]"
}
