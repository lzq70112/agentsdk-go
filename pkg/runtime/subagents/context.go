package subagents

import (
	"context"
	"maps"
	"slices"
	"strings"
)

type contextKey struct{}

// Context stores execution metadata for an individual subagent run.
type Context struct {
	SessionID     string
	Metadata      map[string]any
	ToolWhitelist []string
	Model         string
	// IgnorePermissionMode 标记该 subagent 以 ignore 权限模式加载
	//（票 T28/#77）：(loader 识别 permissionMode=ignore 置位) 派发层消费——
	// ignore 型 agent 只登记不派发（不进入自动匹配与显式派发）。
	IgnorePermissionMode bool
}

// Clone produces a deep copy to maintain isolation between runs.
func (c Context) Clone() Context {
	cloned := Context{SessionID: c.SessionID, Model: c.Model, IgnorePermissionMode: c.IgnorePermissionMode}
	if len(c.Metadata) > 0 {
		cloned.Metadata = maps.Clone(c.Metadata)
	}
	if len(c.ToolWhitelist) > 0 {
		cloned.ToolWhitelist = append([]string(nil), c.ToolWhitelist...)
	} else if c.ToolWhitelist != nil {
		cloned.ToolWhitelist = []string{}
	}
	return cloned
}

// WithMetadata merges metadata into the context.
func (c Context) WithMetadata(meta map[string]any) Context {
	if len(meta) == 0 {
		return c
	}
	if c.Metadata == nil {
		c.Metadata = map[string]any{}
	}
	for k, v := range meta {
		c.Metadata[k] = v
	}
	return c
}

// WithSession sets the session identifier when provided.
func (c Context) WithSession(id string) Context {
	id = strings.TrimSpace(id)
	if id == "" {
		return c
	}
	c.SessionID = id
	return c
}

// RestrictTools narrows the tool whitelist to the provided names.
// 三态语义（票 T28/#92，文档化既有行为）：
//   - 不定参为 nil（如 RestrictTools()）：视为未配置调用，保持原样——
//     未配置 = 不限制（Allows 对 nil 白名单全放行）；
//   - 显式空清单：与现有清单无交集，结果落在「显式空 = 全禁」一侧，
//     绝不退回 nil；
//   - 非空清单：按白名单交集收窄。
func (c Context) RestrictTools(tools ...string) Context {
	cleaned := normalizeTools(tools)
	if tools == nil {
		return c
	}
	if len(c.ToolWhitelist) == 0 && c.ToolWhitelist != nil {
		c.ToolWhitelist = []string{}
		return c
	}
	if len(c.ToolWhitelist) == 0 {
		c.ToolWhitelist = cleaned
		return c
	}
	base := toToolSet(c.ToolWhitelist)
	restricted := make([]string, 0, len(cleaned))
	for _, tool := range cleaned {
		if _, ok := base[tool]; ok {
			restricted = append(restricted, tool)
		}
	}
	c.ToolWhitelist = restricted
	return c
}

// Allows reports whether the tool may be used under this context. A nil
// (unconfigured) whitelist implies full access for legacy agents; an
// explicit empty whitelist denies all tools, consistent with the main
// evaluation surface's non-nil empty map semantics.
func (c Context) Allows(tool string) bool {
	if c.ToolWhitelist == nil {
		return true
	}
	if len(c.ToolWhitelist) == 0 {
		return false
	}
	_, ok := toToolSet(c.ToolWhitelist)[normalizeTool(tool)]
	return ok
}

// ToolList returns the current whitelist (sorted, deduplicated) for inspection.
func (c Context) ToolList() []string {
	if len(c.ToolWhitelist) == 0 {
		return nil
	}
	list := normalizeTools(c.ToolWhitelist)
	list = slices.Compact(list)
	slices.Sort(list)
	return list
}

// WithContext stores the runtime Context inside ctx for downstream consumers.
func WithContext(ctx context.Context, subCtx Context) context.Context {
	return context.WithValue(ctx, contextKey{}, subCtx.Clone())
}

// FromContext retrieves a Context previously injected with WithContext.
func FromContext(ctx context.Context) (Context, bool) {
	if ctx == nil {
		return Context{}, false
	}
	if value, ok := ctx.Value(contextKey{}).(Context); ok {
		return value.Clone(), true
	}
	return Context{}, false
}

func normalizeTools(tools []string) []string {
	result := make([]string, 0, len(tools))
	seen := map[string]struct{}{}
	for _, tool := range tools {
		norm := normalizeTool(tool)
		if norm == "" {
			continue
		}
		if _, ok := seen[norm]; ok {
			continue
		}
		seen[norm] = struct{}{}
		result = append(result, norm)
	}
	slices.Sort(result)
	return result
}

func normalizeTool(tool string) string {
	return strings.ToLower(strings.TrimSpace(tool))
}

func toToolSet(tools []string) map[string]struct{} {
	set := make(map[string]struct{}, len(tools))
	for _, tool := range tools {
		norm := normalizeTool(tool)
		if norm == "" {
			continue
		}
		set[norm] = struct{}{}
	}
	return set
}
