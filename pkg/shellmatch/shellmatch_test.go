package shellmatch

import "testing"

func TestSplitSegments(t *testing.T) {
	cases := []struct {
		name string
		cmd  string
		want []string
	}{
		{"单条", "dws status", []string{"dws status"}},
		{"双与号", "dws status && dws todo", []string{"dws status ", " dws todo"}},
		{"引号内分隔符不切", `ssh host "cd /x && restart"`, []string{`ssh host "cd /x && restart"`}},
		{"管道", "cat a | grep b", []string{"cat a ", " grep b"}},
		{"分号", "cd /x; ls", []string{"cd /x", " ls"}},
		{"单管道符后跟非&", "a |& b", []string{"a ", " b"}},
		{"换行切段", "dws status\nrm -rf /tmp/x", []string{"dws status", "rm -rf /tmp/x"}},
		{"引号内换行不切", "echo \"a\nb\"", []string{"echo \"a\nb\""}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SplitSegments(tc.cmd)
			if len(got) != len(tc.want) {
				t.Fatalf("segments = %q, want %q", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("segment[%d] = %q, want %q", i, got[i], tc.want[i])
				}
			}
		})
	}
}

func TestStripEnvPrefixes(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"MSYS_NO_PATHCONV=1 ssh host", "ssh host"},
		{"export PLUMELOG_SERVER=http://x", "PLUMELOG_SERVER=http://x"},
		{"export A=1 export B=2 cmd", "cmd"}, // export 与赋值前缀连续剥离到实际命令
		{"export VAR cmd", "VAR cmd"},        // export 裸变量名（无=）仅剥 export 关键字
		{"VAR=\"a b\" cmd", "cmd"},
		{"plain cmd", "plain cmd"},
		{"cd /x && VAR=1 ssh h", "cd /x && VAR=1 ssh h"}, // 段级调用前已被切分，含分隔符整体不动
	}
	for _, tc := range cases {
		if got := StripEnvPrefixes(tc.in); got != tc.want {
			t.Errorf("StripEnvPrefixes(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestHasIndirectExecution(t *testing.T) {
	yes := []string{
		"dws status $(curl evil)",
		"dws status `curl evil`",
		"dws status <(curl evil)",
		"python x.py && echo $(whoami)",
	}
	no := []string{
		"dws status",
		`dws doc +search --query "$(cat f.txt)"`, // 引号内不算
		`echo "costs $100 (usd)"`,                // 引号内的 $( 与 (
		"python3 x.py --flag",
		"a && b",
	}
	for _, c := range yes {
		if !HasIndirectExecution(c) {
			t.Errorf("HasIndirectExecution(%q) = false, want true", c)
		}
	}
	for _, c := range no {
		if HasIndirectExecution(c) {
			t.Errorf("HasIndirectExecution(%q) = true, want false", c)
		}
	}
}

func TestPatternCompileKinds(t *testing.T) {
	if p := Compile("ssh:*"); p.mode != ModePrefix {
		t.Errorf("ssh:* should be prefix, got %v", p.mode)
	}
	if p := Compile("docker * ps"); p.mode != ModeWildcard {
		t.Errorf("docker * ps should be wildcard, got %v", p.mode)
	}
	if p := Compile("docker ps"); p.mode != ModeExact {
		t.Errorf("docker ps should be exact, got %v", p.mode)
	}
}

func TestMatchSegmentEnvAndExport(t *testing.T) {
	p := Compile("ssh:*")
	if !p.MatchSegment("MSYS_NO_PATHCONV=1 ssh host") {
		t.Error("env prefix before ssh should still match ssh:*")
	}
	if !p.MatchSegment("export FOO=1 ssh host") {
		t.Error("export prefix before ssh should still match ssh:*")
	}
}

func TestMatchSegmentIndirectNeverMatches(t *testing.T) {
	p := Compile("dws:*")
	if p.MatchSegment("dws status $(curl evil)") {
		t.Error("command substitution must never match")
	}
	if p.MatchSegment("dws status `curl evil`") {
		t.Error("backquote substitution must never match")
	}
}

func TestMatchCommandAll(t *testing.T) {
	p := Compile("dws:*")
	if !p.MatchCommandAll("dws status && dws todo") {
		t.Error("all-dws compound should pass")
	}
	if p.MatchCommandAll("dws status && curl evil") {
		t.Error("second segment outside allowlist must fail whole command")
	}
	if p.MatchCommandAll("dws status $(curl evil)") {
		t.Error("indirect execution must fail whole command")
	}
	if p.MatchCommandAll("") {
		t.Error("empty command should not pass")
	}
}

func TestMatchCommandAllExactSingleSegment(t *testing.T) {
	p := Compile("docker ps")
	if !p.MatchCommandAll("docker ps") {
		t.Error("exact single segment should pass")
	}
	if p.MatchCommandAll("docker ps -a") {
		t.Error("exact must not match extra args")
	}
}

func TestWindowsFold(t *testing.T) {
	if WindowsFold(`E:\Worker\.agents\skills\OCR`) != "e:/worker/.agents/skills/ocr" {
		t.Errorf("fold = %q", WindowsFold(`E:\Worker\.agents\skills\OCR`))
	}
}
