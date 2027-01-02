package middleware

import (
	"context"
	"strings"
	"sync"
)

// Stage enumerates the interception points supported by the chain.
type Stage int

const (
	StageBeforeAgent Stage = iota
	StageBeforeTool
	StageAfterTool
	StageAfterAgent
)

// State carries mutable execution data shared across middleware invocations.
// The concrete types stored in these fields are left to callers; middleware
// should type-assert to what it expects.
type State struct {
	Iteration   int
	Agent       any
	ModelInput  any
	ModelOutput any
	ToolCall    any
	ToolResult  any
	// Values 是跨 middleware 共享的可变元数据。票 40 #113：直接 map 读写
	// 存在并发 data race，新代码用 Set/Get/Delete；Values 字段保留供既有
	// 同步调用方使用（如 api 侧串行赋值）。
	Values map[string]any
}

// valuesMu 保护 Values 的并发访问（票 40 #113）。middleware 各阶段串行执行，
// 锁主要兜底 trace_helpers 与异步面的交叉读写。
var stateValuesMu sync.RWMutex

// Set 存一个 Values 元数据，并发安全。
func (st *State) Set(key string, value any) {
	if st == nil || strings.TrimSpace(key) == "" {
		return
	}
	stateValuesMu.Lock()
	defer stateValuesMu.Unlock()
	if st.Values == nil {
		st.Values = map[string]any{}
	}
	st.Values[key] = value
}

// Get 取一个 Values 元数据，并发安全；不存在返回 (nil, false)。
func (st *State) Get(key string) (any, bool) {
	if st == nil {
		return nil, false
	}
	stateValuesMu.RLock()
	defer stateValuesMu.RUnlock()
	v, ok := st.Values[key]
	return v, ok
}

// Delete 删除一个 Values 元数据，并发安全。
func (st *State) Delete(key string) {
	if st == nil {
		return
	}
	stateValuesMu.Lock()
	defer stateValuesMu.Unlock()
	delete(st.Values, key)
}

// Middleware defines all four interception points. Implementations may
// no-op individual methods when the hook is not needed.
type Middleware interface {
	Name() string
	BeforeAgent(ctx context.Context, st *State) error
	BeforeTool(ctx context.Context, st *State) error
	AfterTool(ctx context.Context, st *State) error
	AfterAgent(ctx context.Context, st *State) error
}

// Funcs is a helper that turns a set of function pointers into a Middleware.
// Unspecified hooks default to no-ops.
type Funcs struct {
	Identifier string

	OnBeforeAgent func(ctx context.Context, st *State) error
	OnBeforeTool  func(ctx context.Context, st *State) error
	OnAfterTool   func(ctx context.Context, st *State) error
	OnAfterAgent  func(ctx context.Context, st *State) error
}

func (f Funcs) Name() string {
	if f.Identifier != "" {
		return f.Identifier
	}
	return "middleware"
}

func (f Funcs) BeforeAgent(ctx context.Context, st *State) error {
	if f.OnBeforeAgent == nil {
		return nil
	}
	return f.OnBeforeAgent(ctx, st)
}

func (f Funcs) BeforeTool(ctx context.Context, st *State) error {
	if f.OnBeforeTool == nil {
		return nil
	}
	return f.OnBeforeTool(ctx, st)
}

func (f Funcs) AfterTool(ctx context.Context, st *State) error {
	if f.OnAfterTool == nil {
		return nil
	}
	return f.OnAfterTool(ctx, st)
}

func (f Funcs) AfterAgent(ctx context.Context, st *State) error {
	if f.OnAfterAgent == nil {
		return nil
	}
	return f.OnAfterAgent(ctx, st)
}
