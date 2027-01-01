package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestOpenValidatedCreateNewFile 票 02-b：create=true 排他创建新文件，句柄可写。
func TestOpenValidatedCreateNewFile(t *testing.T) {
	root := t.TempDir()
	policy := NewFileSystemAllowList(root)
	target := filepath.Join(root, "new.txt")
	f, err := policy.OpenValidatedCreate(target, true)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := f.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	f.Close()
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "hello" {
		t.Fatalf("content mismatch: %q err=%v", got, err)
	}
}

// TestOpenValidatedCreateExclusive 票 02-b：create=true 目标已存在必须拒绝
// （O_EXCL/CREATE_NEW 语义），防覆盖写跟随被换出的 symlink。
func TestOpenValidatedCreateExclusive(t *testing.T) {
	root := t.TempDir()
	policy := NewFileSystemAllowList(root)
	target := filepath.Join(root, "exists.txt")
	if err := os.WriteFile(target, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := policy.OpenValidatedCreate(target, true)
	if err == nil {
		t.Fatal("create on existing target must fail")
	}
	if !errors.Is(err, ErrPathDenied) {
		t.Fatalf("want ErrPathDenied, got %v", err)
	}
}

// TestOpenValidatedCreateOverwrite 票 02-b：create=false 以写访问打开既有文件。
func TestOpenValidatedCreateOverwrite(t *testing.T) {
	root := t.TempDir()
	policy := NewFileSystemAllowList(root)
	target := filepath.Join(root, "exists.txt")
	if err := os.WriteFile(target, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := policy.OpenValidatedCreate(target, false)
	if err != nil {
		t.Fatalf("open for write: %v", err)
	}
	defer f.Close()
	if _, err := f.WriteAt([]byte("new"), 0); err != nil {
		t.Fatal(err)
	}
}

// TestOpenValidatedCreateOutsideAllowlist 票 02-b：allowlist 外创建拒绝。
func TestOpenValidatedCreateOutsideAllowlist(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	policy := NewFileSystemAllowList(root)
	_, err := policy.OpenValidatedCreate(filepath.Join(outside, "x.txt"), true)
	if !errors.Is(err, ErrPathDenied) {
		t.Fatalf("want ErrPathDenied, got %v", err)
	}
}

// TestRenameValidatedTargetSymlink 票 02-b / W3：rename 目标在 Validate 后被
// 换成指向 allowlist 外的 symlink 时拒绝（os.Rename 不再跟随）。
func TestRenameValidatedTargetSymlink(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	policy := NewFileSystemAllowList(root)
	tmp := filepath.Join(root, ".victim.txt.tmp")
	if err := os.WriteFile(tmp, []byte("payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(root, "victim.txt")
	if err := os.WriteFile(victim, []byte("innocent"), 0o644); err != nil {
		t.Fatal(err)
	}
	// T1：攻击者在「Validate 后、rename 前」把目标换成 symlink。
	if err := os.Remove(victim); err != nil {
		t.Fatal(err)
	}
	if err := makeSymlinkForTest(t, victim, secret); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if err := policy.RenameValidated(tmp, victim); err == nil {
		t.Fatal("rename into symlink target must be rejected")
	} else if !errors.Is(err, ErrSymlinkDetected) {
		t.Fatalf("want ErrSymlinkDetected, got %v", err)
	}
	// symlink 未被穿透：secret 未被覆盖。
	got, err := os.ReadFile(secret)
	if err != nil || string(got) != "secret" {
		t.Fatalf("secret must be untouched, got %q err=%v", got, err)
	}
}

// TestRenameValidatedNormal 票 02-b：无竞态下正常 rename 不受影响。
func TestRenameValidatedNormal(t *testing.T) {
	root := t.TempDir()
	policy := NewFileSystemAllowList(root)
	src := filepath.Join(root, "a.tmp")
	dst := filepath.Join(root, "a.txt")
	if err := os.WriteFile(src, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := policy.RenameValidated(src, dst); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if _, err := os.Stat(dst); err != nil {
		t.Fatal(err)
	}
}

// TestRenameValidatedOutsideTarget 票 02-b：rename 目标在 allowlist 外拒绝。
func TestRenameValidatedOutsideTarget(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	policy := NewFileSystemAllowList(root)
	src := filepath.Join(root, "a.tmp")
	if err := os.WriteFile(src, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := policy.RenameValidated(src, filepath.Join(outside, "esc.txt")); err == nil {
		t.Fatal("rename outside allowlist must be rejected")
	}
}

// TestAfterValidateHookInjection 票 02-b / 设计 §5.2：testAfterValidateHook
// 注入点落地——快筛通过后、打开前触发；hook 里把目标换成 symlink，
// OpenValidatedCreate 必须拒绝（旧两段式会跟随 symlink 创建逃逸文件）。
func TestAfterValidateHookInjection(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("s"), 0o644); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(root, "victim.txt")
	policy := NewFileSystemAllowList(root)
	// 前置：目标不存在时 create 成功且句柄可写（随后关闭，不占句柄）。
	f, err := policy.OpenValidatedCreate(victim, true)
	if err != nil {
		t.Fatalf("precondition create failed: %v", err)
	}
	f.Close()
	prev := testAfterValidateHook
	testAfterValidateHook = func(p string) {
		if p == victim {
			_ = os.Remove(victim)
			_ = os.Symlink(filepath.Join(outside, "secret.txt"), victim)
		}
	}
	defer func() { testAfterValidateHook = prev }()
	_, swapErr := policy.OpenValidatedCreate(victim, false)
	if swapErr == nil {
		t.Fatal("hook-swapped symlink must be rejected")
	}
	if !errors.Is(swapErr, ErrSymlinkDetected) && !errors.Is(swapErr, ErrPathDenied) {
		t.Fatalf("unexpected error: %v", swapErr)
	}
}

// TestValidateErrorClassificationErrorsIs 票 02-b（02-a 残留 2）：Validate/
// OpenValidated 错误分类不再依赖字符串匹配——resolver 错误经 errors.Is 链
// 正确映射 sentinel（allowlist 外路径验证 ErrPathDenied 不被误分类）。
func TestValidateErrorClassificationErrorsIs(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	policy := NewFileSystemAllowList(root)
	if err := policy.Validate(filepath.Join(outside, "x")); !errors.Is(err, ErrPathDenied) {
		t.Fatalf("want ErrPathDenied, got %v", err)
	}
}
