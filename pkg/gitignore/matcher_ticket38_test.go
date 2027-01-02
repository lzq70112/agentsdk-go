package gitignore

import (
	"os"
	"path/filepath"
	"testing"
)

// 票 38 / #103：嵌套 .gitignore 作用域必须是路径段感知——"foobar/.gitignore"
// 的规则不得作用于 "a/" 下的文件（旧 strings.HasPrefix 前缀误判）。
func TestNestedScopeNotPrefixMatched(t *testing.T) {
	tmpDir := t.TempDir()
	nested := filepath.Join(tmpDir, "foobar")
	if err := os.MkdirAll(nested, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, ".gitignore"), []byte("ignored-by-foobar.txt\n"), 0600); err != nil {
		t.Fatal(err)
	}

	m, err := NewMatcher(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.LoadNestedGitignore("foobar"); err != nil {
		t.Fatal(err)
	}

	if m.Match("a/ignored-by-foobar.txt", false) {
		t.Fatal("foobar/.gitignore rule must not apply to a/ (prefix scope bug #103)")
	}
	if !m.Match("foobar/ignored-by-foobar.txt", false) {
		t.Fatal("foobar/.gitignore rule must apply within foobar/")
	}
}

// 票 38 / #104：更深 .gitignore 优先——根忽略 "*.log"、子目录否定
// "!keep.log" → 子目录 keep.log 不被忽略。
func TestDeeperGitignoreWinsOverRoot(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, ".gitignore"), []byte("*.log\n"), 0600); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(tmpDir, "sub")
	if err := os.MkdirAll(sub, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, ".gitignore"), []byte("!keep.log\n"), 0600); err != nil {
		t.Fatal(err)
	}

	m, err := NewMatcher(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.LoadNestedGitignore("sub"); err != nil {
		t.Fatal(err)
	}

	if m.Match("sub/keep.log", false) {
		t.Fatal("nested negation must win over root ignore (#104)")
	}
	if !m.Match("other.log", false) {
		t.Fatal("root *.log must still ignore top-level logs")
	}
	if !m.Match("sub/other.log", false) {
		t.Fatal("root *.log must still ignore logs without nested negation")
	}
}
