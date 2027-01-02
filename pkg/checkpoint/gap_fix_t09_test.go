package checkpoint

// 票 09（gap-fix）：checkpoint 写序/完整性/Restore 越界单测。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// #10：meta 条目含 ../escape 越界路径 → Restore 跳过且不动 workdir 外文件。
func TestRestoreSkipsOutOfWorkdirEntry(t *testing.T) {
	store := t.TempDir()
	work := t.TempDir()
	outside := t.TempDir()
	m := NewManagerWithWorkdir(store, work)

	file := filepath.Join(work, "a.txt")
	writeFile(t, file, "v1")
	snap, err := m.Create("s1", []string{file}, "snap")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// 篡改 meta：注入越界条目（绕过 hash 只为构造越界场景，hash 单独测）。
	metaPath := filepath.Join(store, sanitizeSession("s1"), "000001", "meta.json")
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatalf("read meta: %v", err)
	}
	var rec snapshotRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	rec.EntriesHash = "" // 关掉 hash 校验，专注路径白名单
	rec.Entries = append(rec.Entries, entry{Path: filepath.Join(outside, "victim.txt"), Copy: rec.Entries[0].Copy, Mode: 0o644})
	sealed, _ := json.MarshalIndent(rec, "", "  ")
	if err := os.WriteFile(metaPath, sealed, 0o644); err != nil {
		t.Fatalf("write meta: %v", err)
	}

	// workdir 外预置受害文件（Restore 中 Deleted 分支本会删除它）。
	victim := filepath.Join(outside, "victim.txt")
	writeFile(t, victim, "do-not-touch")

	if _, err := m.Restore("s1", snap.ID); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if got := readFile(t, victim); got != "do-not-touch" {
		t.Fatalf("out-of-workdir file was modified: %q", got)
	}
	if got := readFile(t, file); got != "v1" {
		t.Fatalf("in-workdir file should be restored, got %q", got)
	}
}

// #10/#19：篡改 entries（hash 不匹配）→ Restore 报错拒绝。
func TestRestoreRejectsTamperedEntriesHash(t *testing.T) {
	store := t.TempDir()
	work := t.TempDir()
	m := NewManagerWithWorkdir(store, work)

	file := filepath.Join(work, "a.txt")
	writeFile(t, file, "v1")
	snap, err := m.Create("s1", []string{file}, "snap")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	metaPath := filepath.Join(store, sanitizeSession("s1"), "000001", "meta.json")
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatalf("read meta: %v", err)
	}
	var rec snapshotRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	// 篡改条目路径（模拟注入越界路径），hash 保持原值 → 校验必须失败。
	rec.Entries[0].Path = filepath.Join(work, "b.txt")
	sealed, _ := json.MarshalIndent(rec, "", "  ")
	if err := os.WriteFile(metaPath, sealed, 0o644); err != nil {
		t.Fatalf("write meta: %v", err)
	}

	if _, err := m.Restore("s1", snap.ID); err == nil {
		t.Fatal("expected integrity check failure on tampered meta")
	} else if !strings.Contains(err.Error(), "integrity") {
		t.Fatalf("expected integrity error, got %v", err)
	}
}

// #18：Create 中途失败不留半快照。目录条目会进 Skipped（成功语义），
// 注入失败用「no snapshotable files」分支：空文件名清单走不了（前置校验），
// 这里以「meta 写入失败」构造中途失败——预置同名文件占位 snapDir，使
// MkdirAll 失败，断言不留半建目录。
func TestCreateFailureLeavesNoHalfSnapshot(t *testing.T) {
	store := t.TempDir()
	work := t.TempDir()
	m := NewManagerWithWorkdir(store, work)

	file := filepath.Join(work, "a.txt")
	writeFile(t, file, "v1")

	// 第一次 Create 成功，占住 id=1。
	if _, err := m.Create("s-half", []string{file}, "snap1"); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// 让下一个 id=2 的 snapDir 路径无法创建：预置同名普通文件。
	blocker := filepath.Join(store, sanitizeSession("s-half"), "000002")
	writeFile(t, blocker, "not a dir")

	if _, err := m.Create("s-half", []string{file}, "snap2"); err == nil {
		t.Fatal("expected Create to fail when snapDir cannot be created")
	}
	ids, _ := m.listIDs(sanitizeSession("s-half"))
	for _, id := range ids {
		if id != 1 {
			t.Fatalf("expected only snapshot 1 to remain, got %v", ids)
		}
	}
}

// #19：并发 captureEntry 同内容共享拷贝，O_EXCL 下不报错、内容正确。
func TestCaptureEntryOExclConcurrent(t *testing.T) {
	store := t.TempDir()
	work := t.TempDir()
	m := NewManagerWithWorkdir(store, work)
	file := filepath.Join(work, "a.txt")
	writeFile(t, file, "same content")

	metaDir := filepath.Join(store, sanitizeSession("s-oexcl"), "000001", "files")
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	done := make(chan bool, 2)
	for i := 0; i < 2; i++ {
		go func() {
			e, skipped := m.captureEntry(metaDir, file)
			done <- !skipped && e.Copy != ""
		}()
	}
	for i := 0; i < 2; i++ {
		if ok := <-done; !ok {
			t.Fatal("captureEntry should succeed concurrently")
		}
	}
}
