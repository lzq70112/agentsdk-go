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
		return seg == "xargs "+p.prefix || strings.HasPrefix(seg, "xargs "+p.prefix+" ")
	case ModeExact:
		return seg == p.exact
	case ModeWildcard:
		return p.re != nil && p.re.MatchString(seg)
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
