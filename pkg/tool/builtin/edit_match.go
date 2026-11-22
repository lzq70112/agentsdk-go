package toolbuiltin

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// editMatchStrategy 标记一次 edit 命中使用的匹配策略，命中策略决定 new_string
// 是否需要引号风格转换（语义对齐 zcode edit-matchers）。
type editMatchStrategy string

const (
	matchExact      editMatchStrategy = "exact"
	matchLineNumber editMatchStrategy = "line_number_prefix_stripped"
	matchQuoteNorm  editMatchStrategy = "quote_normalized"
)

// normalizeLineEndings 把 CRLF 归一为 LF——edit 的匹配统一在 LF 形态上进行，
// 写回前再按原文件风格恢复（裸 \r 不动）。
func normalizeLineEndings(content string) string {
	return strings.ReplaceAll(content, "\r\n", "\n")
}

// detectCRLFStyle 统计 CRLF 与裸 LF 数量，CRLF 占多返回 true（zcode 采样判定）。
func detectCRLFStyle(content string) bool {
	var crlf, lf int
	for i := 0; i < len(content); i++ {
		if content[i] != '\n' {
			continue
		}
		if i > 0 && content[i-1] == '\r' {
			crlf++
		} else {
			lf++
		}
	}
	return crlf > lf
}

// stripReadLineNumberPrefixes 剥离 Read 输出残留的行号前缀（"%6d\t" 或 "N: "）。
// 仅当每一行都符合前缀形态才剥离（zcode 严格语义），否则返回空串表示不适用。
func stripReadLineNumberPrefixes(search string) string {
	if search == "" {
		return ""
	}
	lines := strings.Split(search, "\n")
	stripped := make([]string, len(lines))
	for i, line := range lines {
		switch {
		case matchesLineNumberTab(line):
			stripped[i] = line[tabPrefixEnd(line):]
		case matchesLineNumberColon(line):
			stripped[i] = line[colonPrefixEnd(line):]
		default:
			return ""
		}
	}
	return strings.Join(stripped, "\n")
}

// matchesLineNumberTab 匹配 read 输出行格式（可变宽度右对齐行号 + tab）。
func matchesLineNumberTab(line string) bool {
	i := 0
	for i < len(line) && line[i] == ' ' {
		i++
	}
	digits := 0
	for i < len(line) && line[i] >= '0' && line[i] <= '9' {
		i++
		digits++
	}
	return digits > 0 && i < len(line) && line[i] == '\t'
}

func tabPrefixEnd(line string) int {
	i := 0
	for i < len(line) && line[i] == ' ' {
		i++
	}
	for i < len(line) && line[i] >= '0' && line[i] <= '9' {
		i++
	}
	if i < len(line) && line[i] == '\t' {
		return i + 1
	}
	return 0
}

// matchesLineNumberColon 匹配 "123: content" 形态的行号前缀。
func matchesLineNumberColon(line string) bool {
	i := 0
	for i < len(line) && line[i] >= '0' && line[i] <= '9' {
		i++
	}
	return i > 0 && i+1 < len(line) && line[i] == ':' && line[i+1] == ' '
}

func colonPrefixEnd(line string) int {
	i := 0
	for i < len(line) && line[i] >= '0' && line[i] <= '9' {
		i++
	}
	if i+1 < len(line) && line[i] == ':' && line[i+1] == ' ' {
		return i + 2
	}
	return 0
}

// matchRanges 返回 match 在 content 中全部命中的字节区间（升序、不重叠）。
func matchRanges(content, match string) [][2]int {
	if match == "" {
		return nil
	}
	var ranges [][2]int
	for pos := 0; pos+len(match) <= len(content); {
		idx := strings.Index(content[pos:], match)
		if idx < 0 {
			break
		}
		start := pos + idx
		ranges = append(ranges, [2]int{start, start + len(match)})
		pos = start + len(match)
	}
	return ranges
}

// replaceRanges 用 mapRepl 逐处替换命中区间并返回新内容与替换次数；
// mapRepl 为 nil 时原样保留命中片段。
func replaceRanges(content string, ranges [][2]int, mapRepl func(actual string) string) (string, int) {
	if len(ranges) == 0 {
		return content, 0
	}
	var b strings.Builder
	b.Grow(len(content))
	copied := 0
	for _, r := range ranges {
		b.WriteString(content[copied:r[0]])
		if mapRepl != nil {
			b.WriteString(mapRepl(content[r[0]:r[1]]))
		} else {
			b.WriteString(content[r[0]:r[1]])
		}
		copied = r[1]
	}
	b.WriteString(content[copied:])
	return b.String(), len(ranges)
}

// normalizeQuotes 把字符串中的弯引号归一为直引号（其余字符不动）。
func normalizeQuotes(s string) string {
	if !strings.ContainsAny(s, "‘’“”") {
		return s
	}
	return strings.Map(normalizeRune, s)
}

// normalizeRune 单字符引号归一：弯引号 → 直引号（其余原样）。
func normalizeRune(r rune) rune {
	switch r {
	case '‘', '’':
		return '\''
	case '“', '”':
		return '"'
	default:
		return r
	}
}

// runeText 支持弯引号归一匹配：弯引号（U+2018 等，多字节）与直引号（单字节）
// 在 Go 中字节长度不同，rune 逐一对齐后需经字节偏移表回映射原文区间。
type runeText struct {
	norm    []rune
	byteOff []int
	src     string
}

func buildRuneText(content string) *runeText {
	rt := &runeText{src: content}
	rt.byteOff = make([]int, 0, len(content)/2+1)
	for i := range content {
		rt.byteOff = append(rt.byteOff, i)
	}
	rt.byteOff = append(rt.byteOff, len(content))
	rt.norm = make([]rune, len(rt.byteOff)-1)
	for k := range rt.norm {
		r, width := utf8.DecodeRuneInString(content[rt.byteOff[k]:])
		if r == utf8.RuneError && width <= 1 {
			r = utf8.RuneError
		}
		rt.norm[k] = normalizeRune(r)
	}
	return rt
}

// findNormalizedRanges 在归一化文本中查找 search（自动归一化）的全部命中，
// 返回原文 src 的字节区间（含原文件的弯引号形态）。
func (rt *runeText) findNormalizedRanges(search string) [][2]int {
	normSearch := []rune(normalizeQuotes(search))
	if len(normSearch) == 0 || len(normSearch) > len(rt.norm) {
		return nil
	}
	var ranges [][2]int
	for i := 0; i+len(normSearch) <= len(rt.norm); i++ {
		match := true
		for j := range normSearch {
			if rt.norm[i+j] != normSearch[j] {
				match = false
				break
			}
		}
		if match {
			ranges = append(ranges, [2]int{rt.byteOff[i], rt.byteOff[i+len(normSearch)]})
			i += len(normSearch) - 1
		}
	}
	return ranges
}

// preserveQuoteStyle 把 new_string 的直引号转换回文件原有弯引号风格
//（zcode 语义：文件里是弯引号时，写回保持弯引号，开/闭按上下文判断）。
func preserveQuoteStyle(actualOld, newString string) string {
	hasDouble := strings.ContainsAny(actualOld, "“”")
	hasSingle := strings.ContainsAny(actualOld, "‘’")
	if !hasDouble && !hasSingle {
		return newString
	}
	chars := []rune(newString)
	if hasDouble {
		for i, c := range chars {
			if c == '"' {
				chars[i] = curlyFor(chars, i, '“', '”')
			}
		}
	}
	if hasSingle {
		for i, c := range chars {
			if c == '\'' {
				chars[i] = curlyFor(chars, i, '‘', '’')
			}
		}
	}
	return string(chars)
}

// curlyFor 按上下文选择开引号或闭引号：前后皆字母时为撇号（'），否则
// 行首/空白/开括号/破折号后视为开引号（zcode isOpeningQuoteContext）。
func curlyFor(chars []rune, index int, left, right rune) rune {
	prev := runeAt(chars, index-1)
	next := runeAt(chars, index+1)
	if left == '‘' && isLetterRune(prev) && isLetterRune(next) {
		return right
	}
	if isOpeningContext(prev) {
		return left
	}
	return right
}

func isOpeningContext(prev rune) bool {
	switch prev {
	case 0, ' ', '\t', '\n', '\r', '(', '[', '{', '—', '–':
		return true
	default:
		return false
	}
}

func isLetterRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r > 127
}

func runeAt(chars []rune, i int) rune {
	if i < 0 || i >= len(chars) {
		return 0
	}
	return chars[i]
}

// ambiguousEditError 多匹配且未指定 replace_all 的报错：带前 5 处起始行号
//（comate 语义），帮助模型补上下文后一次改对。
func ambiguousEditError(content string, ranges [][2]int, count int) error {
	lines := make([]string, 0, 5)
	for i, r := range ranges {
		if i >= 5 {
			break
		}
		lines = append(lines, strconv.Itoa(strings.Count(content[:r[0]], "\n")+1))
	}
	ellipsis := ""
	if count > 5 {
		ellipsis = ", ..."
	}
	return fmt.Errorf("old_string must be unique when replace_all is false (found %d matches, at lines %s%s); provide a more specific old_string or set replace_all=true", count, strings.Join(lines, ", "), ellipsis)
}
