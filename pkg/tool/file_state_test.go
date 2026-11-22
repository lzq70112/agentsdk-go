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
