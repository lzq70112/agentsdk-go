package checkpoint

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newTestManager(t *testing.T) (*Manager, string) {
	t.Helper()
	store := t.TempDir()
	work := t.TempDir()
	return NewManager(store), work
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

// 核心验收（票 05-②）：编辑→快照→再编辑→rewind→文件内容恢复为快照时点。
func TestCreateAndRestoreRollsFileBack(t *testing.T) {
	m, work := newTestManager(t)
	file := filepath.Join(work, "a.txt")
	writeFile(t, file, "v1")

	snap, err := m.Create("s1", []string{file}, "before edit")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if snap.ID != 1 {
		t.Fatalf("first snapshot ID = %d, want 1", snap.ID)
	}

	writeFile(t, file, "v2")
	if got := readFile(t, file); got != "v2" {
		t.Fatalf("precondition: file should be v2, got %q", got)
	}

	if _, err := m.Restore("s1", snap.ID); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if got := readFile(t, file); got != "v1" {
		t.Fatalf("after rewind file = %q, want v1", got)
	}
}

// 快照不 copy 就不可能恢复 v1：防"记录路径但没存内容"的假快照。
func TestSnapshotContentIsCopiedNotReferenced(t *testing.T) {
	m, work := newTestManager(t)
	file := filepath.Join(work, "a.txt")
	writeFile(t, file, "original")
	if _, err := m.Create("s1", []string{file}, "snap"); err != nil {
		t.Fatalf("Create: %v", err)
	}
	writeFile(t, file, "mutated")
	// 原文件被改后 rewind 仍须恢复快照时点内容（内容已复制进快照库）。
	if _, err := m.Restore("s1", 1); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if got := readFile(t, file); got != "original" {
		t.Fatalf("file = %q, want original", got)
	}
}

// rewind 删除快照后新建的文件：快照时不存在（记录 deleted）的路径恢复时删除。
func TestRestoreDeletesFilesCreatedAfterSnapshot(t *testing.T) {
	m, work := newTestManager(t)
	file := filepath.Join(work, "a.txt")
	writeFile(t, file, "v1")
	if _, err := m.Create("s1", []string{file}, "snap"); err != nil {
		t.Fatalf("Create: %v", err)
	}
	created := filepath.Join(work, "new.txt")
	// 第二次快照时 new.txt 尚不存在（记录 deleted），随后创建，rewind 到该快照须删除。
	if _, err := m.Create("s1", []string{file, created}, "snap2"); err != nil {
		t.Fatalf("Create 2: %v", err)
	}
	writeFile(t, created, "junk")
	if _, err := m.Restore("s1", 2); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if _, err := os.Stat(created); !os.IsNotExist(err) {
		t.Fatalf("file created after snapshot should be removed, stat err=%v", err)
	}
}

// Restore 移除目标之后的快照（对齐 gocode Restore 语义：rewind 到 N，N 之后作废）。
func TestRestoreDropsLaterSnapshots(t *testing.T) {
	m, work := newTestManager(t)
	file := filepath.Join(work, "a.txt")
	writeFile(t, file, "v1")
	if _, err := m.Create("s1", []string{file}, "one"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, file, "v2")
	if _, err := m.Create("s1", []string{file}, "two"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Restore("s1", 1); err != nil {
		t.Fatal(err)
	}
	snaps, err := m.List("s1")
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 1 || snaps[0].ID != 1 {
		t.Fatalf("after rewind snapshots = %+v, want only ID 1", snaps)
	}
	// 回退后继续新建快照从 ID 2 重新计数（生命周期连续）。
	writeFile(t, file, "v3")
	snap, err := m.Create("s1", []string{file}, "three")
	if err != nil {
		t.Fatal(err)
	}
	if snap.ID != 2 {
		t.Fatalf("new snapshot after rewind ID = %d, want 2", snap.ID)
	}
}

// 保留最近 N 个快照（票 05-①：上限 100，测试用小上限验证淘汰方向）。
func TestCreateEvictsOldestBeyondLimit(t *testing.T) {
	m, work := newTestManager(t)
	m.maxCount = 3
	file := filepath.Join(work, "a.txt")
	writeFile(t, file, "v")
	for i := 0; i < 5; i++ {
		if _, err := m.Create("s1", []string{file}, "snap"); err != nil {
			t.Fatal(err)
		}
	}
	snaps, err := m.List("s1")
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 3 {
		t.Fatalf("snapshots kept = %d, want 3", len(snaps))
	}
	if snaps[0].ID != 3 {
		t.Fatalf("oldest kept ID = %d, want 3 (2 oldest evicted)", snaps[0].ID)
	}
}

// 大文件跳过不快照（票 05-③ 对照官方限制：大文件不进快照），并在 Skipped 报告。
func TestCreateSkipsOversizedFile(t *testing.T) {
	m, work := newTestManager(t)
	m.maxFileBytes = 16
	big := filepath.Join(work, "big.bin")
	writeFile(t, big, "0123456789abcdef0123456789") // 26 bytes > 16
	small := filepath.Join(work, "small.txt")
	writeFile(t, small, "ok")
	snap, err := m.Create("s1", []string{big, small}, "mix")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if len(snap.Skipped) != 1 || filepath.Base(snap.Skipped[0]) != "big.bin" {
		t.Fatalf("Skipped = %v, want big.bin", snap.Skipped)
	}
	// rewind 只恢复 small，big 保持快照后内容不回滚。
	writeFile(t, small, "changed")
	if _, err := m.Restore("s1", snap.ID); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, small); got != "ok" {
		t.Fatalf("small = %q, want ok", got)
	}
	if got := readFile(t, big); got != "0123456789abcdef0123456789" {
		t.Fatalf("big should be untouched by rewind, got %q", got)
	}
}

// 二进制文件跳过（官方限制：二进制文件不进快照）。
func TestCreateSkipsBinaryFile(t *testing.T) {
	m, work := newTestManager(t)
	bin := filepath.Join(work, "data.bin")
	if err := os.WriteFile(bin, []byte{0x00, 0x01, 0xFF, 0xFE}, 0o644); err != nil {
		t.Fatal(err)
	}
	snap, err := m.Create("s1", []string{bin}, "bin")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if len(snap.Skipped) != 1 {
		t.Fatalf("Skipped = %v, want 1 binary skip", snap.Skipped)
	}
}

// 会话隔离：不同 session 的快照互不可见、互不影响。
func TestSessionsAreIsolated(t *testing.T) {
	m, work := newTestManager(t)
	file := filepath.Join(work, "a.txt")
	writeFile(t, file, "v1")
	if _, err := m.Create("s1", []string{file}, "s1snap"); err != nil {
		t.Fatal(err)
	}
	snaps, err := m.List("s2")
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 0 {
		t.Fatalf("s2 should see no snapshots, got %d", len(snaps))
	}
	if _, err := m.Restore("s2", 1); err == nil {
		t.Fatal("Restore on foreign session should fail")
	}
}

// Cleanup 清空会话全部快照（会话终止时调用，防快照库无限增长）。
func TestCleanupRemovesAllSnapshots(t *testing.T) {
	m, work := newTestManager(t)
	file := filepath.Join(work, "a.txt")
	writeFile(t, file, "v1")
	if _, err := m.Create("s1", []string{file}, "one"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Create("s1", []string{file}, "two"); err != nil {
		t.Fatal(err)
	}
	if err := m.Cleanup("s1"); err != nil {
		t.Fatal(err)
	}
	snaps, err := m.List("s1")
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 0 {
		t.Fatalf("after Cleanup snapshots = %d, want 0", len(snaps))
	}
}

// 空文件清单不建空快照（对齐 gocode：no files specified 报错）。
func TestCreateWithNoFilesFails(t *testing.T) {
	m, _ := newTestManager(t)
	if _, err := m.Create("s1", nil, "empty"); err == nil {
		t.Fatal("Create with no files should fail")
	}
}

// P0 回炉（E2E 验收发现）：`ui:2e1630c50c14658c` 这类含 `:` 的会话 ID
// （admin UI 全部会话）在 Windows 上 `:` 非法，mkdir 直接报 "The directory
// name is invalid"，导致写前快照永远生成不出来、rewind 不可用。白名单收敛
// 后必须能 Create/List/Rewind 全链路，且真实落盘（非 skip）。
func TestColonSessionIDSnapshotAndRewind(t *testing.T) {
	m, work := newTestManager(t)
	f := filepath.Join(work, "a.txt")
	writeFile(t, f, "v1")

	if _, err := m.Create("ui:2e1630c50c14658c", []string{f}, "snap1"); err != nil {
		t.Fatalf("Create with colon session id: %v", err)
	}
	writeFile(t, f, "v2")
	snap2, err := m.Create("ui:2e1630c50c14658c", []string{f}, "snap2")
	if err != nil {
		t.Fatalf("Create #2: %v", err)
	}
	if snap2 == nil || len(snap2.Skipped) != 0 {
		t.Fatalf("snapshot skipped = %+v, want empty (file must actually be captured)", snap2)
	}

	if _, err := m.Restore("ui:2e1630c50c14658c", snap2.ID); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if got := readFile(t, f); got != "v2" {
		t.Fatalf("after restore = %q, want v2", got)
	}
}

// 碰撞防护：不同原 ID 收敛出的目录名必须不同（"ui:1" 与 "ui_1" 若同目录，
// 两个会话的快照会互相可见并串台）；收敛结果必须是安全字符的不动点。
func TestSanitizeSessionNoCollision(t *testing.T) {
	a := sanitizeSession("ui:1")
	b := sanitizeSession("ui_1")
	if a == b {
		t.Fatalf("sanitizeSession collision: %q vs %q", a, b)
	}
	if sanitizeSession(a) != a {
		t.Fatalf("sanitized id %q must be a fixpoint, got %q", a, sanitizeSession(a))
	}
	for _, id := range []string{`a<b>c:d"e|f?g*h`, "x/y", "x\\y", "..", ".", "", "  "} {
		got := sanitizeSession(id)
		for _, r := range got {
			if strings.ContainsRune(`<>:"/\|?*`, r) {
				t.Fatalf("sanitizeSession(%q) = %q still contains illegal %q", id, got, r)
			}
		}
	}
	if sanitizeSession("..") != "" || sanitizeSession("") != "" || sanitizeSession("  ") != "" {
		t.Fatal("empty/dot ids must sanitize to empty")
	}
}
