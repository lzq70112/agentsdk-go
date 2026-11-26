package api

import (
	"strings"

	"github.com/lzq70112/agentsdk-go/pkg/shellmatch"
)

// denyKind 枚举 permissions.deny 规则的四种形态。
type denyKind int

const (
	denyBare     denyKind = iota // "Bash"：整个工具拒绝
	denyPrefix                   // "Bash(ssh:*)"：命令前缀匹配
	denyExact                    // "Bash(docker ps)"：整条命令精确匹配（空白归一化后）
	denyWildcard                 // "Bash(docker * ps)"：* 为通配段
)

// denyRule 是一条已编译的 deny 规则。selector 规则只对 bash 工具生效
// （匹配 params["command"]），其余工具仅支持裸工具名规则。
// 段切分/前缀剥离/通配编译等 shell 语义委托给 pkg/shellmatch（与 bash
// 命令白名单共用同一实现，避免两套匹配器语义漂移）。
type denyRule struct {
	raw     string
	tool    string // canonical（小写）工具名
	kind    denyKind
	pattern shellmatch.Pattern
}

// compileDenyRules 把 deny 规则字符串编译为可匹配形式，返回无法执行的规则
// 清单（非 bash 工具的 selector 规则，以及语法畸形项）供调用方告警——静默
// 忽略会制造"已配置=已防护"的假象。
func compileDenyRules(rules []string) (compiled []denyRule, unenforceable []string) {
	for _, raw := range rules {
		rule := strings.TrimSpace(raw)
		if rule == "" {
			continue
		}
		open := strings.IndexRune(rule, '(')
		if open < 0 {
			compiled = append(compiled, denyRule{raw: rule, tool: canonicalToolName(rule), kind: denyBare})
			continue
		}
		if !strings.HasSuffix(rule, ")") || strings.Count(rule, "(") != 1 || strings.Count(rule, ")") != 1 {
			unenforceable = append(unenforceable, rule)
			continue
		}
		tool := canonicalToolName(rule[:open])
		target := strings.TrimSpace(rule[open+1 : len(rule)-1])
		if tool == "" || target == "" {
			unenforceable = append(unenforceable, rule)
			continue
		}
		if tool != "bash" {
			unenforceable = append(unenforceable, rule)
			continue
		}
		compiled = append(compiled, denyRule{raw: rule, tool: tool, kind: denyKindFor(target), pattern: shellmatch.Compile(target)})
	}
	return compiled, unenforceable
}

func denyKindFor(target string) denyKind {
	switch {
	case strings.HasSuffix(target, ":*"):
		return denyPrefix
	case strings.ContainsRune(target, '*'):
		return denyWildcard
	default:
		return denyExact
	}
}

// matchDeny 返回命中的规则原文。命中即拒：deny 是安全边界，宁可多拒。
// deny 语义 = 任一段命中即整体拒绝（bashSegmentMatches）。
func matchDeny(rules []denyRule, toolName string, params map[string]any) (string, bool) {
	if len(rules) == 0 {
		return "", false
	}
	canon := canonicalToolName(toolName)
	if canon == "" {
		return "", false
	}
	for _, rule := range rules {
		if rule.tool != canon {
			continue
		}
		if rule.kind == denyBare {
			return rule.raw, true
		}
		// selector 规则只对 bash 生效；命令取不到时按不匹配处理。
		if canon != "bash" {
			continue
		}
		cmd, _ := params["command"].(string)
		if cmd == "" {
			continue
		}
		if bashSegmentMatches(cmd, rule) {
			return rule.raw, true
		}
	}
	return "", false
}

// bashSegmentMatches 把命令按顶层分隔符切段后逐段匹配，任一段命中即真。
// 复合命令（echo a && ssh b）的 deny 语义是"任一段命中就整体拒绝"。
// 段内含引号外的命令替换/进程替换时（$(..)/`..`/<(..)），该段恒视为命中——
// 真实执行体要到 bash 展开后才确定，deny 是安全边界，宁可多拒。
func bashSegmentMatches(cmd string, rule denyRule) bool {
	for _, seg := range shellmatch.SplitSegments(cmd) {
		if shellmatch.HasIndirectExecution(seg) {
			return true
		}
		if rule.pattern.MatchSegment(seg) {
			return true
		}
	}
	return false
}
