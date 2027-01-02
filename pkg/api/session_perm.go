package api

import (
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/lzq70112/agentsdk-go/pkg/shellmatch"
)

// allowRuleCanonicalKey 返回一条已编译 allow 规则的归一化键（票 04 #23）：
// tool + kind + 语义模式（shellmatch 归一化，Windows 下 Fold 折叠斜杠与
// 大小写；文件路径模式经 ToSlash/Clean/小写折叠）。raw 拼写不同但语义等价
// 的规则产出同一键，restrict 交集不再误剔。
func allowRuleCanonicalKey(r allowRule) string {
	key := r.tool + "|" + strconv.Itoa(int(r.kind))
	switch r.kind {
	case allowBare:
		// 裸工具名无模式段。
	case allowPrefix, allowExact, allowWildcard:
		key += "|" + shellmatch.Fold(shellmatch.Normalize(r.pattern.Raw()))
	case allowDomain:
		key += "|" + strings.ToLower(shellmatch.Normalize(allowSelectorTarget(r.raw)))
	case allowFilePath:
		key += "|" + strings.ToLower(filepath.ToSlash(filepath.Clean(r.filePath.pattern)))
		if r.filePath.negate {
			key += "|!"
		}
	case allowMCPParam:
		key += "|" + r.mcpParam + "|" + shellmatch.Fold(shellmatch.Normalize(r.mcpValue.Raw()))
	}
	return key
}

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

// 会话 allow 覆盖档位（残留收口票 06 / B-DEF-20）："" 并集（现状）、
// "restrict" 交集、"replace" 仅会话规则。
const (
	sessionAllowOverrideUnion    = ""
	sessionAllowOverrideRestrict = "restrict"
	sessionAllowOverrideReplace  = "replace"
)

// sessionAllowOverrideFor 解析会话 allow 覆盖档位：回调非 nil 时取其返回值
//（trim 后小写比较，防宿主误传大小写/空白）；未配置或返回非合法档位回落 ""
//（并集现状）并告警——收权是安全敏感动作，拼错档位名静默当成并集会制造虚假
// 收权，必须可观测。
func (t *runtimeToolExecutor) sessionAllowOverrideFor() string {
	if t.sessionAllowOverride == nil {
		return sessionAllowOverrideUnion
	}
	mode := strings.ToLower(strings.TrimSpace(t.sessionAllowOverride(t.sessionID)))
	switch mode {
	case sessionAllowOverrideUnion, sessionAllowOverrideRestrict, sessionAllowOverrideReplace:
		return mode
	default:
		runtimeLogger.warnf("session allow override %q for session %s is not one of \"\"/restrict/replace; falling back to union", mode, t.sessionID)
		return sessionAllowOverrideUnion
	}
}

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

// sessionAllowMemoState 是回合级 memo 载荷（含 sync.Once；executor 经指针
// 持有，规避结构体拷贝锁）。
type sessionAllowMemoState struct {
	once     sync.Once
	compiled []allowRule
	unenf    []string
}

// sessionAllowRulesFor 解析会话生效 allowRules：静态字段（New 期编译保留
// 兼容）在前、会话回调现编译在后；回调规则经 compileAllowRules 编译，
// unenforceable 交由调用方告警（与 agent.go New 期装配同口径）。票 06：
// settings.allow 的磁盘 re-loadable 面也在此回合期现读现编译（promote /
// 改 settings.json 即时生效），静态字段只承载内存态（SettingsOverrides/
// EmbedFS overlay）来源。
//
// 残留收口票 06 / GB-402：结果按回合 memo（executor 每 Run 重建，惰性首算
// 缓存）——同回合多次工具调用共享一次磁盘读 + 宿主回调 + 编译；promote/
// 删规则的「下一回合即生效」语义粒度本就是回合，零语义回退。B-DEF-20 覆盖
// 档位："" 并集；"restrict" 生效面 = 会话规则 ∩ 静态面（含磁盘面）；
// "replace" 生效面 = 仅会话规则（静态与磁盘面全部失效）。deny 面独立于本
// 函数评估（execute 先 matchDeny），任何档位都不影响 deny——allow 信号永不
// 收窄 deny。线程继承快照约束（restrict/replace 不得宽于 InheritedAllowRules
// 快照）由宿主在合成会话规则时保证，SDK 层不做快照语义。
// sessionAllowMemoInitMu 保护 sessionAllowRulesFor 的惰性初始化：并行工具
// 批次经 withoutHistory 克隆出的共享 executor 会被多 goroutine 并发调到此处
//（gap-fix 回归修复，预存 data race——克隆共享的是 memo 指针字段本身，字段
// 声明在 runtime_tool_executor.go 票外域，锁只能落本文件）。锁只覆盖 nil
// 检查 + 建状态两行；once.Do 自带 happens-before，compiled/unenf 后续读写
// 无需持锁。包级锁仅串行化微小的初始化检查，无热点。
var sessionAllowMemoInitMu sync.Mutex

func (t *runtimeToolExecutor) sessionAllowRulesFor() (compiled []allowRule, unenforceable []string) {
	sessionAllowMemoInitMu.Lock()
	if t.sessionAllowMemo == nil {
		t.sessionAllowMemo = &sessionAllowMemoState{}
	}
	memo := t.sessionAllowMemo
	sessionAllowMemoInitMu.Unlock()
	memo.once.Do(func() {
		memo.compiled, memo.unenf = t.computeSessionAllowRules()
	})
	return memo.compiled, memo.unenf
}

// computeSessionAllowRules 是回合首次解析的现算路径（memo 载荷）。
func (t *runtimeToolExecutor) computeSessionAllowRules() (compiled []allowRule, unenforceable []string) {
	compiled = t.allowRules
	var reloadFn func() ([]allowRule, []string)
	if t.settingsAllowReloadFn != nil {
		reloadFn = t.settingsAllowReloadFn
	} else if t.settingsAllowReload != nil {
		reloadFn = t.settingsAllowReload.currentAllowRules
	}
	if reloadFn != nil {
		diskCompiled, diskUnenf := reloadFn()
		compiled = append(compiled, diskCompiled...)
		unenforceable = append(unenforceable, diskUnenf...)
	}
	var sessionCompiled []allowRule
	if t.sessionAllowRulesFn != nil {
		rules := t.sessionAllowRulesFn(t.sessionID)
		if len(rules) > 0 {
			var sessionUnenf []string
			sessionCompiled, sessionUnenf = compileAllowRules(rules)
			unenforceable = append(unenforceable, sessionUnenf...)
		}
	}
	switch t.sessionAllowOverrideFor() {
	case sessionAllowOverrideReplace:
		// 仅会话规则；静态与磁盘面全部失效。
		return sessionCompiled, unenforceable
	case sessionAllowOverrideRestrict:
		// 会话规则 ∩ 静态面（含磁盘面）：以会话规则为基，剔除静态面没有的；
		// 无会话回调时交集为空集（全转审批）——restrict 的收权语义。
		// 票 04 #23：交集键用编译产物的归一化形式（canonical key）而非 raw
		// 字符串——书写不同但语义等价的规则（空白差异、大小写、~ 展开等）
		// 不再被误剔出收权面。归一化键来自编译面已有的结构化字段（工具 +
		// kind + shellmatch.Compile/Fold 归一后的模式），与匹配层同一口径。
		if t.sessionAllowRulesFn == nil {
			return nil, unenforceable
		}
		static := make(map[string]struct{}, len(compiled))
		for _, r := range compiled {
			static[allowRuleCanonicalKey(r)] = struct{}{}
		}
		inter := make([]allowRule, 0, len(sessionCompiled))
		for _, r := range sessionCompiled {
			if _, ok := static[allowRuleCanonicalKey(r)]; ok {
				inter = append(inter, r)
			}
		}
		return inter, unenforceable
	default:
		// "" 并集（现状语义）。
		return append(compiled, sessionCompiled...), unenforceable
	}
}
