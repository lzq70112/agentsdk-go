package shellmatch

import (
	"regexp"
	"strings"
)

// MatchMode 决定一条模式对单段的匹配方式。
type MatchMode int

const (
	// ModeExact 归一化后整段相等。
	ModeExact MatchMode = iota
	// ModePrefix 整段等于模式，或以"模式+空格"开头。
	ModePrefix
	// ModeWildcard 模式中的 * 为跨词通配（编译为正则），整段匹配。
	ModeWildcard
)

// Pattern 是一条已编译的段匹配模式。
type Pattern struct {
	raw    string
	mode   MatchMode
	prefix string // ModePrefix
	exact  string // ModeExact
	re     *regexp.Regexp
}

// Compile 把一段模式文本编译为 Pattern。约定：
//   - 以 ":*" 结尾 → 前缀模式（"ssh:*" 匹配 ssh 开头的段）
//   - 含 "*"（非结尾）→ 通配模式（"Bash(docker * ps)"）
//   - 其余 → 精确模式
//
// 模式与段在匹配前统一过 Fold：Windows 下斜杠等价 + 大小写不敏感（模型输出
// E:\worker\... 与名单写的 .agents/skills/... 必须能对上），其他平台恒等。
func Compile(raw string) Pattern {
	target := strings.TrimSpace(raw)
	switch {
	case strings.HasSuffix(target, ":*"):
		return Pattern{raw: raw, mode: ModePrefix, prefix: Fold(strings.TrimSpace(strings.TrimSuffix(target, ":*")))}
	case strings.ContainsRune(target, '*'):
		// 尾通配（"npm test *"）官方语义为零或多个参数：Bash(npm test *) 应命中
		// 剥壳后的 "timeout 30 npm test" → "npm test"（票 01 Wrappers）。
		// 中间通配（"docker * ps"）保持跨词非空语义不变。
		if strings.HasSuffix(target, " *") {
			pattern := "^" + regexp.QuoteMeta(Fold(Normalize(strings.TrimSuffix(target, " *")))) + "( .*)?$"
			p := Pattern{raw: raw, mode: ModeWildcard}
			if re, err := regexp.Compile(pattern); err == nil {
				p.re = re
			}
			return p
		}
		pattern := "^" + regexp.QuoteMeta(Fold(Normalize(target))) + "$"
		pattern = strings.ReplaceAll(pattern, `\*`, ".*")
		p := Pattern{raw: raw, mode: ModeWildcard}
		if re, err := regexp.Compile(pattern); err == nil {
			p.re = re
		}
		return p
	default:
		return Pattern{raw: raw, mode: ModeExact, exact: Fold(Normalize(target))}
	}
}

// Raw 返回原始模式文本。
func (p Pattern) Raw() string { return p.raw }

// Enforceable 报告编译产物是否可执行（票 14 / GB-307）：畸形前缀（引号内
// 前缀 `Bash( "ssh" :*)` 经 TrimSpace 后仍带引号，与归一化段永不相等）或
// 正则编译失败（re=nil 的通配模式）的规则永不匹配任何段——静默失效会制造
// 「已配置=已防护」假象。调用方（deny/allow 编译面）对 Enforceable()==false
// 的规则归 unenforceable 告警。精确/前缀模式的 Enforceable 以 Fold 归一后
// 非空且不含引号为准。
func (p Pattern) Enforceable() bool {
	switch p.mode {
	case ModePrefix:
		return p.prefix != "" && !strings.ContainsAny(p.prefix, "'\"")
	case ModeExact:
		return p.exact != "" && !strings.ContainsAny(p.exact, "'\"")
	case ModeWildcard:
		return p.re != nil
	}
	return false
}

// StripPairedQuotes 去除文本内的成对引号（'...' / "..."），保留引号内内容。
// 票 09（GB-202）：deny 侧二遍匹配用——`e""val` 拆词后 bash 实际执行 eval，
// 带引号的段与模式失配即逃逸；剥成对引号后再匹配一次关闭该形态。未成对的
// 引号原样保留（匹配失败走兜底，不制造额外放行）。
func StripPairedQuotes(s string) string {
	if !strings.ContainsAny(s, "'\"") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\'' || c == '"' {
			if j := strings.IndexByte(s[i+1:], c); j >= 0 {
				b.WriteString(s[i+1 : i+1+j])
				i += j + 1
				continue
			}
		}
		b.WriteByte(c)
	}
	return b.String()
}

// UnescapeQuotes 还原引号外的 `\"` / `\'` 转义引号为字面引号。bash 语义下
// 引号外 `\"` 等价于引号分组，`sh \"-c\" foo` 与 `sh "-c" foo` 实参相同——
// 字段层按带反斜杠原样比对即漏检（票 10）。反斜杠只在其紧邻引号时移除，
// 其余反斜杠原样保留（不做完整 shell lexer，票面边界）。
func UnescapeQuotes(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) && (s[i+1] == '"' || s[i+1] == '\'') {
			b.WriteByte(s[i+1])
			i++
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// MatchSegment 报告单个命令段是否命中模式。段先剥环境前缀（VAR=x / export）
// 再折叠归一化；段内含依赖展开的语法（命令替换/间接变量/重定向）时恒不匹配
// ——该段的真实行为要到 bash 展开后才确定，字符串层放行等于放走任意命令。
func (p Pattern) MatchSegment(seg string) bool {
	if hasIndirectInSegment(seg) {
		return false
	}
	seg = Fold(Normalize(StripWrappers(StripEnvPrefixes(seg))))
	if seg == "" {
		return false
	}
	switch p.mode {
	case ModePrefix:
		if seg == p.prefix || strings.HasPrefix(seg, p.prefix+" ") {
			return true
		}
		// xargs 变体：`find . | xargs rm` 的实际命令是 rm。
		if seg == "xargs "+p.prefix || strings.HasPrefix(seg, "xargs "+p.prefix+" ") {
			return true
		}
	case ModeExact:
		if seg == p.exact {
			return true
		}
	case ModeWildcard:
		return p.re != nil && p.re.MatchString(seg)
	}
	return false
}

// MatchSegmentDeny 票 09（GB-202）deny 专用入口：先按 MatchSegment 原语义
// 匹配一次，失配再剥成对引号后匹配一遍——deny 语义下 `e""val` 拆词后 bash
// 实际执行 eval，仅一遍带引号匹配会被逃逸，剥引号命中即按命中处理（宁多拒）。
// 仅 deny 路径（permissions.deny）可调用：剥引号扩大命中面，allow 白名单
// （bash.go / session_sandbox.go 走 MatchSegment）不得改用本入口，allow
// 不命中只是多走一次审批，语义必须与基线等价。
func (p Pattern) MatchSegmentDeny(seg string) bool {
	if p.MatchSegment(seg) {
		return true
	}
	if hasIndirectInSegment(seg) {
		return false
	}
	unq := Fold(Normalize(StripPairedQuotes(StripWrappers(StripEnvPrefixes(seg)))))
	if unq == "" || unq == seg {
		return false
	}
	switch p.mode {
	case ModePrefix:
		if unq == p.prefix || strings.HasPrefix(unq, p.prefix+" ") {
			return true
		}
		return unq == "xargs "+p.prefix || strings.HasPrefix(unq, "xargs "+p.prefix+" ")
	case ModeExact:
		return unq == p.exact
	case ModeWildcard:
		return p.re != nil && p.re.MatchString(unq)
	}
	return false
}

// HasXargsRelay 报告命令是否含 xargs 中转段。`printf '%s ' curl | xargs URL`
// 的实际执行体（curl）不是任何段的命令词——它在参数位置，前缀/xargs 变体
// 匹配都够不着。deny 语义下凡出现 xargs 承接段即从严命中（GB-201，宁多拒）。
func HasXargsRelay(cmd string) bool {
	for _, seg := range SplitSegments(cmd) {
		if hasIndirectInSegment(seg) {
			continue
		}
		rest := Fold(Normalize(StripWrappers(StripEnvPrefixes(seg))))
		if rest == "xargs" || strings.HasPrefix(rest, "xargs ") {
			return true
		}
	}
	return false
}

// HasShellRelay 报告命令是否含 sh/bash -c 承接段（`sh -c "rm -rf x"`）：
// 承接脚本内容是不可判权的任意命令串，deny 语义下从严命中（宁多拒）。
// 无 -c 的裸 sh/bash（交互入口）不在此列。
// 票 10（residual-closeout）：段文本先还原转义引号与成对引号再取字段——
// bash 语义下引号外 `\"` 是字面引号、'-c'/"-c" 是分组语法，`sh \"-c\" "foo;
// relay"` 与 `sh -c "foo; relay"` 实参相同，带引号原样比对即逃逸段级检测。
func HasShellRelay(cmd string) bool {
	for _, seg := range SplitSegments(cmd) {
		if hasIndirectInSegment(seg) {
			continue
		}
		rest := Fold(Normalize(StripPairedQuotes(UnescapeQuotes(StripWrappers(StripEnvPrefixes(seg))))))
		fields := strings.Fields(rest)
		if len(fields) >= 2 && (fields[0] == "sh" || fields[0] == "bash") && fields[1] == "-c" {
			return true
		}
	}
	return false
}

// MatchCommandAll 报告整条命令是否所有段都命中模式（allow 语义：
// 任一段不命中即 false）。含依赖展开的语法时整体返回 false；
// 空命令（无任何非空段）返回 false——allow 名单不授权空执行。
func (p Pattern) MatchCommandAll(cmd string) bool {
	if HasIndirectExecution(cmd) {
		return false
	}
	matched := false
	for _, seg := range SplitSegments(cmd) {
		if strings.TrimSpace(StripEnvPrefixes(seg)) == "" {
			continue
		}
		if !p.matchSegmentNormalized(seg) {
			return false
		}
		matched = true
	}
	return matched
}

// matchSegmentNormalized 与 MatchSegment 相同但不含间接执行检查
// （整条命令级已查过）。
func (p Pattern) matchSegmentNormalized(seg string) bool {
	seg = Fold(Normalize(StripWrappers(StripEnvPrefixes(seg))))
	if seg == "" {
		return true
	}
	switch p.mode {
	case ModePrefix:
		if seg == p.prefix || strings.HasPrefix(seg, p.prefix+" ") {
			return true
		}
		return seg == "xargs "+p.prefix || strings.HasPrefix(seg, "xargs "+p.prefix+" ")
	case ModeExact:
		return seg == p.exact
	case ModeWildcard:
		return p.re != nil && p.re.MatchString(seg)
	}
	return false
}
