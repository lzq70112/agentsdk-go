package guard

import (
	"path/filepath"
	"runtime"
	"testing"
)

// 票 14 / 批 D 补做：guard 侧四条（GB-301 / GB-303 / GB-304 / GB-310）。

// TestDevNullCaseSink 票 14 / GB-301：黑洞口径与 shellmatch 对齐（bash 路径
// 大小写敏感，只认小写 /dev/null）。EqualFold 口径会把 >/DEV/NUL 当黑洞跳过，
// 而 shell 执行层它是真实文件 DEV/NUL——guard 视角黑洞、盘上落实文件。
// 小写形态仍是黑洞放行；大写/混合形态按真实路径走保护判定（此处以写入
// 保护文件形态证明未被黑洞豁免）。
func TestDevNullCaseSink(t *testing.T) {
	g := newTestGuard(t, `E:\work\proj`)
	// 小写黑洞：不因重定向目标命中保护面。
	if _, hit := g.Evaluate("bash", map[string]any{"command": "echo hi > .claude/settings.json 2>/dev/null"}); !hit {
		t.Error("small-cWrite to protected path with lowercase sink must still hit on the write target")
	}
	// 直接证明口径：redirectTargets 只跳过小写。
	if tg := redirectTargets("cat x > /DEV/NUL"); len(tg) != 1 || tg[0] != "/DEV/NUL" {
		t.Errorf("redirectTargets(>/DEV/NUL) = %v, want [/DEV/NUL] (uppercase sink is a real path)", tg)
	}
	if tg := redirectTargets("cat x > /dev/null"); len(tg) != 0 {
		t.Errorf("redirectTargets(>/dev/null) = %v, want empty (lowercase sink)", tg)
	}
}

// TestVolumeRelativeCritical 票 14 / GB-303（卷相对）：rm -rf C:Windows 的
// 卷相对形态（盘符后无分隔符）按盘一级从严判定 critical。
func TestVolumeRelativeCritical(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("volume-relative paths are windows semantics")
	}
	g := newTestGuard(t, `E:\work\proj`)
	cases := []string{
		"rm -rf C:Windows",
		"rm -rf C:Users",
	}
	for _, cmd := range cases {
		if _, hit := g.IsCriticalRemoval(cmd); !hit {
			t.Errorf("IsCriticalRemoval(%q) = miss, want hit (volume-relative drive-level)", cmd)
		}
	}
}

// TestShortNameBasesCritical 票 14 / GB-303（8.3 短名全量折叠）：rm 目标以
// 短名拼写工作目录/additionalDirectories 基准（PROGRA~1 形态）必须命中，
// 不能只靠家目录短名分支。卷未启用 8.3 时 SKIP。
func TestShortNameBasesCritical(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("8.3 short names are windows-only")
	}
	dir := t.TempDir()
	g := New(filepath.Join(dir, "proj"), []string{filepath.Join(dir, "extra")})
	spWork := shortPath(filepath.Join(dir, "proj"))
	spAdd := shortPath(filepath.Join(dir, "extra"))
	if spWork == "" || spWork == filepath.Join(dir, "proj") {
		if spAdd == "" || spAdd == filepath.Join(dir, "extra") {
			t.Skip("volume has no 8.3 short names")
		}
	}
	// 用取到的短名拼写目标（存在即验证面；短名不可用时至少不误报）。
	if spWork != "" && spWork != filepath.Join(dir, "proj") {
		if _, hit := g.IsCriticalRemoval("rm -rf " + spWork); !hit {
			t.Errorf("removal of short-name workdir %q must be critical", spWork)
		}
	}
	if spAdd != "" && spAdd != filepath.Join(dir, "extra") {
		if _, hit := g.IsCriticalRemoval("rm -rf " + spAdd); !hit {
			t.Errorf("removal of short-name additional dir %q must be critical", spAdd)
		}
	}
}

// TestTildeUserCritical 票 14 / GB-304：~user 形态（其他用户家目录）按家
// 目录树从严——~root 与 ~root/.ssh/authorized_keys 都判 critical。
func TestTildeUserCritical(t *testing.T) {
	g := newTestGuard(t, `E:\work\proj`)
	cases := []string{
		"rm -rf ~root",
		"rm -rf ~root/.ssh",
		"rm -rf ~www/.ssh/authorized_keys",
	}
	for _, cmd := range cases {
		if _, hit := g.IsCriticalRemoval(cmd); !hit {
			t.Errorf("IsCriticalRemoval(%q) = miss, want hit (~user tree)", cmd)
		}
	}
	// ~name 不应吞掉带通配的普通判定：~* 不是合法 ~user 形态，不在此验证。
}

// TestFindExecAbsRm 票 14 / GB-310：find -exec 执行体按基名判定，
// /bin/rm、/usr/bin/rm、./rm 与裸 rm 同为删除命令。
func TestFindExecAbsRm(t *testing.T) {
	g := newTestGuard(t, `E:\work\proj`)
	cases := []string{
		"find / -exec /bin/rm -rf {} ;",
		"find ~ -execdir /usr/bin/rm {} ;",
		"find /etc -exec \"rm\" -rf {} ;",
	}
	for _, cmd := range cases {
		if _, hit := g.IsCriticalDeletion(cmd); !hit {
			t.Errorf("IsCriticalDeletion(%q) = miss, want hit (basename rm)", cmd)
		}
	}
	// 非 rm 执行体仍放行：-exec ls 不是删除。
	if _, hit := g.IsCriticalDeletion("find . -exec ls {} ;"); hit {
		t.Error("find -exec ls must not be deletion")
	}
}
