package tool

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// TestFileStateGuardEditRequiresRead GuardEdit 的未读拒绝与读后放行：无 entry
// 时拒绝（原文案）；CommitWrite 提交写后状态（fullRead 视图）后放行。
func TestFileStateGuardEditRequiresRead(t *testing.T) {
	t.Parallel()

	state := NewFileState()
	path := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(path, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	err := state.GuardEdit(path, 1, 1)
	if err == nil || !strings.Contains(err.Error(), "has not been read yet") {
		t.Fatalf("expected unread rejection, got %v", err)
	}

	fp, err := fingerprintOf(path)
	if err != nil {
		t.Fatal(err)
	}
	state.CommitWrite(path, fp, 1)
	if err := state.GuardEdit(path, 1, 1); err != nil {
		t.Fatalf("expected guard to pass after full write: %v", err)
	}
}

// TestFileStateGuardEditRangeCoverage 区间守卫的核心语义（票 03）：部分读后，
// 已读区间内的命中放行（编辑资格可累加），未读区间内的命中拒绝且错误文案
// 携带命中行号与已读区间列表；fullRead 视图对任意命中放行。
func TestFileStateGuardEditRangeCoverage(t *testing.T) {
	t.Parallel()

	state := NewFileState()
	path := filepath.Join(t.TempDir(), "big.txt")
	content := strings.Repeat("line\n", 10)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	fp, err := fingerprintOf(path)
	if err != nil {
		t.Fatal(err)
	}
	// 模拟分段读 [1,2] 与 [6,8]（指纹一致的两次部分读，资格累加）。
	state.ObserveRead(path, fp, false, 1, 2, 1, 2, 11)
	state.ObserveRead(path, fp, false, 6, 3, 6, 8, 11)

	// 已读区间内：放行。
	if err := state.GuardEdit(path, 1, 2); err != nil {
		t.Fatalf("hit inside read range must pass: %v", err)
	}
	if err := state.GuardEdit(path, 7, 8); err != nil {
		t.Fatalf("hit inside second read range must pass: %v", err)
	}
	// 未读区间（行 3-5）：拒绝，文案含命中行号与已读区间列表。
	err = state.GuardEdit(path, 3, 5)
	if err == nil || !strings.Contains(err.Error(), "editing lines 3-5") ||
		!strings.Contains(err.Error(), "1-2, 6-8") ||
		!strings.Contains(err.Error(), "read the target range before editing") {
		t.Fatalf("expected range-guard error with hit lines and read ranges, got %v", err)
	}
	// 跨缺口命中（行 2-6 横跨未读的 3-5）：拒绝。
	if err := state.GuardEdit(path, 2, 6); err == nil {
		t.Fatal("hit spanning an unread gap must be rejected")
	}
	// 单行命中文案形态。
	err = state.GuardEdit(path, 4, 4)
	if err == nil || !strings.Contains(err.Error(), "editing line 4 but read ranges are 1-2, 6-8") {
		t.Fatalf("expected single-line range-guard error, got %v", err)
	}

	// fullRead 视图（单次读全）对任意命中放行，区间集合为空也放行。
	state.ObserveRead(path, fp, true, 1, 0, 1, 11, 11)
	if err := state.GuardEdit(path, 1, 11); err != nil {
		t.Fatalf("fullRead view must pass any hit: %v", err)
	}
}

// TestFileStateGuardEditStale 指纹 stale（外部修改）时拒绝编辑——stale 检查
// 先于区间覆盖，错误为 stale 原文案（区间集合此时已整体作废）。
func TestFileStateGuardEditStale(t *testing.T) {
	t.Parallel()

	state := NewFileState()
	path := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(path, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	fp, err := fingerprintOf(path)
	if err != nil {
		t.Fatal(err)
	}
	state.CommitWrite(path, fp, 1)

	// 外部修改（linter/用户）：size 变化必然触发 stale。
	if err := os.WriteFile(path, []byte("v2-changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	err = state.GuardEdit(path, 1, 1)
	if err == nil || !strings.Contains(err.Error(), "modified since read") {
		t.Fatalf("expected stale rejection, got %v", err)
	}
}

// TestFileStateGuardWriteStates GuardWrite 的四态（票 03：读全门槛移除）：
// 从未读拒绝；读过任意区间且新鲜则成功（部分读也能覆盖写）；外部改动（stale）
// 拒绝；无任何已读记录（fullRead=false 且区间为空）拒绝。
func TestFileStateGuardWriteStates(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	state := NewFileState()

	// 从未读过：拒绝（原文案）。
	path := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := state.GuardWrite(path); err == nil || !strings.Contains(err.Error(), "has not been read yet") {
		t.Fatalf("expected unread rejection, got %v", err)
	}

	// 部分读（任意区间）+ 新鲜：通过——覆盖写不依赖旧内容全量。
	fp, err := fingerprintOf(path)
	if err != nil {
		t.Fatal(err)
	}
	state.ObserveRead(path, fp, false, 1, 1, 1, 1, 1)
	if err := state.GuardWrite(path); err != nil {
		t.Fatalf("partial read must satisfy write guard now: %v", err)
	}

	// 读过但外部改（stale）：拒绝。
	if err := os.WriteFile(path, []byte("externally modified"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := state.GuardWrite(path); err == nil || !strings.Contains(err.Error(), "modified since read") {
		t.Fatalf("expected stale rejection, got %v", err)
	}

	// 无任何已读记录（fullRead=false 且区间为空，如空范围读）：拒绝。
	path2 := filepath.Join(dir, "b.txt")
	if err := os.WriteFile(path2, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	fp2, err := fingerprintOf(path2)
	if err != nil {
		t.Fatal(err)
	}
	state.ObserveRead(path2, fp2, false, 99, 1, 99, 98, 1)
	if err := state.GuardWrite(path2); err == nil || !strings.Contains(err.Error(), "has not been read yet") {
		t.Fatalf("expected no-read-record rejection, got %v", err)
	}
}

// TestFileStateNilSafe nil 状态表跳过全部守卫、Commit*/ObserveRead 不 panic。
func TestFileStateNilSafe(t *testing.T) {
	var state *FileState
	if err := state.GuardEdit("any", 1, 1); err != nil {
		t.Fatalf("nil state must skip edit guard: %v", err)
	}
	if err := state.GuardWrite("any"); err != nil {
		t.Fatalf("nil state must skip write guard: %v", err)
	}
	state.CommitWrite("any", FileFingerprint{}, 0)
	state.CommitEdit("any", FileFingerprint{}, 1, 1, 1)
	state.ObserveRead("any", FileFingerprint{}, true, 1, 0, 1, 1, 1)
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
	state.CommitWrite(path, fp, 1)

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

// ---------- 票 03：已读区间集合的提交与重映射 ----------

// ObserveRead 的区间合并：指纹一致的两次部分读资格累加（相邻合并）；指纹
// 变化（外部改过）时旧区间整体作废、按本次区间重建；空范围（endLine<startLine）
// 不并入也不冲掉既有区间。
func TestFileStateObserveReadMergesRanges(t *testing.T) {
	t.Parallel()

	state := NewFileState()
	path := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(path, []byte(strings.Repeat("line\n", 10)), 0o644); err != nil {
		t.Fatal(err)
	}
	fp, err := fingerprintOf(path)
	if err != nil {
		t.Fatal(err)
	}

	state.ObserveRead(path, fp, false, 1, 2, 1, 2, 11)
	state.ObserveRead(path, fp, false, 3, 2, 3, 4, 11) // 相邻：合并为 1-4
	state.ObserveRead(path, fp, false, 8, 2, 8, 9, 11) // 缺口：新段

	entry := state.entries[path]
	if got := formatLineRanges(entry.readRanges); got != "1-4, 8-9" {
		t.Fatalf("expected merged ranges 1-4, 8-9, got %s", got)
	}
	if entry.totalLines != 11 {
		t.Fatalf("expected totalLines 11, got %d", entry.totalLines)
	}

	// 空范围读（越界）：不并入、不清既有区间、指纹与视图参数照常刷新。
	state.ObserveRead(path, fp, false, 99, 1, 99, 98, 11)
	if got := formatLineRanges(state.entries[path].readRanges); got != "1-4, 8-9" {
		t.Fatalf("out-of-range read must keep existing ranges, got %s", got)
	}

	// 外部修改（指纹变化）：旧区间作废，按本次区间重建。
	if err := os.WriteFile(path, []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	fp2, err := fingerprintOf(path)
	if err != nil {
		t.Fatal(err)
	}
	state.ObserveRead(path, fp2, false, 1, 1, 1, 1, 1)
	if got := formatLineRanges(state.entries[path].readRanges); got != "1-1" {
		t.Fatalf("stale fingerprint must rebuild ranges, got %s", got)
	}
}

// CommitEdit 的区间平移（票 03）：编辑点之前不动、命中处替换为新内容区间、
// 之后按行数差平移；行数差与相交区间拆分均正确。
func TestFileStateCommitEditShiftsRanges(t *testing.T) {
	t.Parallel()

	state := NewFileState()
	path := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(path, []byte("l1\nl2\nl3\nl4\nl5\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fp, err := fingerprintOf(path)
	if err != nil {
		t.Fatal(err)
	}
	// 部分读 [1,5]（fullRead=false：模拟分段读满的情形，区间集合覆盖全文件）。
	state.ObserveRead(path, fp, false, 1, 5, 1, 5, 6)

	// 行 3（1 行）替换为 3 行：delta=+2。命中处替换为 [3,5]，之后平移。
	fpAfter := fp // 平移后指纹以写后为准，这里仅验证区间映射，指纹值不影响断言
	state.CommitEdit(path, fpAfter, 3, 3, 3)

	entry := state.entries[path]
	if got := formatLineRanges(entry.readRanges); got != "1-7" {
		t.Fatalf("expected shifted full coverage 1-7, got %s", got)
	}
	// totalLines 为 read 口径（splitFileLines 长度，末尾换行多计一个空条目）：
	// 6 + delta(2) = 8。
	if entry.totalLines != 8 {
		t.Fatalf("expected totalLines 6+2=8, got %d", entry.totalLines)
	}
}

// CommitEdit 对部分读（有缺口）的平移：编辑点前保留、后段平移、缺口保持。
func TestFileStateCommitEditShiftsWithGap(t *testing.T) {
	t.Parallel()

	state := NewFileState()
	path := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(path, []byte(strings.Repeat("l\n", 10)), 0o644); err != nil {
		t.Fatal(err)
	}
	fp, err := fingerprintOf(path)
	if err != nil {
		t.Fatal(err)
	}
	state.ObserveRead(path, fp, false, 1, 2, 1, 2, 11) // [1,2]
	state.ObserveRead(path, fp, false, 6, 2, 6, 7, 11) // [6,7]

	// 行 2（1 行）替换为 4 行：delta=+3。前段 [1,1] 保留；命中处 [2,5]；
	// 后段 [6,7] → [9,10]；缺口 [3,5]（原）→ [6,8] 保持未读。
	// [1,1] 与 [2,5] 相邻合并为 [1,5]。
	state.CommitEdit(path, fp, 2, 2, 4)

	entry := state.entries[path]
	if got := formatLineRanges(entry.readRanges); got != "1-5, 9-10" {
		t.Fatalf("expected adjacent merge into 1-5, 9-10, got %s", got)
	}

	// 守卫联动：平移后新行号 4（原行 2 的替换内容之后仍读过的区域）放行，
	// 缺口位置（新行 6-8）拒绝。
	if err := state.GuardEdit(path, 4, 5); err != nil {
		t.Fatalf("shifted range must cover new line numbers: %v", err)
	}
	if err := state.GuardEdit(path, 6, 8); err == nil {
		t.Fatal("gap must stay unread after shift")
	}
}

// CommitWrite 重置区间为全文件（模型写了全文件 = 知道全文件）；写空文件时
// 区间为空但 fullRead 置位，守卫放行。
func TestFileStateCommitWriteResetsRanges(t *testing.T) {
	t.Parallel()

	state := NewFileState()
	path := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(path, []byte("x\ny\nz\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fp, err := fingerprintOf(path)
	if err != nil {
		t.Fatal(err)
	}
	state.ObserveRead(path, fp, false, 1, 1, 1, 1, 4) // 先部分读 [1,1]
	state.CommitWrite(path, fp, 3)                    // 覆盖写 3 行

	entry := state.entries[path]
	got := formatLineRanges(entry.readRanges)
	if !entry.fullRead || got != "1-3" {
		t.Fatalf("expected full range 1-3 with fullRead, got fullRead=%v ranges=%s",
			entry.fullRead, got)
	}
	if err := state.GuardEdit(path, 1, 3); err != nil {
		t.Fatalf("post-write edit must pass: %v", err)
	}

	// 写空文件：fullRead=true、区间空，GuardWrite/GuardEdit 放行。
	empty := filepath.Join(t.TempDir(), "empty.txt")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	emptyFp, err := fingerprintOf(empty)
	if err != nil {
		t.Fatal(err)
	}
	state.CommitWrite(empty, emptyFp, 0)
	if err := state.GuardWrite(empty); err != nil {
		t.Fatalf("empty write must keep fullRead: %v", err)
	}
}

// replace_all 多命中从最后一个命中往前逐个应用：前面的 delta 平移后面已应用
// 的命中区间（最终坐标 = 新文件坐标）。
func TestFileStateCommitEditMultiHitBackToFront(t *testing.T) {
	t.Parallel()

	state := NewFileState()
	path := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(path, []byte("a\nb\nc\nd\ne\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fp, err := fingerprintOf(path)
	if err != nil {
		t.Fatal(err)
	}
	state.ObserveRead(path, fp, false, 1, 5, 1, 5, 6)

	// 两处命中（旧行 2 与行 4），各替换为 2 行（delta=+1 each）。
	// 从后往前应用：先 [4,4] → 前段[1,3] + 插入[4,5] + 后段[5,5]→[6,6]，
	// 合并为 [1,6]；再 [2,2] → 前段[1,1] + 插入[2,3] + 后段[3,6]→[4,7]，
	// 全部相邻合并为 [1,7]（改后模型已知全文件 7 行）。
	state.CommitEdit(path, fp, 4, 4, 2)
	state.CommitEdit(path, fp, 2, 2, 2)

	entry := state.entries[path]
	if got := formatLineRanges(entry.readRanges); got != "1-7" {
		t.Fatalf("expected 1-7 after multi-hit shift, got %s", got)
	}
	if entry.totalLines != 8 {
		t.Fatalf("expected totalLines 6+2=8, got %d", entry.totalLines)
	}
}

// InvalidateRanges（票 03「无法安全平移直接失效」）：区间整体作废、fullRead
// 清除，但写后指纹保持新鲜（不误报 stale）、不构成可复用 read 视图；失效后
// edit/write 均被拒并引导重读，重读后区间重建恢复。
func TestFileStateInvalidateRanges(t *testing.T) {
	t.Parallel()

	state := NewFileState()
	path := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(path, []byte("l1\nl2\nl3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fp, err := fingerprintOf(path)
	if err != nil {
		t.Fatal(err)
	}
	state.ObserveRead(path, fp, false, 1, 2, 1, 2, 4)

	// 接缝失效：保留写后（新）指纹与总行数，区间清空。
	state.InvalidateRanges(path, fp, 4)

	entry := state.entries[path]
	if len(entry.readRanges) != 0 || entry.fullRead {
		t.Fatalf("expected empty ranges and fullRead=false, got %v/%v", entry.readRanges, entry.fullRead)
	}
	if entry.sourceTool == "read" || entry.viewOffset != 0 || entry.viewLimit != 0 {
		t.Fatalf("invalidated view must not stay read-eligible: %#v", entry)
	}

	// edit 被拒：区间未覆盖文案（提示 (none)，引导重读），而非 stale 误报。
	err = state.GuardEdit(path, 1, 1)
	if err == nil || !strings.Contains(err.Error(), "read ranges are (none)") ||
		!strings.Contains(err.Error(), "read the target range before editing") {
		t.Fatalf("expected range-empty rejection after invalidation, got %v", err)
	}
	// write 同样被拒（无任何已读记录）。
	if err := state.GuardWrite(path); err == nil || !strings.Contains(err.Error(), "has not been read yet") {
		t.Fatalf("expected unread rejection from GuardWrite after invalidation, got %v", err)
	}
	// 写后指纹新鲜：不进 stale 列表；不构成可复用 read 视图。
	if got := state.StaleFiles(); len(got) != 0 {
		t.Fatalf("invalidated file must stay fresh (no stale), got %v", got)
	}
	if state.ReadReuseHit(path, fp, 1, 2) {
		t.Fatal("invalidated view must not hit reuse stub")
	}

	// 重读后区间重建，守卫恢复。
	state.ObserveRead(path, fp, false, 1, 2, 1, 2, 4)
	if err := state.GuardEdit(path, 1, 2); err != nil {
		t.Fatalf("guard must recover after re-read: %v", err)
	}
}

// ---------- 区间工具函数 ----------

func TestNormalizeLineRanges(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   []lineRange
		want string
	}{
		{"empty", nil, "(none)"},
		{"single", []lineRange{{3, 5}}, "3-5"},
		{"overlap", []lineRange{{1, 5}, {3, 8}}, "1-8"},
		{"adjacent", []lineRange{{1, 3}, {4, 6}}, "1-6"},
		{"unsorted with gap", []lineRange{{10, 12}, {1, 2}, {5, 7}}, "1-2, 5-7, 10-12"},
		{"contained", []lineRange{{1, 9}, {3, 4}}, "1-9"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatLineRanges(normalizeLineRanges(tc.in)); got != tc.want {
				t.Fatalf("normalize(%v) = %s, want %s", tc.in, got, tc.want)
			}
		})
	}
}

func TestCoverLineRange(t *testing.T) {
	t.Parallel()

	ranges := []lineRange{{1, 1800}, {3601, 4000}}
	cases := []struct {
		start, end int
		want       bool
	}{
		{1, 1800, true},
		{100, 200, true},
		{3601, 4000, true},
		{3800, 3900, true},
		{1801, 3600, false}, // 缺口
		{4490, 4510, false}, // 区间外
		{1790, 1810, false}, // 跨缺口
		{1700, 4000, false}, // 跨缺口长命中
		{2, 2, true},
	}
	for _, tc := range cases {
		if got := coverLineRange(ranges, tc.start, tc.end); got != tc.want {
			t.Fatalf("cover(%d,%d) = %v, want %v", tc.start, tc.end, got, tc.want)
		}
	}
	// 空集合不覆盖任何非空区间。
	if coverLineRange(nil, 1, 1) {
		t.Fatal("empty ranges must cover nothing")
	}
}

func TestShiftRangesForEditCases(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name             string
		in               []lineRange
		hitStart, hitEnd int
		newLines         int
		want             string
	}{
		{"no overlap before", []lineRange{{1, 2}}, 5, 6, 3, "1-2, 5-7"},
		{"no overlap after", []lineRange{{8, 9}}, 2, 3, 1, "2-2, 7-8"},
		{"split intersecting", []lineRange{{1, 10}}, 4, 6, 2, "1-9"},
		{"replace whole range", []lineRange{{3, 4}}, 3, 4, 1, "3-3"},
		{"delete replacement", []lineRange{{3, 4}}, 3, 4, 0, "(none)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, _ := shiftRangesForEdit(tc.in, tc.hitStart, tc.hitEnd, tc.newLines)
			if got := formatLineRanges(out); got != tc.want {
				t.Fatalf("shift(%v, hit=%d-%d, new=%d) = %s, want %s",
					tc.in, tc.hitStart, tc.hitEnd, tc.newLines, got, tc.want)
			}
		})
	}
}

func TestFormatLineRangesEmpty(t *testing.T) {
	t.Parallel()

	if got := formatLineRanges(nil); got != "(none)" {
		t.Fatalf("expected (none), got %s", got)
	}
}

// ---------- 票 02：Read 复用桩的视图记录与命中判定 ----------

// ObserveRead 记录的视图：同参数 + 指纹一致才命中；换 offset/limit、指纹
// 变化（外部改动）、部分视图（fullRead=false）都不命中。
func TestFileStateReadReuseHit(t *testing.T) {
	t.Parallel()

	state := NewFileState()
	path := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(path, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	fp, err := fingerprintOf(path)
	if err != nil {
		t.Fatal(err)
	}
	state.ObserveRead(path, fp, true, 1, 0, 1, 1, 1)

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
	state.ObserveRead(path, fp2, false, 1, 0, 1, 1, 1)
	if state.ReadReuseHit(path, fp2, 1, 0) {
		t.Fatal("partial view must never hit")
	}
}

// edit/write 走 Commit* 记录守卫指纹，来源不是 read：无论参数如何都不命中
// 复用桩（写后内容模型未必经 read 看过，视图必须只信 Read 来源）。
func TestFileStateObserveNotEligibleForReuse(t *testing.T) {
	t.Parallel()

	state := NewFileState()
	path := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(path, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	fp, err := fingerprintOf(path)
	if err != nil {
		t.Fatal(err)
	}
	state.CommitWrite(path, fp, 1)
	if state.ReadReuseHit(path, fp, 1, 0) {
		t.Fatal("edit/write recorded view must not hit reuse stub")
	}
	if state.ReadReuseHit(path, fp, 0, 0) {
		t.Fatal("edit/write recorded view must not hit even with zero view params")
	}

	// CommitEdit 在 read 全文视图之上原地更新：来源必须改写为 edit、视图参数
	// 清零——否则 edit 后同参数重复读会误命中复用桩（票 02 回归防线）。
	state.ObserveRead(path, fp, true, 1, 0, 1, 1, 1)
	if !state.ReadReuseHit(path, fp, 1, 0) {
		t.Fatal("precondition: fresh full read view must hit")
	}
	state.CommitEdit(path, fp, 1, 1, 1)
	if state.ReadReuseHit(path, fp, 1, 0) {
		t.Fatal("view after CommitEdit must not hit reuse stub")
	}
}

// nil 安全：nil 状态表永不命中。
func TestFileStateReadReuseNilSafe(t *testing.T) {
	t.Parallel()

	var state *FileState
	if state.ReadReuseHit("any", FileFingerprint{}, 1, 0) {
		t.Fatal("nil state must never hit")
	}
}
