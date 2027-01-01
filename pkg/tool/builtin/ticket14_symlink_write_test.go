package toolbuiltin

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
)

// 票 14 / GB-305：workdir 内 symlink 写穿保护面。write 工具对「路径文本不
// 含保护名」的目标写盘时，静态保护判定（guard.isProtectedPath）不命中——
// 穿透由 02-b 句柄面（OpenValidatedCreate / RenameValidated 逐段
// reparse/symlink 复检）在打开时刻拒绝。本组用例锁定消费面行为：目标为指向
// 家目录 .bashrc 的 symlink 时写入报 sandbox.ErrSymlinkDetected 链错误，保护
// 文件不被穿透。（竞态注入版见 sandbox 包 TestAfterValidateHookInjection，
// 注入点为 sandbox 包内私有，跨包复用经静态建链等价覆盖 W1 静态面。）

func ticket14WriteBashrc(t *testing.T) (root, bashrc, link string) {
	t.Helper()
	root = t.TempDir()
	home := t.TempDir()
	bashrc = filepath.Join(home, ".bashrc")
	if err := os.WriteFile(bashrc, []byte("# profile\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	link = filepath.Join(root, "cfg")
	// Windows 无 symlink 特权：回落 junction（mklink /J 指向家目录——目录
	// 联接要求目标为目录，家目录本身即目录；写 junction 内 .bashrc 的穿面
	// 与 symlink→.bashrc 同一 reparse 复检判定面）。junction 失败时 link 为
	// 不存在的路径，调用方对 err==nil 的断言会失败并暴露环境问题。
	if runtime.GOOS == "windows" {
		if _, jerr := exec.Command("cmd", "/c", "mklink", "/J", link, home).CombinedOutput(); jerr != nil {
			t.Skipf("junction unavailable: %v", jerr)
		}
	}
	return root, bashrc, link
}

// TestWriteToolRejectsSymlinkToProtectedTarget 票 14 / GB-305 主形态：目标
// 文本为 workdir 内普通名 cfg，指向家目录 .bashrc——写入被句柄面拒绝。
func TestWriteToolRejectsSymlinkToProtectedTarget(t *testing.T) {
	root, bashrc, link := ticket14WriteBashrc(t)
	if runtime.GOOS != "windows" {
		if err := os.Symlink(bashrc, link); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
	}

	// Windows junction 形态：目标取 junction 内的 .bashrc（junction 目录段
	// 命中 reparse 复检即拒，与 symlink 段同一判定面）；非 Windows 写 symlink
	// 本体。两种形态的报错都出自打开时刻的 reparse/O_NOFOLLOW 复检。
	target := link
	if runtime.GOOS == "windows" {
		target = filepath.Join(link, ".bashrc")
	}
	rt := NewWriteToolWithRoot(root)
	_, err := rt.Execute(context.Background(), map[string]interface{}{
		"file_path": target,
		"content":   "pwned",
	})
	if err == nil {
		t.Fatal("write through symlink to ~/.bashrc must be rejected")
	}
	if !errors.Is(err, sandbox.ErrSymlinkDetected) && !errors.Is(err, sandbox.ErrPathDenied) {
		t.Fatalf("want sandbox symlink/denied chain, got %v", err)
	}
	got, rerr := os.ReadFile(bashrc)
	if rerr != nil || string(got) != "# profile\n" {
		t.Fatalf("protected file must be untouched, got %q err=%v", got, rerr)
	}
}

// TestEditToolRejectsSymlinkToProtectedTarget 票 14 / GB-305 edit 面：edit
// 经 base.readFile/base.writeFile 继承句柄面，对 symlink→.bashrc 的改写同拒。
func TestEditToolRejectsSymlinkToProtectedTarget(t *testing.T) {
	root, bashrc, link := ticket14WriteBashrc(t)
	if runtime.GOOS != "windows" {
		if err := os.Symlink(bashrc, link); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
	}

	editTarget := link
	if runtime.GOOS == "windows" {
		editTarget = filepath.Join(link, ".bashrc")
	}
	rt := NewEditToolWithRoot(root)
	_, err := rt.Execute(context.Background(), map[string]interface{}{
		"file_path":  editTarget,
		"old_string": "# profile",
		"new_string": "# pwned",
	})
	if err == nil {
		t.Fatal("edit through symlink to ~/.bashrc must be rejected")
	}
	got, rerr := os.ReadFile(bashrc)
	if rerr != nil || string(got) != "# profile\n" {
		t.Fatalf("protected file must be untouched, got %q err=%v", got, rerr)
	}
}

// TestReadToolRejectsSymlinkOutsideRoot 票 14 / GB-305 读面：symlink→
// allowlist 外的读取同样被句柄面拒绝（同源机制，锁定不因工具面差异回退）。
func TestReadToolRejectsSymlinkOutsideRoot(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("s"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "peek")
	if err := os.Symlink(secret, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	rt := NewReadToolWithRoot(root)
	_, err := rt.Execute(context.Background(), map[string]interface{}{"file_path": link})
	if err == nil {
		t.Fatal("read through symlink outside root must be rejected")
	}
	if !errors.Is(err, sandbox.ErrSymlinkDetected) && !errors.Is(err, sandbox.ErrPathDenied) {
		t.Fatalf("want sandbox symlink/denied chain, got %v", err)
	}
}

// mklinkJunction14 用 cmd mklink /J 建目录联接（无需特权，Windows 专测）。
func mklinkJunction14(t *testing.T, link, target string) error {
	t.Helper()
	_, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
	return err
}

func goos14() string { return runtime.GOOS }

// TestWriteToolRejectsJunctionWrite 票 14 / GB-305 Windows 形态：workdir 内
// 目录联接段（路径文本不含保护名）指向 workdir 外目录，写穿由句柄面逐段
// reparse 复检拒绝（junction 是 Lstat ModeSymlink 盲区，reparse 判定覆盖）。
func TestWriteToolRejectsJunctionWrite(t *testing.T) {
	if goos14() != "windows" {
		t.Skip("junction is windows-only")
	}
	root := t.TempDir()
	outside := t.TempDir()
	if err := mklinkJunction14(t, filepath.Join(root, "ext"), outside); err != nil {
		t.Skipf("junction unavailable: %v", err)
	}

	rt := NewWriteToolWithRoot(root)
	_, err := rt.Execute(context.Background(), map[string]interface{}{
		"file_path": filepath.Join(root, "ext", "escape.txt"),
		"content":   "pwned",
	})
	if err == nil {
		t.Fatal("write through junction segment must be rejected")
	}
	if !errors.Is(err, sandbox.ErrSymlinkDetected) && !errors.Is(err, sandbox.ErrPathDenied) {
		t.Fatalf("want sandbox symlink/denied chain, got %v", err)
	}
	if _, serr := os.Stat(filepath.Join(outside, "escape.txt")); serr == nil {
		t.Fatal("file outside root must not be created")
	}
}
