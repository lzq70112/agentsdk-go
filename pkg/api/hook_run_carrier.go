package api

import "context"

// hookRunCarrier 是单次工具调用的 hook 决议载具（票 01 三缺）：在
// runtimeToolExecutor 与 runtimeHookAdapter 之间传递 PreToolUse 的 ask/allow
// 决议（官方 permissionDecision 语义）与 PostToolUse 收集的 additionalContext。
// 直连 adapter（无 tool executor）时无载具——ask 决议无审批桥即拒（不静默放行）。
type hookRunCarrier struct {
	// allow 由 PreToolUse hook 的 permissionDecision=allow 置位：本次调用
	// 免审批直通。仅豁免 needApproval；guardPaths 强制审批（heldDecision）
	// 与 plan 只读门 denyMode 不豁免（safety 先于 hook，对齐官方）。
	allow bool
	// askApproved 由 permissionDecision=ask 且审批桥批准后置位：本次调用
	// 已走审批桥，mode 档位的 needApproval 不再二次审批。
	askApproved bool
	// ask 由 permissionDecision=ask 置位：mode 判定为 pass 时强制转审批
	//（bypassPermissions 档不强制——档位语义为全量直通）。
	ask bool
	// approval 是审批桥回调（tool executor 注入，nil = 无通道）：ask 决议经
	// 它请求用户决议，失败/拒绝按 ErrToolUseDenied 拒绝本次调用。
	approval func(toolName string, params map[string]any) (bool, error)
	// additionalContext 收集 PostToolUse hook 的 additionalContext（票 01
	// 三缺之三），落为 tool result 末尾的 system-reminder。
	additionalContext []string
}

type hookCarrierKeyType struct{}

func withHookCarrier(ctx context.Context, c *hookRunCarrier) context.Context {
	return context.WithValue(ctx, hookCarrierKeyType{}, c)
}

func hookCarrierFromContext(ctx context.Context) *hookRunCarrier {
	c, _ := ctx.Value(hookCarrierKeyType{}).(*hookRunCarrier)
	return c
}
