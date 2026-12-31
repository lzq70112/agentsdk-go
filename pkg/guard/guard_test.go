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
