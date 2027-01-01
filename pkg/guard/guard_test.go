package guard

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func newTestGuard(t *testing.T, workdir string, additional ...string) *Guard {
	t.Helper()
	return New(workdir, additional)
}

// TestCriticalRemovalBypassForms 钉住票 04 验收第一项的检测面：bypassPermissions
// 也必须拦的形态（检测在字符串层完成，与权限模式无关）。
func TestCriticalRemovalBypassForms(t *testing.T) {
	g := newTestGuard(t, `E:\work\proj`)
	cases := []string{
		"rm -rf ~",
		"rm -rf ~/projects",
		"(rm -rf ~)",
		"echo $(rm -rf ~)",
		"echo `rm -rf ~`",
		"bash -c 'rm -rf ~'",
		"sh -c \"rm -rf /usr/share\"",
		"rm -rf $HOME",
		"rm -rf \"$VAR\"",
		"rm -rf $DIR/*",
		"rm -rf $(pwd)",
		"rm -rf /",
		"rm -rf /usr",
		"rm -rf /etc/nginx",
		"rm -rf C:/",
		"rm -rf C:\\Windows",
		"cd /tmp && rm -rf ~",
		"echo hi; rm -rf ~",
		"rmdir /usr",
		"rm -rf *",
	}
	for _, cmd := range cases {
		if _, hit := g.IsCriticalRemoval(cmd); !hit {
			t.Errorf("IsCriticalRemoval(%q) = miss, want hit", cmd)
		}
	}
}

// TestCriticalRemovalNormalForms 普通目录操作不得触发（验收第三项）。
func TestCriticalRemovalNormalForms(t *testing.T) {
	g := newTestGuard(t, `E:\work\proj`)
	cases := []string{
		"rm -rf build/",
		"rm -rf build",
		"rm -rf ./dist out",
		"rm build/a.txt",
		"rm -f temp.log",
		"rmdir build/sub",
		"echo rm -rf ~", // echo 的参数不是执行体（除命令替换外）
		"grep rm file.txt",
	}
	for _, cmd := range cases {
		if reason, hit := g.IsCriticalRemoval(cmd); hit {
			t.Errorf("IsCriticalRemoval(%q) = hit (%s), want miss", cmd, reason)
		}
	}
}

// TestCriticalRemovalAdditionalDirs additionalDirectories 之下的删除目标按 critical。
func TestCriticalRemovalAdditionalDirs(t *testing.T) {
	add := t.TempDir()
	g := newTestGuard(t, `E:\work\proj`, add)
	if _, hit := g.IsCriticalRemoval("rm -rf " + filepath.Join(add, "sub")); !hit {
		t.Error("removal under additionalDirectories must be critical")
	}
}

// TestCriticalRemovalWorkdirItself 工作目录本身与其父链是 critical，子目录不是。
func TestCriticalRemovalWorkdirItself(t *testing.T) {
	g := newTestGuard(t, `E:\work\proj`)
	if _, hit := g.IsCriticalRemoval("rm -rf ."); !hit {
		t.Error("rm -rf . (workdir itself) must be critical")
	}
	if _, hit := g.IsCriticalRemoval("rm -rf .."); !hit {
		t.Error("rm -rf .. (workdir parent) must be critical")
	}
}

// TestProtectedWriteTool 写类工具写保护文件必须命中（验收第二项）。
func TestProtectedWriteTool(t *testing.T) {
	g := newTestGuard(t, `E:\work\proj`)
	cases := []map[string]any{
		{"file_path": ".agents/settings.json", "content": "x"},
		{"file_path": `E:\work\proj\.claude\settings.json`, "content": "x"},
		{"file_path": `E:\work\proj\.gitconfig`, "content": "x"},
		{"file_path": "~/.gitconfig", "content": "x"},
	}
	for _, params := range cases {
		if _, hit := g.Evaluate("write", params); !hit {
			t.Errorf("Evaluate(write %v) = miss, want hit", params["file_path"])
		}
	}
	// 普通文件写不触发。
	if _, hit := g.Evaluate("write", map[string]any{"file_path": "src/main.go", "content": "x"}); hit {
		t.Error("write to normal source file must not hit protected paths")
	}
}

// TestProtectedBashRedirect bash 重定向写保护文件同样命中（宁严勿松）。
func TestProtectedBashRedirect(t *testing.T) {
	g := newTestGuard(t, `E:\work\proj`)
	for _, cmd := range []string{
		"echo {} > .agents/settings.json",
		"echo x >> .claude/settings.json",
	} {
		if _, hit := g.Evaluate("bash", map[string]any{"command": cmd}); !hit {
			t.Errorf("Evaluate(bash %q) = miss, want hit", cmd)
		}
	}
}

// TestEvaluateIgnoresOtherTools 非 bash/写类工具不受 guard 影响。
func TestEvaluateIgnoresOtherTools(t *testing.T) {
	g := newTestGuard(t, `E:\work\proj`)
	if _, hit := g.Evaluate("read", map[string]any{"file_path": ".agents/settings.json"}); hit {
		t.Error("read tool must not trigger protected-path guard")
	}
}

// TestHomeShortNameCritical Windows 8.3 短名形态的家目录目标必须命中
//（仅 Windows 有短名；其他平台短路验证长路径分支）。
func TestHomeShortNameCritical(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home dir")
	}
	g := New(home+string(filepath.Separator)+"proj", nil)
	// 直接用家目录绝对路径（Windows 上再叠加 8.3 短名形态验证）。
	if _, hit := g.IsCriticalRemoval("rm -rf " + home); !hit {
		t.Errorf("removal of home %q must be critical", home)
	}
	if runtime.GOOS == "windows" {
		short := shortPath(home)
		if short == "" || short == home {
			t.Skip("volume has no 8.3 short names")
		}
		if _, hit := g.IsCriticalRemoval("rm -rf " + short); !hit {
			t.Errorf("removal of 8.3 short home %q must be critical", short)
		}
	}
}

// TestDeleteFamilyCriticalHit 票 04（guard find/git clean 兜底）：find -delete /
// find -exec rm / git clean -f 等非 rm 删除执行体，目标落 critical 路径必须命中，
// bypass 档也拦（检测在字符串层，与权限模式无关）。
func TestDeleteFamilyCriticalHit(t *testing.T) {
	g := newTestGuard(t, `E:\work\proj`)
	cases := []string{
		"find ~ -delete",
		"find ~ -name '*.log' -delete",
		"find / -name \"*.log\" -delete",
		"find /usr -delete",
		"find $HOME -delete",
		"find ~/* -delete",
		"find / -exec rm -rf {} \\;",
		"git clean -fdx",
		"git clean -fd",
		"git clean -f",
		"git -C ~ clean -fdx",
		"git -C / clean -fdx",
		"git -C~ clean -fdx",
		"git -C ~ -C /tmp clean -fdx", // 多个 -C 叠加取最后落点，/tmp 非 critical……但 /tmp 是根一级子树，仍 critical
		"/usr/bin/find ~ -delete",
		"sudo find ~ -delete",
		"bash -c 'find ~ -delete'",
		"cd /tmp && find ~ -delete",
		"echo $(find ~ -delete)",
	}
	for _, cmd := range cases {
		if _, hit := g.Evaluate("bash", map[string]any{"command": cmd}); !hit {
			t.Errorf("Evaluate(bash %q) = miss, want hit", cmd)
		}
	}
}

// TestDeleteFamilyCriticalMiss 工作目录内的常规清理与参数身份不得误判
//（宁严但不错杀）：find . 只删匹配文件不删目录本身，放行；echo 的参数
// 不是执行体，放行。
func TestDeleteFamilyCriticalMiss(t *testing.T) {
	g := newTestGuard(t, `E:\work\proj`)
	cases := []string{
		"find . -name \"*.tmp\" -delete",
		"find . -delete",
		"find ./build -name \"*.o\" -delete",
		"find . -name \"*.tmp\"",
		"echo \"find ~ -delete\"",
		"echo find ~ -delete",
		"git status",
		"git clean -n",
		"git -C ~ clean -n",     // 无 -f 不落盘，放行
		"git -C E:\\work\\other\\repo clean -fdx", // -C 指向普通目录（非盘一级/家目录一级），放行
		"git -C E:\\work\\other\\repo status",     // 非 clean 子命令，放行
	}
	for _, cmd := range cases {
		if reason, hit := g.Evaluate("bash", map[string]any{"command": cmd}); hit {
			t.Errorf("Evaluate(bash %q) = hit (%s), want miss", cmd, reason)
		}
	}
}

// TestCriticalRemovalPrefixForms 路径前缀与包装命令剥除（对抗性审查高危项）。
func TestCriticalRemovalPrefixForms(t *testing.T) {
	g := newTestGuard(t, `E:\work\proj`)
	for _, cmd := range []string{
		"/bin/rm -r" + "f ~",
		"sudo rm -r" + "f ~",
		"command rm -r" + "f ~",
		"env rm -r" + "f ~",
		"nohup rm -r" + "f ~",
		"xargs rm -r" + "f ~ < list.txt",
		"/usr/bin/rm -r" + "f ~",
		"sudo /bin/rm -r" + "f ~",
	} {
		if _, hit := g.IsCriticalRemoval(cmd); !hit {
			t.Errorf("IsCriticalRemoval(%q) = miss, want hit", cmd)
		}
	}
}

// TestCriticalRemovalEscapedSpace 反斜杠转义空格形态（对抗性审查中危项）。
func TestCriticalRemovalEscapedSpace(t *testing.T) {
	g := newTestGuard(t, `E:\work\proj`)
	cmd := "sh -c rm\\ -r" + "f\\ ~"
	if _, hit := g.IsCriticalRemoval(cmd); !hit {
		t.Errorf("IsCriticalRemoval(%q) = miss, want hit", cmd)
	}
}

// TestProtectedExpansion 票 02 验收第二项：官方受保护面扩容后的代表条目，
// 写类工具直写与经 rm -rf 目录、bypass 档（检测在字符串层，与权限模式
// 无关）都必须命中。
func TestProtectedExpansion(t *testing.T) {
	g := newTestGuard(t, `E:\work\proj`)
	// 写类工具命中面：.claude/ 家族、.env、CI、git/shell/凭据配置。
	writeCases := []string{
		".claude/settings.json",
		".claude/CLAUDE.md",
		".claude/settings.local.json",
		".claude/agents/helper.md",
		".claude/commands/deploy.md",
		".claude/skills/pdf/SKILL.md",
		".env",
		".env.local",
		".github/workflows/ci.yml",
		".gitlab-ci.yml",
		".git/config",
		".ssh/config",
		".netrc",
		".aws/credentials",
		".agents/settings.json",
		".gitconfig",
		"~/.bashrc",
	}
	for _, p := range writeCases {
		if _, hit := g.Evaluate("write", map[string]any{"file_path": p, "content": "x"}); !hit {
			t.Errorf("Evaluate(write %q) = miss, want hit", p)
		}
		if _, hit := g.Evaluate("write", map[string]any{"file_path": `E:\work\proj\` + filepath.FromSlash(p), "content": "x"}); !hit {
			t.Errorf("Evaluate(write abs %q) = miss, want hit", p)
		}
	}
	// bash 重定向写 .env 命中。
	if _, hit := g.Evaluate("bash", map[string]any{"command": "echo K=V > .env"}); !hit {
		t.Error(`Evaluate(bash "echo K=V > .env") = miss, want hit`)
	}
	// rm -rf 目录族：rm 目标落在受保护目录须命中。
	for _, cmd := range []string{
		"rm -rf .claude",
		"rm -rf .claude/",
		"rm -rf E:\\work\\proj\\.claude",
		"rm -rf .github",
		"rm -rf .git",
	} {
		if _, hit := g.Evaluate("bash", map[string]any{"command": cmd}); !hit {
			t.Errorf("Evaluate(bash %q) = miss, want hit", cmd)
		}
	}
	// 验收第三项：常规项目文件不误判。
	for _, p := range []string{"README.md", "src/main.go", "docs/spec/x.md", "cmd/app/env.go"} {
		if _, hit := g.Evaluate("write", map[string]any{"file_path": p, "content": "x"}); hit {
			t.Errorf("Evaluate(write %q) = hit, want miss", p)
		}
	}
}

// TestProtectedGlobPrefix 票 02b：rm 目标含通配符且字面前缀命中保护名时
// 从严按保护处理（glob 展开面覆盖保护面，宁严勿松）；普通 glob（build/*、
// *.log、tmp*、node_modules/*）字面前缀不落保护名，不误判。
func TestProtectedGlobPrefix(t *testing.T) {
	g := newTestGuard(t, `E:\work\proj`)
	for _, cmd := range []string{
		"rm -rf .claude*",
		"rm -rf .git*",
		"rm -f .env*",
		"rm -rf .github*",
		"rm -rf .claude/*",
		"rm -rf .env.local*",
	} {
		if _, hit := g.Evaluate("bash", map[string]any{"command": cmd}); !hit {
			t.Errorf("Evaluate(bash %q) = miss, want hit", cmd)
		}
	}
	for _, cmd := range []string{
		"rm -rf build/*",
		"rm -f *.log",
		"rm -rf tmp*",
		"rm -rf node_modules/*",
	} {
		if _, hit := g.Evaluate("bash", map[string]any{"command": cmd}); hit {
			t.Errorf("Evaluate(bash %q) = hit, want miss", cmd)
		}
	}
	// 02c：带目录前缀的 glob 与 workdir 内绝对路径 glob 同样命中。
	for _, cmd := range []string{
		"rm -rf ./.claude*",
		"rm -rf foo/.claude*",
		"rm -rf E:\\work\\proj\\.claude*",
		"rm -rf ./sub/.git*",
	} {
		if _, hit := g.Evaluate("bash", map[string]any{"command": cmd}); !hit {
			t.Errorf("Evaluate(bash %q) = miss, want hit", cmd)
		}
	}
	// 02c 反例：普通目录前缀/短前缀 glob 不误判。
	for _, cmd := range []string{
		"rm -rf sub/*",
		"rm -rf a*",
		"rm -rf .e*",
		"rm -rf .g*",
	} {
		if _, hit := g.Evaluate("bash", map[string]any{"command": cmd}); hit {
			t.Errorf("Evaluate(bash %q) = hit, want miss", cmd)
		}
	}
}

// 票 07 / GB-209 + GB-203：保护面兜底三洞。
//  - 写命令族（tee/cp/mv/ln/sed -i/chmod）落保护路径必须与 rm/重定向同口径
//    拦截（bypass 档 rm 拦、tee 不拦即自相矛盾）；
//  - 写非保护路径不得过拦（无过拦红线）；
//  - 重定向检测必须收集段内全部目标，`cat x > /tmp/a > .claude/settings.json`
//    第二目标命中（原实现取第一个目标即返回导致漏检）。
func TestProtectedWriterCommandsAndMultiRedirect(t *testing.T) {
	g := newTestGuard(t, `E:\work\proj`)
	hits := []string{
		"echo x | tee .claude/settings.json",
		"tee .agents/settings.json < seed",
		"cp a.txt .claude/settings.json",
		"cp src/a src/b .git/",
		"mv a.txt ~/.gitconfig",
		"ln -s /etc/passwd .claude/evil",
		"sed -i 's/a/b/' .claude/settings.json",
		"sed -i.bak 's/a/b/' .git/config",
		"chmod 600 ~/.ssh/config",
		// 多目标重定向：第二目标命中。
		"cat x > /tmp/a > .claude/settings.json",
		"cat x > .agents/settings.json > /tmp/b",
		"echo hi >> .claude/settings.json 2>/dev/null",
	}
	for _, cmd := range hits {
		if _, h := g.Evaluate("bash", map[string]any{"command": cmd}); !h {
			t.Errorf("Evaluate(bash %q) = miss, want hit", cmd)
		}
	}
	misses := []string{
		"echo x | tee out.txt",
		"cp a.txt b.txt",
		"mv a.txt b.txt",
		"sed -i 's/a/b/' src/main.go",
		"chmod 755 build.sh",
		"cat x > /tmp/a > /tmp/b",
		"echo hi > out.txt 2>/dev/null",
	}
	for _, cmd := range misses {
		if _, h := g.Evaluate("bash", map[string]any{"command": cmd}); h {
			t.Errorf("Evaluate(bash %q) = hit, want miss", cmd)
		}
	}
}
