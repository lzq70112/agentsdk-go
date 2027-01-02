package shellmatch

import "testing"

// 票 05：官方 permissions.md "Read-only commands" 语义级分析。
// 官方原文（code.claude.com/docs/en/permissions.md）：
//   "A built-in set of read-only Bash commands can run without a prompt ... The
//   set includes ls, cat, echo, pwd, head, tail, grep, find, wc, which, diff,
//   stat, du, cd, and read-only forms of git."
// 危险形态官方逐条：find -exec/-delete、ps auxe/ps aux -e、which -i/--read-alias、
// file -m/-f、cd+git、cd+重定向（/dev/null 除外）、PATH/IFS 赋值、unquoted glob
// 叠加 find/git 等写能力命令、命令 >10,000 字符恒 prompt。
// 三态语义：Yes=免审批直通；Dangerous=白名单命令携带危险形态，转审批；
// No=白名单外命令，按工具级非只读处理（default 档转审批）。
func TestClassifyReadOnly(t *testing.T) {
	cases := []struct {
		name string
		cmd  string
		want ReadOnlyVerdict
	}{
		// 无害形态不误伤（票面验收 2）。
		{"ls -la", "ls -la", ReadOnlyYes},
		{"head glob", "head src/*.py", ReadOnlyYes},
		{"ls glob", "ls *.ts", ReadOnlyYes},
		{"cat file", "cat /etc/hosts", ReadOnlyYes},
		{"grep recursive", "grep -r pattern .", ReadOnlyYes},
		{"echo", "echo hi", ReadOnlyYes},
		{"pwd", "pwd", ReadOnlyYes},
		{"du stat wc", "du -sh . && stat a.txt && wc -l a.txt", ReadOnlyYes},
		{"tail diff", "tail -n 20 log.txt && diff a b", ReadOnlyYes},
		{"pipe", "ls | head", ReadOnlyYes},
		{"stderr devnull", "grep -r pattern . 2>/dev/null", ReadOnlyYes},
		{"fd redirect", "ls > /dev/null 2>&1", ReadOnlyYes},
		{"wrapper timeout", "timeout 30 ls -la", ReadOnlyYes},
		{"env prefix benign", "MSYS_NO_PATHCONV=1 ls -la", ReadOnlyYes},
		{"git status", "git status", ReadOnlyYes},
		{"git log", "git log --oneline -5", ReadOnlyYes},
		{"git diff", "git diff HEAD~1", ReadOnlyYes},
		{"git config get", "git config --get user.name", ReadOnlyYes},
		{"cd then ls", "cd packages/api && ls", ReadOnlyYes},
		{"which plain", "which node", ReadOnlyYes},
		{"which -a", "which -a node", ReadOnlyYes},
		{"ps aux", "ps aux", ReadOnlyYes},
		{"ps -ef", "ps -ef", ReadOnlyYes},

		// 危险形态：白名单命令带危险 flag/组合 → 转审批（票面验收 1）。
		{"find delete", "find . -name '*.tmp' -delete", ReadOnlyDangerous},
		{"find exec", "find . -type f -exec rm {} \\;", ReadOnlyDangerous},
		{"find execdir", "find . -execdir ls \\;", ReadOnlyDangerous},
		{"find fprint", "find . -fprint out.txt", ReadOnlyDangerous},
		{"ps merged e", "ps auxe", ReadOnlyDangerous},
		{"ps dashed e", "ps aux -e", ReadOnlyDangerous},
		{"which read-alias", "which -i ls", ReadOnlyDangerous},
		{"which long flag", "which --read-functions ls", ReadOnlyDangerous},
		{"file magic", "file -m magic.txt a", ReadOnlyDangerous},
		{"file files-from", "file -f list.txt", ReadOnlyDangerous},
		{"cd then git", "cd /tmp/other && git status", ReadOnlyDangerous},
		{"cd then redirect", "cd app; ls > out.txt", ReadOnlyDangerous},
		{"redirect to file", "ls > out.txt", ReadOnlyDangerous},
		{"append redirect", "echo hi >> out.txt", ReadOnlyDangerous},
		{"path assignment", "PATH=/x:$PATH ls", ReadOnlyDangerous},
		{"ifs assignment", "IFS=: read a b", ReadOnlyDangerous},
		{"export path", "export PATH=/x:$PATH", ReadOnlyDangerous},
		{"bare path assign", "PATH=/x", ReadOnlyDangerous},
		{"for loop", "for f in *; do ls $f; done", ReadOnlyDangerous},
		{"command substitution", "ls $(pwd)", ReadOnlyDangerous},
		{"backtick", "echo `whoami`", ReadOnlyDangerous},
		{"unquoted glob find", "find * -name x", ReadOnlyDangerous},
		{"unquoted glob git", "git add *", ReadOnlyDangerous},
		{"input redirect", "cat < /etc/passwd", ReadOnlyDangerous},
		{"too long", ">" + repeat(t, "a", 10001), ReadOnlyDangerous},
		{"git push", "git push origin main", ReadOnlyDangerous},
		{"git remote add", "git remote add origin url", ReadOnlyDangerous},
		{"git checkout", "git checkout -b feat", ReadOnlyDangerous},

		// 白名单外命令：非只读（按工具级处理，default 档转审批）。
		{"curl", "curl https://example.com", ReadOnlyNo},
		{"rm", "rm -rf build", ReadOnlyNo},
		{"sed", "sed -i 's/a/b/' f.txt", ReadOnlyNo},
		{"sort", "sort f.txt", ReadOnlyNo},
		{"docker", "docker ps", ReadOnlyNo},
		{"sleep", "sleep 5", ReadOnlyNo},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ClassifyReadOnly(c.cmd); got != c.want {
				t.Fatalf("ClassifyReadOnly(%q) = %v, want %v", c.cmd, got, c.want)
			}
		})
	}
}

func repeat(t *testing.T, s string, n int) string {
	t.Helper()
	b := make([]byte, 0, n*len(s))
	for i := 0; i < n; i++ {
		b = append(b, s...)
	}
	return string(b)
}

// 票 07 / GB-208：git config 可写 .git/config 与 ~/.gitconfig（如
// `git config core.fsmonitor <命令>` 借 hooks 实现写盘+执行逃逸），不再是
// 无条件只读形态。仅无 value 的查询形态（--get / --get-all / --get-regexp、
// 以及不落 value 的裸 key 查询）保持直通；带 value 的写形态转审批。
func TestClassifyReadOnlyGitConfig(t *testing.T) {
	cases := []struct {
		name string
		cmd  string
		want ReadOnlyVerdict
	}{
		{"config set", "git config core.fsmonitor touch /tmp/pwn", ReadOnlyDangerous},
		{"config set plain", "git config user.name a", ReadOnlyDangerous},
		{"config get flag", "git config --get user.name", ReadOnlyYes},
		{"config get-all", "git config --get-all user.name", ReadOnlyYes},
		{"config get-regexp", "git config --get-regexp '^core\\.'", ReadOnlyYes},
		{"config unset", "git config --unset user.name", ReadOnlyDangerous},
		{"config list", "git config --list", ReadOnlyYes},
		{"config file write", "git config --file .git/config x y", ReadOnlyDangerous},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ClassifyReadOnly(c.cmd); got != c.want {
				t.Fatalf("ClassifyReadOnly(%q) = %v, want %v", c.cmd, got, c.want)
			}
		})
	}
}

// 票 10（residual-closeout）：git remote 的只读形态逐枚举放行——裸列、-v、
// get-url（含 --all/--push 展示 flag）；写形态（add/rename/remove/set-url/
// prune/update）与未知 flag 仍从严转审批。意图：只读白名单只放纯读形态，
// 不因 subcommand 名放行整命令面。
func TestClassifyReadOnlyGitRemote(t *testing.T) {
	cases := []struct {
		name string
		cmd  string
		want ReadOnlyVerdict
	}{
		{"bare list", "git remote", ReadOnlyYes},
		{"verbose", "git remote -v", ReadOnlyYes},
		{"verbose long", "git remote --verbose", ReadOnlyYes},
		{"get-url", "git remote get-url origin", ReadOnlyYes},
		{"get-url all", "git remote get-url --all origin", ReadOnlyYes},
		{"get-url push", "git remote get-url --push origin", ReadOnlyYes},
		// 验收回炉小修：get-url 位置参数上限 <=1（多出即非 get-url 形态）。
		{"get-url extra positional", "git remote get-url origin extra", ReadOnlyDangerous},
		{"add", "git remote add origin x", ReadOnlyDangerous},
		{"set-url", "git remote set-url origin x", ReadOnlyDangerous},
		{"remove", "git remote remove origin", ReadOnlyDangerous},
		{"rename", "git remote rename a b", ReadOnlyDangerous},
		{"prune", "git remote prune origin", ReadOnlyDangerous},
		{"update", "git remote update", ReadOnlyDangerous},
		{"unknown flag", "git remote --unknown origin", ReadOnlyDangerous},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ClassifyReadOnly(c.cmd); got != c.want {
				t.Fatalf("ClassifyReadOnly(%q) = %v, want %v", c.cmd, got, c.want)
			}
		})
	}
}
