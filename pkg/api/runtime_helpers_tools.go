package api

import (
	"strings"

	"github.com/lzq70112/agentsdk-go/pkg/model"
)

// EnabledBuiltinToolKeys returns the built-in registration keys selected by
// Options.EnabledBuiltinTools for the effective entrypoint.
func EnabledBuiltinToolKeys(opts Options) []string {
	resolved := opts.withDefaults()
	entry := effectiveEntryPoint(resolved)
	return filterBuiltinNames(resolved.EnabledBuiltinTools, builtinOrder(entry))
}

// AvailableTools returns model-facing tool definitions from the runtime registry.
func (rt *Runtime) AvailableTools() []model.ToolDefinition {
	if rt == nil {
		return nil
	}
	return availableToolsForSession(rt.registry, nil, rt.deferred, "")
}

// AvailableToolsForWhitelist returns model-facing tool definitions constrained by whitelist.
func (rt *Runtime) AvailableToolsForWhitelist(toolWhitelist []string) []model.ToolDefinition {
	if rt == nil {
		return nil
	}
	return availableToolsForSession(rt.registry, toLowerSet(toolWhitelist), rt.deferred, "")
}

func (rt *Runtime) systemPromptForSession(sessionID string, whitelist map[string]struct{}) string {
	if rt == nil {
		return ""
	}
	rt.mu.RLock()
	base := rt.opts.SystemPrompt
	extraFn := rt.opts.SessionSystemPromptExtra
	rt.mu.RUnlock()
	// 会话环境附加段每调用现读：宿主回调可随会话状态（workdir 重绑/临时
	// 目录重配）动态返回，无需重建 Runtime。附加段插在基础段之后、延迟
	// 工具段之前——环境上下文先于工具清单。
	if extraFn != nil && strings.TrimSpace(sessionID) != "" {
		if extra := strings.TrimSpace(extraFn(sessionID)); extra != "" {
			if base == "" {
				base = extra
			} else {
				base += "\n\n" + extra
			}
		}
	}
	if rt.deferred == nil {
		return base
	}
	section := deferredToolSection(rt.deferred.inactiveNames(sessionID, whitelist))
	if section == "" {
		return base
	}
	if base == "" {
		return section
	}
	return base + "\n\n" + section
}
