package tool

import "context"

type Metadata struct {
	IsReadOnly        bool
	IsDestructive     bool
	IsConcurrencySafe bool
}

type MetadataProvider interface {
	Metadata() Metadata
}

type DeferrableProvider interface {
	ShouldDefer() bool
}

// DispatchHider 是可选接口：实现者在特定状态下要求从模型下发列表中隐藏自己。
// 隐藏只影响下发（AvailableTools），注册保留——误调用仍会走到 Execute，
// 由实现返回明确的拒绝引导，而不是 "tool not found"。
type DispatchHider interface {
	HiddenFromDispatch() bool
}

type OutputLimiter interface {
	MaxOutputSize() int
}

// Tool represents an executable capability exposed to the agent runtime.
type Tool interface {
	// Name returns the unique identifier of the tool.
	Name() string

	// Description gives a short human readable summary.
	Description() string

	// Schema describes the tool parameters. Nil means the tool does not expect input.
	Schema() *JSONSchema

	// Execute runs the tool with validated parameters.
	Execute(ctx context.Context, params map[string]interface{}) (*ToolResult, error)
}

func MetadataOf(tool Tool) Metadata {
	if provider, ok := tool.(MetadataProvider); ok {
		return provider.Metadata()
	}
	return Metadata{}
}

func ShouldDefer(tool Tool) bool {
	if provider, ok := tool.(DeferrableProvider); ok {
		return provider.ShouldDefer()
	}
	return false
}

// toolSessionIDContextKey 是工具执行 ctx 上会话 ID 的键（票 08）：api 层
// WithToolSessionID 注入，builtin 工具侧（SessionWorkdirOverrides 的会话
// 维度覆盖等）经 SessionIDFromContext 读取。单一类型定义保证跨包 key 相等。
type toolSessionIDContextKey struct{}

// WithSessionID 在 ctx 上挂载当前工具执行会话 ID。
func WithSessionID(ctx context.Context, sessionID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, toolSessionIDContextKey{}, sessionID)
}

// SessionIDFromContext 返回当前工具执行会话 ID；未注入返回空串。
func SessionIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(toolSessionIDContextKey{}).(string)
	return id
}

// HiddenFromDispatch 报告工具是否应从下发列表隐藏（未实现 DispatchHider 时为 false）。
func HiddenFromDispatch(t Tool) bool {
	h, ok := t.(DispatchHider)
	return ok && h.HiddenFromDispatch()
}

func MaxOutputSizeOf(tool Tool, fallback int) int {
	if provider, ok := tool.(OutputLimiter); ok {
		if limit := provider.MaxOutputSize(); limit > 0 {
			return limit
		}
	}
	return fallback
}
