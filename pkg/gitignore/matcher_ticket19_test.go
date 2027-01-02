package gitignore

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeGitignore 落一个 .gitignore 并构造 Matcher（测试辅助）。
func writeGitignore(t *testing.T, root string, lines ...string) *Matcher {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte(strings.Join(lines, "\n")), 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := NewMatcher(root)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// TestParseLineEscapedHashAndBang 票 19 / #99：`\#` 与 `\!` 行首转义按字面
// 匹配，不当作注释/取反；普通注释仍跳过。
func TestParseLineEscapedHashAndBang(t *testing.T) {
	if _, keep := parseLine("# comment", ""); keep {
		t.Fatal("plain comment must be skipped")
	}
	p, ok := parseLine(`\#file`, "")
	if !ok || p.pattern != "#file" || p.negate {
		t.Fatalf(`\#file must parse as literal "#file", got %+v ok=%v`, p, ok)
	}
	p, ok = parseLine(`\!important`, "")
	if !ok || p.pattern != "!important" || p.negate {
		t.Fatalf(`\!important must parse as literal "!important" non-negated, got %+v ok=%v`, p, ok)
	}
}

// TestParseLineTrailingEscapedSpace 票 19 / #99：行尾 `\ ` 转义空格不被
// Trim 吞，还原为字面空格参与匹配；未转义尾空格仍被修剪。
func TestParseLineTrailingEscapedSpace(t *testing.T) {
	p, ok := parseLine(`foo\ `, "")
	if !ok || p.pattern != "foo " {
		t.Fatalf(`foo\ must keep escaped trailing space, got %q ok=%v`, p.pattern, ok)
	}
	p, ok = parseLine("foo   ", "")
	if !ok || p.pattern != "foo" {
		t.Fatalf("unescaped trailing spaces must be trimmed, got %q", p.pattern)
	}
}

// TestMatchEscapedPatterns 票 19 / #99 端到端：转义模式语义匹配。
func TestMatchEscapedPatterns(t *testing.T) {
	dir := t.TempDir()
	m := writeGitignore(t, dir, `\#weird-name`, `\!keep`)
	if !m.Match("#weird-name", false) {
		t.Fatal(`pattern \#weird-name must match literal "#weird-name"`)
	}
	if !m.Match("!keep", false) {
		t.Fatal(`pattern \!keep must match literal "!keep"`)
	}
	if m.Match("weird-name", false) || m.Match("keep", false) {
		t.Fatal("escaped patterns must not match bare names")
	}
}
