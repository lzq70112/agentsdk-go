package api

import "strings"

// 审批档位票 03 前置（SDK 侧）：会话权限档位与 allowRules 的按会话解析回调。
// 宿主（im-robot）单 runtime 承载多会话，静态 permissionMode /
// SessionAllowRules 无法表达「会话 meta 各自不同」；两个回调让宿主按
// sessionID 现解析注入（sub-* 子会话 ID 原样透传，宿主负责回退解析父策略）。

// SessionPermModeResolver 按会话返回权限档位（官方四档枚举 camelCase
// 字面值）：nil 函数或返回空串 = 该会话未配置（回落静态 permissionMode）。
type SessionPermModeResolver func(sessionID string) string

// SessionAllowRulesResolver 按会话返回 allowRules 清单（语法与
// settings.Permissions.Allow 同构）：nil 函数或返回 nil = 该会话未配置。
type SessionAllowRulesResolver func(sessionID string) []string

// sessionPermModeFor 解析会话生效权限档位：会话回调非空串优先，回落静态
// permissionMode。trim 会话值防宿主误传空白（trim 后空即回落）。
func (t *runtimeToolExecutor) sessionPermModeFor() string {
	if t.sessionPermMode != nil {
		if mode := strings.TrimSpace(t.sessionPermMode(t.sessionID)); mode != "" {
			return mode
		}
	}
	return t.permMode
}

// sessionAllowRulesFor 解析会话生效 allowRules：静态字段（New 期编译保留
// 兼容）在前、会话回调现编译在后；回调规则经 compileAllowRules 编译，
// unenforceable 交由调用方告警（与 agent.go New 期装配同口径）。票 06：
// settings.allow 的磁盘 re-loadable 面也在此回合期现读现编译（promote /
// 改 settings.json 即时生效），静态字段只承载内存态（SettingsOverrides/
// EmbedFS overlay）来源。
func (t *runtimeToolExecutor) sessionAllowRulesFor() (compiled []allowRule, unenforceable []string) {
	compiled = t.allowRules
	if t.settingsAllowReload != nil {
		diskCompiled, diskUnenf := t.settingsAllowReload.currentAllowRules()
		compiled = append(compiled, diskCompiled...)
		unenforceable = append(unenforceable, diskUnenf...)
	}
	if t.sessionAllowRulesFn == nil {
		return compiled, unenforceable
	}
	rules := t.sessionAllowRulesFn(t.sessionID)
	if len(rules) == 0 {
		return compiled, unenforceable
	}
	sessionCompiled, unenf := compileAllowRules(rules)
	return append(compiled, sessionCompiled...), append(unenforceable, unenf...)
}
