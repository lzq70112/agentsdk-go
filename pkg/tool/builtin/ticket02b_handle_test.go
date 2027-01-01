package toolbuiltin

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// TestReadToolHandleBasedRead 票 02-b：read 工具经 OpenValidated 句柄读取，
// 内容与落盘一致（句柄面生效：allowlist 内正常读不受影响）。
func TestReadToolHandleBasedRead(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	rt := NewReadToolWithRoot(root)
	res, err := rt.Execute(context.Background(), map[string]interface{}{"file_path": "a.txt"})
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !strings.Contains(res.Output, "hello") {
		t.Fatalf("content mismatch: %q", res.Output)
	}
}

// TestReadToolHandleRejectsOutside 票 02-b：句柄面下 allowlist 外读取被拒，
// 错误可 errors.Is 判定 ErrPathDenied（统一拒绝码链路的前提）。
func TestReadToolHandleRejectsOutside(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("s"), 0o644); err != nil {
		t.Fatal(err)
	}
	rt := NewReadToolWithRoot(root)
	_, err := rt.Execute(context.Background(), map[string]interface{}{"file_path": filepath.Join(outside, "secret.txt")})
	if err == nil {
		t.Fatal("outside read must be rejected")
	}
	if !errors.Is(err, sandbox.ErrPathDenied) {
		t.Fatalf("want ErrPathDenied, got %v", err)
	}
}

// TestWriteToolHandleBasedWrite 票 02-b：write 工具经 CreateValidatedPolicy
// 句柄化 temp+rename（W3 收口），新建与覆盖语义不变、权限保留。
func TestWriteToolHandleBasedWrite(t *testing.T) {
	root := t.TempDir()
	wt := NewWriteToolWithRoot(root)
	res, err := wt.Execute(context.Background(), map[string]interface{}{
		"file_path": "sub/new.txt",
		"content":   "payload",
	})
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(root, "sub", "new.txt"))
	if err != nil || string(got) != "payload" {
		t.Fatalf("content mismatch: %q err=%v", got, err)
	}
	_ = res
	// 覆盖写路径（RenameValidated 的 rename 覆盖分支）。
	if _, err := wt.Execute(context.Background(), map[string]interface{}{
		"file_path": "sub/new.txt",
		"content":   "payload2",
	}); err != nil {
		t.Fatalf("overwrite: %v", err)
	}
	got, err = os.ReadFile(filepath.Join(root, "sub", "new.txt"))
	if err != nil || string(got) != "payload2" {
		t.Fatalf("overwrite mismatch: %q err=%v", got, err)
	}
	// temp 清理：同目录不残留 .*.tmp。
	entries, err := os.ReadDir(filepath.Join(root, "sub"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("temp file leaked: %s", e.Name())
		}
	}
}

// TestEditToolHandleBasedCycle 票 02-b：edit 工具 read-modify-write 全程走
// 句柄面（readFile 句柄读 + writeFile 句柄化原子写），编辑语义不变。
func TestEditToolHandleBasedCycle(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("hello world\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	et := NewEditToolWithRoot(root)
	if _, err := et.Execute(context.Background(), map[string]interface{}{
		"file_path":  "a.txt",
		"old_string": "hello",
		"new_string": "goodbye",
	}); err != nil {
		t.Fatalf("edit: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(root, "a.txt"))
	if err != nil || string(got) != "goodbye world\n" {
		t.Fatalf("content mismatch: %q err=%v", got, err)
	}
}

// TestGrepToolSearchFileHandleBased 票 02-b：grep_search 单文件读取走
// OpenValidated 句柄，allowlist 内命中不受影响。
func TestGrepToolSearchFileHandleBased(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("needle in haystack\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gt := NewGrepToolWithSandbox(root, sandbox.NewFileSystemAllowList(root))
	res, err := gt.Execute(context.Background(), map[string]interface{}{
		"pattern": "needle",
		"path":    root,
	})
	if err != nil {
		t.Fatalf("grep: %v", err)
	}
	if !strings.Contains(res.Output, "a.txt") {
		t.Fatalf("match missing: %q", res.Output)
	}
}

// TestNotebookEditHandleBasedRead 票 02-b：notebook_edit 读取分支走句柄面。
func TestNotebookEditHandleBasedRead(t *testing.T) {
	root := t.TempDir()
	nb := `{"cells":[{"cell_type":"code","id":"c1","source":["x=1"],"metadata":{},"outputs":[]}],"metadata":{},"nbformat":4,"nbformat_minor":5}`
	if err := os.WriteFile(filepath.Join(root, "n.ipynb"), []byte(nb), 0o644); err != nil {
		t.Fatal(err)
	}
	nt := NewNotebookEditToolWithRoot(root)
	res, err := nt.Execute(context.Background(), map[string]interface{}{
		"notebook_path": "n.ipynb",
		"cell_id":       "c1",
		"edit_mode":     "replace",
		"new_source":    "x=2",
	})
	if err != nil {
		t.Fatalf("notebook edit: %v", err)
	}
	_ = res
	got, err := os.ReadFile(filepath.Join(root, "n.ipynb"))
	if err != nil || !strings.Contains(string(got), "x=2") {
		t.Fatalf("edit not applied: %q err=%v", got, err)
	}
}

// TestFileStateInteractionUnchanged 票 02-b：句柄化不改变 FileState 守卫
// （未读即写仍被拒）——安全语义不因切换打开方式放宽。
func TestFileStateInteractionUnchanged(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("one\ntwo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	et := NewEditToolWithRoot(root)
	state := tool.NewFileState()
	ctx := tool.WithFileState(context.Background(), state)
	_, err := et.Execute(ctx, map[string]interface{}{
		"file_path":  "a.txt",
		"old_string": "one",
		"new_string": "1",
	})
	if err == nil {
		t.Fatal("edit without prior read must be rejected")
	}
}
