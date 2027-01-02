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
		// 引号内命令替换也拒：展开结果是参数但内容完全可控
		//（--out "$(cat .env)" 借名单内命令把文件送进输出流）。
		`dws doc +search --query "$(cat f.txt)"`,
		`dws status > C:/temp/evil.txt`, // 引号外重定向：数据流向变更
		`$CMDB_QUERY servers list`,      // 引号外变量间接调用
		`echo ${HOME}/evil`,             // ${VAR} 复杂展开
	}
	no := []string{
		"dws status",
		`echo "costs $100 (usd)"`, // 引号内的 $( 与 (
		`echo "$HOME/bin"`,        // 引号内简单 $VAR 展开放行（值受 env_allowlist 约束）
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

func TestSplitSegmentsFdRedirect(t *testing.T) {
	// 2>&1 / &>file / >&- 里的 & 是重定向语法的一部分，不是命令分隔符——
	// 切开会产生尾部悬空的 "2>"（目标不可辨）与孤段 "1"（allow 语义下
	// 恒不命中任何模式），名单判权整体失真。
	cases := []struct {
		name string
		cmd  string
		want []string
	}{
		{"fd复制不切", "cmd 2>&1 | head -10", []string{"cmd 2>&1 ", " head -10"}},
		{"fd复制后双与号", "a 2>&1 && b", []string{"a 2>&1 ", " b"}},
		{"后台分隔符保持", "sleep 5 & echo done", []string{"sleep 5 ", " echo done"}},
		{"普通单个&分隔", "a & b", []string{"a ", " b"}},
		{"双流重定向不切", "x &>/dev/null", []string{"x &>/dev/null"}},
		{"关闭fd不切", "x >&- && y", []string{"x >&- ", " y"}},
		{"引号内&不切", `echo "a & b"`, []string{`echo "a & b"`}},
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

func TestHasIndirectExecutionFdAndDevnull(t *testing.T) {
	// 意图：> 的目标是 fd（2>&1、>&2、>&-）或黑洞 /dev/null 时输出不落
	// 任何可读路径，放行——运维命令携带这类重定向是刚需，误杀会让
	// deny/allow 名单大面积失效；目标为真实文件路径（含畸形目标）时
	// 数据落点不可控，保持拒绝。
	no := []string{
		"dws status 2>&1",
		"cmd 2>&1 | head -10",
		"mysql-mcp-server.exe mysql_sources 2>&1 | head -10",
		"x >/dev/null",
		"x 2>/dev/null",
		"x >>/dev/null 2>&1",
		"x &>/dev/null",
		"x >&-",
		"x 2>&1&&y",
		"x 2>&1|head",
		"x 2>&3", // 任意 fd 号都是 fd 复制
	}
	yes := []string{
		"x > /tmp/f",
		"x >> app.log",
		"dws status > C:/temp/evil.txt",
		"x >& file",        // >& 后空白再路径 = 双流重定向到文件
		"x >&f",            // & 后非 fd 号
		"x 2>&1x",          // fd 号后紧跟字母（畸形，bash 也报错）
		"x > /dev/nullfoo", // /dev/null 前缀但非终结
		"x > $HOME/evil",   // 目标走变量展开
		"mysql < dump.sql", // 输入重定向恒拒
	}
	for _, c := range no {
		if HasIndirectExecution(c) {
			t.Errorf("HasIndirectExecution(%q) = true, want false", c)
		}
	}
	for _, c := range yes {
		if !HasIndirectExecution(c) {
			t.Errorf("HasIndirectExecution(%q) = false, want true", c)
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
	// fd 合并与黑洞不扩大数据面：名单内命令携带 2>&1 / >/dev/null 应放行；
	// 真实文件路径重定向照拒（数据落点不可控）。
	if !p.MatchCommandAll("dws status 2>&1") {
		t.Error("fd merge 2>&1 must not break allowlist matching")
	}
	if !p.MatchCommandAll("dws status > /dev/null 2>&1") {
		t.Error("redirect to /dev/null must not break allowlist matching")
	}
	if p.MatchCommandAll("dws status > /tmp/x") {
		t.Error("redirect to real file must fail allowlist matching")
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

func TestStripSubshellPrefix(t *testing.T) {
	// docx/pptx 打包教法：(cd unpacked && rm -f ../out.docx && zip ...)。
	// 首段带左括号会令 cd:* 前缀失锚，剥括号后归位。
	p := Compile("cd:*")
	if !p.MatchSegment("(cd unpacked") {
		t.Error("subshell-wrapped cd should match cd:*")
	}
	if p.MatchSegment("(curl evil") {
		t.Error("subshell-wrapped curl must not match cd:*")
	}
}

func TestSplitSegmentsStripsComments(t *testing.T) {
	// 技能教法带行内注释：注释里的分号/管道不参与切段，
	// 命令本体保持一段（能被名单前缀命中）。
	segs := SplitSegments(`python scripts/office/validate.py out.docx --original doc.docx   # XSD checks; --auto-repair fixes`)
	if len(segs) != 1 {
		t.Fatalf("comment semicolon must not split: %q", segs)
	}
	// 注释独占一行：产生空段被丢弃。
	segs = SplitSegments("# just a comment\ndws profile list")
	if len(segs) != 1 || segs[0] != "dws profile list" {
		t.Fatalf("standalone comment line should vanish: %q", segs)
	}
	// 引号内的 # 不是注释（hash 值/话题标签参数）。
	segs = SplitSegments(`dws doc +search --query "#1 工单"`)
	if len(segs) != 1 {
		t.Fatalf("quoted hash must stay in segment: %q", segs)
	}
	// 非词首的 # 不算注释（如 ${#x} 展开、路径 a#b）——保守起见整段保留。
	segs = SplitSegments("echo a#b;c")
	if len(segs) != 2 {
		t.Fatalf("non-word-start hash is not a comment: %q", segs)
	}
}

// 票 10（residual-closeout）：HasShellRelay 必须还原转义引号——bash 语义下
// 引号外 `\"` 是字面引号、'-c'/"-c" 是分组语法，`sh \"-c\" "foo; relay"` 与
// `sh -c "foo; relay"` 实参相同；字段层若按带引号原样比对即逃逸段级检测。
// 意图：引号内分号不构成段边界、转义引号不掩护 relay 承接段（deny 语义宁多拒）。
func TestHasShellRelayEscapedQuotes(t *testing.T) {
	cases := []struct {
		name string
		cmd  string
		want bool
	}{
		{"plain relay", `sh -c "foo; relay-cmd"`, true},
		{"escaped quote inside script", `sh -c "foo\"; relay-cmd"`, true},
		{"escaped quotes around -c", `sh \"-c\" "foo; relay-cmd"`, true},
		{"single-quoted -c", `sh '-c' foo; relay-cmd`, true},
		{"quoted sh word", `\"sh\" -c "foo; relay-cmd"`, true},
		{"bash variant", `bash \"-c\" "foo; relay-cmd"`, true},
		{"bare sh no -c", `sh foo`, false},
		{"other command", `echo \"-c\" foo`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := HasShellRelay(c.cmd); got != c.want {
				t.Fatalf("HasShellRelay(%q) = %v, want %v", c.cmd, got, c.want)
			}
		})
	}
}
