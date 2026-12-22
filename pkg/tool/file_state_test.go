package tool

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestFileStateGuardRequiresRead(t *testing.T) {
	state := NewFileState()
	path := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(path, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	err := state.Guard(path)
	if err == nil || !strings.Contains(err.Error(), "has not been read yet") {
		t.Fatalf("expected unread rejection, got %v", err)
	}

	fp, err := fingerprintOf(path)
	if err != nil {
		t.Fatal(err)
	}
	state.Observe(path, fp, true)
	if err := state.Guard(path); err != nil {
		t.Fatalf("expected guard to pass after full read: %v", err)
	}
}

func TestFileStateGuardRejectsPartialRead(t *testing.T) {
	state := NewFileState()
	path := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(path, []byte("line1\nline2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fp, err := fingerprintOf(path)
	if err != nil {
		t.Fatal(err)
	}
	state.Observe(path, fp, false)
	err = state.Guard(path)
	if err == nil || !strings.Contains(err.Error(), "partially read") {
		t.Fatalf("expected partial-read rejection, got %v", err)
	}
}

func TestFileStateGuardDetectsExternalModification(t *testing.T) {
	state := NewFileState()
	path := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(path, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	fp, err := fingerprintOf(path)
	if err != nil {
		t.Fatal(err)
	}
	state.Observe(path, fp, true)

	// 外部修改（linter/用户）：size 变化必然触发 stale。
	if err := os.WriteFile(path, []byte("v2-changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	err = state.Guard(path)
	if err == nil || !strings.Contains(err.Error(), "modified since read") {
		t.Fatalf("expected stale rejection, got %v", err)
	}
}

func TestFileStateNilSafe(t *testing.T) {
	var state *FileState
	if err := state.Guard("any"); err != nil {
		t.Fatalf("nil state must skip guard: %v", err)
	}
	state.Observe("any", FileFingerprint{}, true)
	called := false
	if err := state.WithLock("any", func() error { called = true; return nil }); err != nil || !called {
		t.Fatalf("nil state WithLock must run fn directly: %v", err)
	}
	if FileStateFromContext(context.Background()) != nil {
		t.Fatal("expected nil state from bare context")
	}
	if FileStateFromContext(nil) != nil {
		t.Fatal("expected nil state from nil context")
	}
}

func TestFileStateContextRoundTrip(t *testing.T) {
	state := NewFileState()
	ctx := WithFileState(context.Background(), state)
	if FileStateFromContext(ctx) != state {
		t.Fatal("expected state round-trip through context")
	}
}

func TestFileStateWithLockSerializes(t *testing.T) {
	state := NewFileState()
	path := filepath.Join(t.TempDir(), "a.txt")
	counter := 0
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = state.WithLock(path, func() error {
				counter++
				return nil
			})
		}()
	}
	wg.Wait()
	if counter != 8 {
		t.Fatalf("expected all closures to run, got %d", counter)
	}
}

// TestFileStateStaleFiles StaleFiles 列出"已观察但磁盘已变"的文件：外部
// 改动与删除均算 stale，未观察文件与比对错误不列入——runtime 据此在 bash
// 执行前后 diff 出"本次命令改了哪些已读文件"。
func TestFileStateStaleFiles(t *testing.T) {
	state := NewFileState()
	path := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(path, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	fp, err := fingerprintOf(path)
	if err != nil {
		t.Fatal(err)
	}
	state.Observe(path, fp, true)

	// 未改动：无 stale。
	if got := state.StaleFiles(); len(got) != 0 {
		t.Fatalf("expected no stale files, got %v", got)
	}

	// 外部改动：列入 stale。
	if err := os.WriteFile(path, []byte("v2-changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := state.StaleFiles()
	if len(got) != 1 || got[0] != path {
		t.Fatalf("expected [%s], got %v", path, got)
	}

	// 未观察的文件不列入。
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), "b.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := state.StaleFiles(); len(got) != 1 {
		t.Fatalf("expected unobserved files excluded, got %v", got)
	}

	// 文件被删除：也算 stale（模型缓存的更旧了）。
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	got = state.StaleFiles()
	if len(got) != 1 || got[0] != path {
		t.Fatalf("expected deleted file stale, got %v", got)
	}

	// nil 安全。
	var nilState *FileState
	if got := nilState.StaleFiles(); got != nil {
		t.Fatalf("nil state must return nil, got %v", got)
	}
}

// ---------- 票 02：Read 复用桩的视图记录与命中判定 ----------

// ObserveRead 记录的视图：同参数 + 指纹一致才命中；换 offset/limit、指纹
// 变化（外部改动）、部分视图（fullRead=false）都不命中。
func TestFileStateReadReuseHit(t *testing.T) {
	state := NewFileState()
	path := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(path, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	fp, err := fingerprintOf(path)
	if err != nil {
		t.Fatal(err)
	}
	state.ObserveRead(path, fp, true, 1, 0)

	if !state.ReadReuseHit(path, fp, 1, 0) {
		t.Fatal("expected reuse hit for identical view params and fingerprint")
	}
	if state.ReadReuseHit(path, fp, 2, 0) {
		t.Fatal("different offset must not hit")
	}
	if state.ReadReuseHit(path, fp, 1, 5) {
		t.Fatal("different limit must not hit")
	}

	// 外部改动（size 变化必触发）：指纹不一致不命中。
	if err := os.WriteFile(path, []byte("v2-changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	fp2, err := fingerprintOf(path)
	if err != nil {
		t.Fatal(err)
	}
	if state.ReadReuseHit(path, fp2, 1, 0) {
		t.Fatal("changed fingerprint must not hit")
	}

	// 部分视图不参与去重：模型没看全，桩会骗它"已看过"。
	state.ObserveRead(path, fp2, false, 1, 0)
	if state.ReadReuseHit(path, fp2, 1, 0) {
		t.Fatal("partial view must never hit")
	}
}

// edit/write 走 Observe 记录守卫指纹，来源不是 read：无论参数如何都不命中
// 复用桩（写后内容模型未必看过，视图必须只信 Read 来源）。
func TestFileStateObserveNotEligibleForReuse(t *testing.T) {
	state := NewFileState()
	path := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(path, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	fp, err := fingerprintOf(path)
	if err != nil {
		t.Fatal(err)
	}
	state.Observe(path, fp, true)
	if state.ReadReuseHit(path, fp, 1, 0) {
		t.Fatal("edit/write recorded view must not hit reuse stub")
	}
	if state.ReadReuseHit(path, fp, 0, 0) {
		t.Fatal("edit/write recorded view must not hit even with zero view params")
	}
}

// nil 安全：nil 状态表永不命中、ObserveRead 不 panic。
func TestFileStateReadReuseNilSafe(t *testing.T) {
	var state *FileState
	if state.ReadReuseHit("any", FileFingerprint{}, 1, 0) {
		t.Fatal("nil state must never hit")
	}
	state.ObserveRead("any", FileFingerprint{}, true, 1, 0)
}
