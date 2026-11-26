// Package shellmatch 提供 shell 命令字符串的段级解析与匹配原语，供
// permissions.deny（拒名单）与 bash 命令白名单（allow 名单）共用。
//
// 匹配发生在"命令文本"层：命令在物化为临时脚本交给 bash 之前先过这里，
// 因此 shell 展开（变量间接、命令替换、进程替换）发生在匹配之后——凡是
// 依赖展开才能确定实际执行体的形态，本包只提供检测（HasIndirectExecution），
// 由调用方决定拒绝策略。字符串层匹配无法覆盖执行期展开，这是机制边界；
// OS 级边界需由沙箱/容器承担。
package shellmatch

import (
	"regexp"
	"strings"
)

// SplitSegments 按顶层（引号外）的 && || ; | & |& 与换行切分命令。
// 引号内的分隔符不算（ssh host "cd /x && restart" 是一条 ssh 命令）。
// 换行在 bash 语义里就是命令分隔符——多行脚本若压平成单段，前缀匹配会
// 把第二行的任意命令一并放行（"dws status\nrm -rf x"），必须切段。
// 切出的段保留原样（含引号），未做归一化。
func SplitSegments(cmd string) []string {
	var (
		segs    []string
		cur     strings.Builder
		quote   byte
		escaped bool
	)
	flush := func() {
		if strings.TrimSpace(cur.String()) != "" {
			segs = append(segs, cur.String())
		}
		cur.Reset()
	}
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		switch {
		case escaped:
			cur.WriteByte(c)
			escaped = false
		case quote == '"' && c == '\\':
			cur.WriteByte(c)
			escaped = true
		case quote != 0:
			if c == quote {
				quote = 0
			}
			cur.WriteByte(c)
		case c == '\'' || c == '"':
			quote = c
			cur.WriteByte(c)
		case c == '\\':
			cur.WriteByte(c)
			escaped = true
		case c == '\n' || c == '\r':
			flush()
		case c == ';':
			flush()
		case c == '&':
			if i+1 < len(cmd) && cmd[i+1] == '&' {
				i++
			}
			flush()
		case c == '|':
			if i+1 < len(cmd) && (cmd[i+1] == '|' || cmd[i+1] == '&') {
				i++
			}
			flush()
		default:
			cur.WriteByte(c)
		}
	}
	flush()
	return segs
}

// envPrefixRe 匹配段首的环境变量赋值（VAR=value 形态，值支持裸 token 与引号形式）。
// 原生 ssh 调用常写成 `MSYS_NO_PATHCONV=1 ssh ...`，不剥前缀就拦不住。
var envPrefixRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=(?:"[^"]*"|'[^']*'|\S+)\s+`)

// exportPrefixRe 匹配段首的 export 命令（export VAR=value / export VAR）。
// export 是 shell 内建，技能文档用它设置凭据变量（export PLUMELOG_SERVER=...），
// 不剥前缀则赋值段无法归位到后续目标命令上。
var exportPrefixRe = regexp.MustCompile(`^export\s+`)

// StripEnvPrefixes 剥掉段首连续的环境变量赋值（VAR=value）与 export 前缀，
// 返回余下的实际命令部分。循环剥离覆盖 `cd /x && VAR=1 export A=2 ssh ...`
// 的叠加形态——不先去掉会令 ^ 锚定的赋值匹配失败，目标命令逃逸。
func StripEnvPrefixes(seg string) string {
	for {
		seg = strings.TrimLeft(seg, " \t")
		if loc := exportPrefixRe.FindStringIndex(seg); loc != nil {
			seg = seg[loc[1]:]
			continue
		}
		loc := envPrefixRe.FindStringIndex(seg)
		if loc == nil {
			return seg
		}
		seg = seg[loc[1]:]
	}
}

// Normalize 把命令文本归一化为单空格分隔（Windows/Unix 混排的空白差异抹平）。
func Normalize(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// indirectRe 检测引号外的命令替换/进程替换语法：$(...)、`...`、<(...)。
// 这些形态在字符串层匹配时伪装成合法前缀，执行期由 bash 展开成任意命令——
// allow/deny 语义下都应整条拒绝（合法技能调用不需要它们）。
var indirectRe = regexp.MustCompile(`\$\(|` + "`" + `|<\(`)

// HasIndirectExecution 报告命令文本中是否存在引号外的命令替换/进程替换。
// 引号内的 $() 不算（作为字面参数传给目标命令，如 --query "$(cat f.txt)"
// 的展开结果仍是参数而非新命令——但 cat 本身已在首段受名单约束）。
func HasIndirectExecution(cmd string) bool {
	var (
		quote   byte
		escaped bool
	)
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		switch {
		case escaped:
			escaped = false
		case quote == '"' && c == '\\':
			escaped = true
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		default:
			if c == '$' && i+1 < len(cmd) && cmd[i+1] == '(' {
				return true
			}
			if c == '`' {
				return true
			}
			if c == '<' && i+1 < len(cmd) && cmd[i+1] == '(' {
				return true
			}
		}
	}
	return false
}

// hasIndirectInSegment 报告单段内是否存在引号外的间接执行语法。
func hasIndirectInSegment(seg string) bool {
	return HasIndirectExecution(seg)
}
