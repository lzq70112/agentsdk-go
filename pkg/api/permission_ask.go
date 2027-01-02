package api

// 票 05（gap-fix #13）：permissions.ask 三态接入。官方三态 allow/ask/deny 中
// ask 缺消费：settings.Permissions.Ask 字段与 validator 语法校验已在
//（settings_types.go / validator.go），pkg/api 全域无消费，用户配置静默不
// 生效。本文件承载 ask 规则面的编译、匹配与生效面解析（优先级 deny > ask >
// allow：deny 在 execute 前段先行短路，ask 命中即转审批且不再走 allow 直通）。
//
// 消费接线（已落地，经协调者批准扩票面）：runtime_tool_executor.go execute()
// 在 matchAllow 评估之后、guardPaths 评估之前调用 askRulesFor + matchAsk——
// 命中即置 heldDecision=needApproval 并清 allowHit（ask 命中即停，不再走
// allow 免审批直通），走既有审批桥（requestApproval），无桥按既有 mode_hold
// 语义拒绝。deny 已在前段先行短路——优先级 deny > ask > allow 天然成立；
// guardPaths 仍可把 heldDecision 顶为更严（safety 先于 ask，与先于 allow 同口径）。

// compileAskRules 编译 permissions.ask 规则，语法与 allow 同构（裸工具名 /
// bash+webfetch+文件路径 selector / mcp__ 参数级）：匹配语义同为「命中即触发
// 对应处置」，差别仅在处置——allow 命中=免审批直通，ask 命中=转审批。
func compileAskRules(rules []string) ([]allowRule, []string) {
	return compileAllowRules(rules)
}

// matchAsk 返回命中的 ask 规则原文。匹配引擎复用 allow（同一语法面、同一
// 缺省路径从严口径——票 04 #15 对齐结果），消费点据此置 needApproval。
func matchAsk(rules []allowRule, toolName string, params map[string]any, workdir string) (string, bool) {
	return matchAllow(rules, toolName, params, workdir)
}

// askRulesFor 解析生效的 ask 规则面：经 settingsAllowReloader 现读磁盘
// settings（与 allow 面票 06 的回合期现读同源同覆盖顺序——显式 SettingsPath
// 覆盖 loader 分层结果）。无 reloader（纯内存配置调用方）返回空面，零行为
// 变化。加载失败按空清单从严处理（与 currentAllowRules 同口径：只告警不兜底
// 旧快照，stale 审批豁免比漏审批更危险）。
//
// 已知口径缺口（票内注明）：ask 面仅消费 re-loadable 磁盘源（settings.json /
// SettingsPath 文件）；SettingsOverrides 与 EmbedFS 内嵌层的 Permissions.Ask
// 不经此路径——deny/allow 的静态面来自 agent.go New 期编译进 Options 内部
// 字段，ask 未接入该编译链（接线点在票外文件）。附带局限：无回合级 memo
//（allow 面的 sessionAllowMemo 字段在本票文件域外），每次调用现读一次磁盘
// settings（小 JSON，本地盘，可接受）。
func (t *runtimeToolExecutor) askRulesFor() (compiled []allowRule, unenforceable []string) {
	r := t.settingsAllowReload
	if r == nil {
		return nil, nil
	}
	var ask []string
	if r.loader != nil {
		settings, err := r.loader.Load()
		if err != nil {
			runtimeLogger.warnf("permissions.ask turn reload failed: %v (falling back to no ask rules)", err)
			return nil, nil
		}
		if settings != nil && settings.Permissions != nil {
			ask = settings.Permissions.Ask
		}
	}
	if r.settingsPath != "" {
		overlay, err := loadSettingsFile(r.settingsPath)
		if err != nil {
			runtimeLogger.warnf("permissions.ask turn reload failed for settings path %s: %v", r.settingsPath, err)
			return nil, nil
		}
		if overlay != nil && overlay.Permissions != nil {
			ask = overlay.Permissions.Ask
		}
	}
	if len(ask) == 0 {
		return nil, nil
	}
	compiled, unenforceable = compileAskRules(ask)
	for _, rule := range unenforceable {
		runtimeLogger.warnf("permissions.ask rule %q is not enforced: only bare tool names and Bash/WebFetch/file-path selectors take effect", rule)
	}
	return compiled, unenforceable
}
