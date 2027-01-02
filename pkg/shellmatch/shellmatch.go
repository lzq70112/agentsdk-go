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
// 引号外词首的 # 按注释丢弃（含注释内容中的分隔符）——技能教法常带行内注释
// （"validate.py out.docx # XSD checks; ..."），注释里的分号若参与切分会
// 切出无法命中名单的垃圾段；注释对执行层无贡献，剥离不改变判权面。
// 票 32 / GAP #85：未闭合的 $(（ / 反引号内的分隔符不切分——`echo $(a && b)`
// 若在 && 处切段会产生残段（"echo $(a" 与 " b)"），残段在 deny 侧剥尾括号后
// 可能失配漏拒；$() 整体是一条命令替换，其内容作为「引号内」同等对待，切分
// 保持整段完整，判权交由 HasIndirectExecution / MatchSegment 的间接执行检查。
// 切出的段保留原样（含引号），未做归一化。
func SplitSegments(cmd string) []string {
	var (
		segs    []string
		cur     strings.Builder
		quote   byte
		escaped bool
		// 票 32 / GAP #85：$() 命令替换括号深度与反引号包裹——非零时不切分。
		// 反引号内不追踪嵌套（bash 的 ` 嵌套需转义，罕见形态从严整体不切）。
		parenDepth int
		backtick   bool
	)
	atWordStart := func() bool {
		s := cur.String()
		return s == "" || strings.HasSuffix(s, " ") || strings.HasSuffix(s, "\t")
	}
	flush := func() {
		if strings.TrimSpace(cur.String()) != "" {
			segs = append(segs, cur.String())
		}
		cur.Reset()
	}
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		// 票 32 / GAP #85：反引号内一切字符原样入段（含其中的 && ; | 等），
		// 直到闭合反引号。
		if backtick {
			if c == '`' {
				backtick = false
			}
			cur.WriteByte(c)
			continue
		}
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
		case c == '`':
			// 票 32 / GAP #85：命令替换起点（非引号内、非转义）。
			backtick = true
			cur.WriteByte(c)
		case c == '$' && i+1 < len(cmd) && cmd[i+1] == '(':
			parenDepth = 1
			cur.WriteString("$(")
			i++
		case parenDepth > 0:
			switch c {
			case '(':
				parenDepth++
			case ')':
				parenDepth--
			}
			cur.WriteByte(c)
		case c == '\'' || c == '"':
			quote = c
			cur.WriteByte(c)
		case c == '\\':
			cur.WriteByte(c)
			escaped = true
		case c == '#' && atWordStart():
			// 引号外词首注释：命令本体先落段，注释内容（含其中的分隔符）丢弃。
			flush()
			for i+1 < len(cmd) && cmd[i+1] != '\n' && cmd[i+1] != '\r' {
				i++
			}
		case c == '\n' || c == '\r':
			flush()
		case c == ';':
			flush()
		case c == '&':
			// fd 复制/关闭（[n]>&m、[n]>&-）与 bash 双流重定向（&>file、&>>file）
			// 里的 & 是重定向语法的一部分，不是命令分隔符——切开会把 "2>&1"
			// 劈成尾部悬空的 "2>" 与孤段 "1"：段级检测看不到 &1 无法辨认目标，
			// allow 语义下孤段 "1" 恒不命中任何模式，名单判权整体失真。
			if (i > 0 && cmd[i-1] == '>') || (i+1 < len(cmd) && cmd[i+1] == '>') {
				cur.WriteByte(c)
			} else {
				if i+1 < len(cmd) && cmd[i+1] == '&' {
					i++
				}
				flush()
			}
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

// bareAssignmentRe 匹配整段就是一个环境变量赋值（VAR=value，无尾随命令）——
// `export FOO=x` 剥掉 export 后落到这个形态。技能文档常把 export 赋值单独成行，
// 它不是可执行入口，allow 语义下应跳过（与剥前缀后的空段同等待遇）。
var bareAssignmentRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=(?:"[^"]*"|'[^']*'|\S*)$`)

// subshellRe 匹配段首的子 shell 包裹（( ... ) 形态）。SplitSegments 在
// && 处切段，`(cd x && ...)` 的首段会带着左括号，令前缀匹配失锚；
// 子 shell 内容由括号内的段各自承担约束，剥掉包裹不改变判权面。
var subshellRe = regexp.MustCompile(`^\(`)

// StripEnvPrefixes 剥掉段首连续的环境变量赋值（VAR=value）、export 前缀与
// 子 shell 左括号，返回余下的实际命令部分。循环剥离覆盖
// `cd /x && VAR=1 export A=2 ssh ...` 的叠加形态——不先去掉会令 ^ 锚定的
// 赋值匹配失败，目标命令逃逸。
func StripEnvPrefixes(seg string) string {
	for {
		seg = strings.TrimLeft(seg, " \t")
		if loc := exportPrefixRe.FindStringIndex(seg); loc != nil {
			seg = seg[loc[1]:]
			continue
		}
		if loc := subshellRe.FindStringIndex(seg); loc != nil {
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

// IsBareAssignment 报告剥离后是否只剩一个变量赋值（VAR=value / export VAR=value）。
// allow 语义下该段跳过不参与匹配（不是可执行入口）；deny 语义下无需特判
// （赋值段本就不该命中任何 deny 模式）。
func IsBareAssignment(seg string) bool {
	return bareAssignmentRe.MatchString(strings.TrimSpace(StripEnvPrefixes(seg)))
}

// Normalize 把命令文本归一化为单空格分隔（Windows/Unix 混排的空白差异抹平）。
func Normalize(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// indirectRe 检测引号外的命令替换/进程替换语法：$(...)、`...`、<(...)。
// 这些形态在字符串层匹配时伪装成合法前缀，执行期由 bash 展开成任意命令——
// allow/deny 语义下都应整条拒绝（合法技能调用不需要它们）。
var indirectRe = regexp.MustCompile(`\$\(|` + "`" + `|<\(`)

// HasIndirectExecution 报告命令文本中是否存在依赖 shell 展开或改变数据流向、
// 因而字符串层无法可靠判权的语法：
//   - 引号外的命令替换/进程替换：$(...)、`...`、<(...)——执行体到 bash 展开
//     后才确定，放行等于放走任意命令；
//   - 引号内的命令替换 $(...)、`...` 与 ${VAR} 形态——展开结果虽是"参数"，
//     但参数内容完全可控（--out "$(cat .env)" 可借名单内命令把整份凭据文件
//     送进输出流），合法技能教法不需要内嵌替换，宁可多拒；双引号内的简单
//     $VAR 展开放行（值受宿主 env_allowlist 约束，技能引号参数可正常通过）。
//     票 32 / GAP #87 机制边界声明：引号内 $VAR 的值是**执行期** shell 展开，
//     本匹配层不做执行期变量求值，展开结果（含路径穿越等恶意值）不受名单
//     判权控制——放行依据是值面受宿主 env_allowlist 约束这一宿主侧边界；
//     该边界失效（宿主未配置 env_allowlist 或放行了含路径分隔符的变量）时，
//     引号内 $VAR 等价于任意参数注入，属已知机制边界而非已闭合防线，OS 级
//     边界需由沙箱/容器兜底。
//   - 引号外的 $VAR 间接调用（$CMDB_QUERY）与 ${VAR}——匹配层不做执行期
//     变量展开，依赖它的命令无法可靠判权；
//   - 引号外的重定向：目标为真实文件路径时变更数据流向（dws x > C:\evil
//     把输出写向任意路径），名单内命令的教法不携带；目标为 fd（2>&1、>&-）
//     或黑洞 /dev/null 时放行——输出不落可读路径，且是运维命令连用刚需；
//   - 引号外的输入重定向 < 恒拒（文件内容喂进命令 stdin，流向同样变更）。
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
			// 引号外输入重定向 <：文件内容喂进命令 stdin，数据流向变更。
			if c == '<' {
				return true
			}
			// 引号外输出重定向 > >>：数据落点由目标决定——fd 复制/关闭
			// （2>&1、>&2、>&-）与黑洞 /dev/null 不改落点，放行（2>&1 是
			// 运维连用刚需，deny/allow 名单都常携带）；目标为真实文件路径
			// 的照拒（dws x > C:\evil 借名单内命令把输出写向任意路径）。
			if c == '>' && !redirectTargetDrains(cmd, i) {
				return true
			}
			if c == '$' && i+1 < len(cmd) {
				switch {
				case cmd[i+1] == '(' || cmd[i+1] == '{':
					return true
				case isVarNameChar(cmd[i+1]):
					return true
				}
			}
			if c == '`' {
				return true
			}
		}
	}
	// 第二遍：引号内的命令替换/复杂展开（简单 $VAR 不算）。
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		if c == '$' && i+1 < len(cmd) && (cmd[i+1] == '(' || cmd[i+1] == '{') {
			return true
		}
		if c == '`' {
			return true
		}
	}
	return false
}

func isVarNameChar(c byte) bool {
	return c == '_' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// redirectTargetDrains 报告 cmd 中 gt 处（cmd[gt] == '>'）的输出重定向目标
// 是否"排走即终"：fd 复制/关闭（>&1、>&2、>&-，目标仍是文件描述符）或黑洞
// /dev/null——输出不落任何可读路径，名单命令携带这类重定向不扩大数据面。
// 畸形目标（>&1x、>&file、>/dev/nullfoo）与真实文件路径一律 false（拒）。
func redirectTargetDrains(cmd string, gt int) bool {
	j := gt + 1
	for j < len(cmd) && cmd[j] == '>' { // >> 与 > 同判定
		j++
	}
	for j < len(cmd) && (cmd[j] == ' ' || cmd[j] == '\t') {
		j++
	}
	// fd 目标终结字符集：段尾/空白/顶层分隔符（HasIndirectExecution 也会被
	// MatchCommandAll 以整条复合命令调用，2>&1 后可能直接跟 | 或 &&）。
	fdFollow := func(k int) bool {
		return k >= len(cmd) || strings.ContainsRune(" \t\n\r|;&", rune(cmd[k]))
	}
	if j < len(cmd) && cmd[j] == '&' {
		k := j + 1
		if k < len(cmd) && cmd[k] == '-' {
			return fdFollow(k + 1)
		}
		if k < len(cmd) && cmd[k] >= '0' && cmd[k] <= '9' {
			for k < len(cmd) && cmd[k] >= '0' && cmd[k] <= '9' {
				k++
			}
			return fdFollow(k)
		}
		return false // >&file / >&f 等非 fd 目标
	}
	const sink = "/dev/null" // bash 路径大小写敏感，只认小写
	if strings.HasPrefix(cmd[j:], sink) {
		return fdFollow(j + len(sink))
	}
	return false
}

// hasIndirectInSegment 报告单段内是否存在引号外的间接执行语法。
func hasIndirectInSegment(seg string) bool {
	return HasIndirectExecution(seg)
}
