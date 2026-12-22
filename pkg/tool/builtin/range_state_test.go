package toolbuiltin

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// writeNumberedLines 写一个 lines 行、每行 "line-NNNN content" 的 fixture。
func writeNumberedLines(t *testing.T, dir, name string, lines int) string {
	t.Helper()
	path := filepath.Join(dir, name)
	var sb strings.Builder
	for i := 1; i <= lines; i++ {
		fmt.Fprintf(&sb, "line-%04d content\n", i)
	}
	if err := os.WriteFile(path, []byte(sb.String()), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	return path
}

// ---------- 票 03 验收 1：分段读资格累加，未读区间编辑被拒且提示区间 ----------

// 5000 行文件分三段读（1-1800 / 1801-3600 / 3601-4000）后：各已读段内的编辑
// 成功；未读区间（4500 行附近）被拒，错误含命中行号与已读区间列表。
func TestEditRangesAccumulateAcrossSegments(t *testing.T) {
	dir := cleanTempDir(t)
	path := writeNumberedLines(t, dir, "big.txt", 5000)
	rd := NewReadToolWithRoot(dir)
	ed := NewEditToolWithRoot(dir)
	state := tool.NewFileState()
	ctx := tool.WithFileState(context.Background(), state)

	for _, seg := range []struct{ offset, limit int }{{1, 1800}, {1801, 1800}, {3601, 400}} {
		if _, err := rd.Execute(ctx, map[string]any{"file_path": path, "offset": seg.offset, "limit": seg.limit}); err != nil {
			t.Fatalf("segment read %v failed: %v", seg, err)
		}
	}

	// 第一段内（行 100）编辑成功。
	if _, err := ed.Execute(ctx, map[string]any{"file_path": path, "old_string": "line-0100 content", "new_string": "EDIT-0100"}); err != nil {
		t.Fatalf("edit inside first segment must pass: %v", err)
	}
	// 第二段内（行 3000）编辑成功。
	if _, err := ed.Execute(ctx, map[string]any{"file_path": path, "old_string": "line-3000 content", "new_string": "EDIT-3000"}); err != nil {
		t.Fatalf("edit inside second segment must pass: %v", err)
	}
	// 第三段内（行 3900）编辑成功。
	if _, err := ed.Execute(ctx, map[string]any{"file_path": path, "old_string": "line-3900 content", "new_string": "EDIT-3900"}); err != nil {
		t.Fatalf("edit inside third segment must pass: %v", err)
	}

	// 未读区间（行 4500）被拒：文案含命中行号与已读区间列表（三段相邻已合并为 1-4000）。
	_, err := ed.Execute(ctx, map[string]any{"file_path": path, "old_string": "line-4500 content", "new_string": "EDIT-4500"})
	if err == nil || !strings.Contains(err.Error(), "editing line 4500") ||
		!strings.Contains(err.Error(), "read ranges are 1-4000") ||
		!strings.Contains(err.Error(), "read the target range before editing") {
		t.Fatalf("expected range-guard rejection with hit line and read ranges, got %v", err)
	}
	// 未读位置内容未被改动。
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if strings.Contains(string(data), "EDIT-4500") {
		t.Fatal("edit outside read ranges must not be applied")
	}
}

// 分段拼满整个文件（三段无缝覆盖 1-末尾）后，编辑任意位置成功——分段累加
// 读全的资格与单次读全等价（尽管 fullRead 仍为 false）。
func TestEditRangesFullCoverageBySegments(t *testing.T) {
	dir := cleanTempDir(t)
	path := writeNumberedLines(t, dir, "big.txt", 5000)
	rd := NewReadToolWithRoot(dir)
	ed := NewEditToolWithRoot(dir)
	ctx := tool.WithFileState(context.Background(), tool.NewFileState())

	// 第三段 limit 超过剩余行数：读到文末（返回 3601..5001，含末尾空条目行）。
	for _, seg := range []struct{ offset, limit int }{{1, 1800}, {1801, 1800}, {3601, 5000}} {
		if _, err := rd.Execute(ctx, map[string]any{"file_path": path, "offset": seg.offset, "limit": seg.limit}); err != nil {
			t.Fatalf("segment read %v failed: %v", seg, err)
		}
	}

	if _, err := ed.Execute(ctx, map[string]any{"file_path": path, "old_string": "line-4500 content", "new_string": "EDIT-4500"}); err != nil {
		t.Fatalf("edit after segments cover whole file must pass: %v", err)
	}
	if _, err := ed.Execute(ctx, map[string]any{"file_path": path, "old_string": "line-0001 content", "new_string": "EDIT-0001"}); err != nil {
		t.Fatalf("edit at file head after full segment coverage must pass: %v", err)
	}
}

// ---------- 票 03 验收 2：edit 改变行数后，编辑点之后区间按平移语义判定 ----------

// 读 [1,2] 后把行 1（1 行）替换为 3 行：编辑点之后的已读区间平移 +2——
// 原行 2 的内容（新行 4）仍可编辑（平移后行号判定）；从未读过的行 5/7 的
// 内容在新行号位置被拒（不出现用旧行号误判已读）。
func TestEditShiftsRangesOnLineCountChange(t *testing.T) {
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "shift.txt")
	if err := os.WriteFile(path, []byte("l1\nl2\nl3\nl4\nl5\n"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	rd := NewReadToolWithRoot(dir)
	ed := NewEditToolWithRoot(dir)
	state := tool.NewFileState()
	ctx := tool.WithFileState(context.Background(), state)

	if _, err := rd.Execute(ctx, map[string]any{"file_path": path, "offset": 1, "limit": 2}); err != nil {
		t.Fatalf("partial read failed: %v", err)
	}

	// 行 1（已读）替换为 3 行：delta=+2，已读区间 [1,2] → [1,4]。
	if _, err := ed.Execute(ctx, map[string]any{"file_path": path, "old_string": "l1", "new_string": "x\ny\nz"}); err != nil {
		t.Fatalf("edit inside read range failed: %v", err)
	}

	// 原行 2 "l2"（已读）平移到新行 4：用新行号判定守卫 → 放行。
	if _, err := ed.Execute(ctx, map[string]any{"file_path": path, "old_string": "l2", "new_string": "L2"}); err != nil {
		t.Fatalf("edit at shifted position of previously read line must pass: %v", err)
	}

	// 原行 5 "l5" 从未读过：平移后在新行 7，命中被拒（旧区间不会误判它已读）。
	_, err := ed.Execute(ctx, map[string]any{"file_path": path, "old_string": "l5", "new_string": "L5"})
	if err == nil || !strings.Contains(err.Error(), "editing line 7") {
		t.Fatalf("unread content at shifted position must be rejected, got %v", err)
	}

	// 原行 3 "l3" 也从未读过（只读了 [1,2]）：新行 5 被拒。
	if _, err := ed.Execute(ctx, map[string]any{"file_path": path, "old_string": "l3", "new_string": "L3"}); err == nil {
		t.Fatal("unread line 3 must stay rejected after shift")
	}
}

// 行数不变的原地替换：编辑点之后的已读区间保持有效（后续编辑不被误拒）。
func TestEditSameLineCountKeepsLaterRanges(t *testing.T) {
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "inplace.txt")
	if err := os.WriteFile(path, []byte("l1\nl2\nl3\nl4\nl5\n"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	rd := NewReadToolWithRoot(dir)
	ed := NewEditToolWithRoot(dir)
	ctx := tool.WithFileState(context.Background(), tool.NewFileState())

	if _, err := rd.Execute(ctx, map[string]any{"file_path": path, "offset": 1, "limit": 4}); err != nil {
		t.Fatalf("partial read failed: %v", err)
	}
	// 行 2 原地替换（1 行换 1 行）。
	if _, err := ed.Execute(ctx, map[string]any{"file_path": path, "old_string": "l2", "new_string": "L2"}); err != nil {
		t.Fatalf("in-place edit failed: %v", err)
	}
	// 编辑点之后的已读区间（行 3-4）仍有效。
	if _, err := ed.Execute(ctx, map[string]any{"file_path": path, "old_string": "l4", "new_string": "L4"}); err != nil {
		t.Fatalf("edit after same-line-count replacement must pass: %v", err)
	}
	// 行 5 一直未读：仍被拒。
	if _, err := ed.Execute(ctx, map[string]any{"file_path": path, "old_string": "l5", "new_string": "L5"}); err == nil {
		t.Fatal("never-read line must stay rejected")
	}
}

// replace_all 多命中逐一过区间守卫：前两处已读、第三处未读时整体被拒（文案
// 指向未读的命中行）；补读后 replace_all 成功且行数不变时后续编辑不受影响。
func TestEditReplaceAllMultiHitRangeGuard(t *testing.T) {
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "multi.txt")
	if err := os.WriteFile(path, []byte("dup\nmid\ndup\ntail\ndup\n"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	rd := NewReadToolWithRoot(dir)
	ed := NewEditToolWithRoot(dir)
	state := tool.NewFileState()
	ctx := tool.WithFileState(context.Background(), state)

	if _, err := rd.Execute(ctx, map[string]any{"file_path": path, "offset": 1, "limit": 3}); err != nil {
		t.Fatalf("partial read failed: %v", err)
	}
	// 命中行 1、3、5：行 5 未读 → 整体拒绝，文案指向未读命中。
	_, err := ed.Execute(ctx, map[string]any{"file_path": path, "old_string": "dup", "new_string": "X", "replace_all": true})
	if err == nil || !strings.Contains(err.Error(), "editing line 5") ||
		!strings.Contains(err.Error(), "read ranges are 1-3") {
		t.Fatalf("expected range-guard rejection for unread multi-hit, got %v", err)
	}
	data, _ := os.ReadFile(path)
	if strings.Contains(string(data), "X") {
		t.Fatal("replace_all must not apply when any hit is unread")
	}

	// 补读到文末后：replace_all 成功（3 处替换，从最后一个命中往前提交）。
	if _, err := rd.Execute(ctx, map[string]any{"file_path": path, "offset": 4, "limit": 3}); err != nil {
		t.Fatalf("tail read failed: %v", err)
	}
	res, err := ed.Execute(ctx, map[string]any{"file_path": path, "old_string": "dup", "new_string": "X", "replace_all": true})
	if err != nil {
		t.Fatalf("replace_all after full read failed: %v", err)
	}
	if res.Data.(map[string]any)["replaced"].(int) != 3 {
		t.Fatalf("expected 3 replacements, got %#v", res.Data)
	}
	// 行数不变：后续已读位置（行 4）编辑仍成功。
	if _, err := ed.Execute(ctx, map[string]any{"file_path": path, "old_string": "tail", "new_string": "TAIL"}); err != nil {
		t.Fatalf("edit after multi-hit replace must pass: %v", err)
	}
}

// ---------- 票 03 验收 3：write 守卫演进（读全门槛移除）----------

// write 四态端到端：从未读拒；读过任意区间（部分读）且新鲜则成功（覆盖写不
// 依赖旧内容全量）；读过但外部改（stale）拒；写后 edit 任意行成功（写后区间
// 重置为全文件）。
func TestWriteGuardEvolution(t *testing.T) {
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "w.txt")
	if err := os.WriteFile(path, []byte("old-1\nold-2\nold-3\n"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	rd := NewReadToolWithRoot(dir)
	wr := NewWriteToolWithRoot(dir)
	ed := NewEditToolWithRoot(dir)
	state := tool.NewFileState()
	ctx := tool.WithFileState(context.Background(), state)

	// 从未读：拒绝盲写。
	_, err := wr.Execute(ctx, map[string]any{"file_path": path, "content": "blind"})
	if err == nil || !strings.Contains(err.Error(), "has not been read yet") {
		t.Fatalf("expected unread rejection, got %v", err)
	}

	// 部分读（只读行 1）：覆盖写成功——读全门槛移除的直接验证。
	if _, err := rd.Execute(ctx, map[string]any{"file_path": path, "offset": 1, "limit": 1}); err != nil {
		t.Fatalf("partial read failed: %v", err)
	}
	if _, err := wr.Execute(ctx, map[string]any{"file_path": path, "content": "fresh-1\nfresh-2\n"}); err != nil {
		t.Fatalf("overwrite after partial read must pass now: %v", err)
	}

	// 写后区间重置为全文件：edit 任意行成功，无需重读。
	if _, err := ed.Execute(ctx, map[string]any{"file_path": path, "old_string": "fresh-2", "new_string": "FRESH-2"}); err != nil {
		t.Fatalf("edit after write must pass without re-read: %v", err)
	}

	// 读过但外部改（stale）：拒绝覆盖。
	if _, err := rd.Execute(ctx, map[string]any{"file_path": path}); err != nil {
		t.Fatalf("full read failed: %v", err)
	}
	if err := os.WriteFile(path, []byte("externally modified"), 0o600); err != nil {
		t.Fatalf("external write: %v", err)
	}
	_, err = wr.Execute(ctx, map[string]any{"file_path": path, "content": "mine"})
	if err == nil || !strings.Contains(err.Error(), "modified since read") {
		t.Fatalf("expected stale rejection, got %v", err)
	}
}

// ---------- 票 03 验收 5：指纹 stale 时区间集合作废、重读后恢复 ----------

// 外部修改后 edit 被 stale 拒（即使命中落在原已读区间内——区间不用于放行
// stale 状态）；重新读后区间按新文件重建，守卫恢复。
func TestRangeStateInvalidatedByExternalEdit(t *testing.T) {
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "stale.txt")
	if err := os.WriteFile(path, []byte("alpha\nbeta\ngamma\n"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	rd := NewReadToolWithRoot(dir)
	ed := NewEditToolWithRoot(dir)
	ctx := tool.WithFileState(context.Background(), tool.NewFileState())

	if _, err := rd.Execute(ctx, map[string]any{"file_path": path, "offset": 1, "limit": 2}); err != nil {
		t.Fatalf("partial read failed: %v", err)
	}
	// 外部改动行 2：命中行 2 落在原已读区间 [1,2] 内，但指纹 stale 优先拒绝。
	if err := os.WriteFile(path, []byte("alpha\nbeta changed\ngamma\n"), 0o600); err != nil {
		t.Fatalf("external write: %v", err)
	}
	_, err := ed.Execute(ctx, map[string]any{"file_path": path, "old_string": "beta changed", "new_string": "BETA"})
	if err == nil || !strings.Contains(err.Error(), "modified since read") {
		t.Fatalf("expected stale rejection before range check, got %v", err)
	}

	// 重新读（指纹不一致，桩不命中、区间重建）：守卫恢复，区间内编辑成功。
	res, err := rd.Execute(ctx, map[string]any{"file_path": path, "offset": 1, "limit": 2})
	if err != nil {
		t.Fatalf("re-read failed: %v", err)
	}
	if strings.Contains(res.Output, "Wasted call") {
		t.Fatal("re-read after external modification must return real content")
	}
	if _, err := ed.Execute(ctx, map[string]any{"file_path": path, "old_string": "beta changed", "new_string": "BETA"}); err != nil {
		t.Fatalf("edit after re-read must pass: %v", err)
	}
}

// ---------- 票 03 验收 4：一次读全文件的 edit/write 行为与现状一致 ----------

// 单次读全（fullRead 视图）后 edit 与 write 全部照常工作——区间集合 = 全文
// 件时语义与读全布尔完全一致，既有用例语义零变化。
func TestFullReadEditWriteUnchanged(t *testing.T) {
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "full.txt")
	if err := os.WriteFile(path, []byte("alpha\nbeta\ngamma\n"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	rd := NewReadToolWithRoot(dir)
	ed := NewEditToolWithRoot(dir)
	wr := NewWriteToolWithRoot(dir)
	ctx := tool.WithFileState(context.Background(), tool.NewFileState())

	if _, err := rd.Execute(ctx, map[string]any{"file_path": path}); err != nil {
		t.Fatalf("full read failed: %v", err)
	}
	if _, err := ed.Execute(ctx, map[string]any{"file_path": path, "old_string": "beta", "new_string": "BETA"}); err != nil {
		t.Fatalf("edit after full read failed: %v", err)
	}
	// 头部/尾部位置也照常（读全 = 任意位置已读）。
	if _, err := ed.Execute(ctx, map[string]any{"file_path": path, "old_string": "gamma", "new_string": "GAMMA"}); err != nil {
		t.Fatalf("tail edit after full read failed: %v", err)
	}
	if _, err := wr.Execute(ctx, map[string]any{"file_path": path, "content": "rewritten\n"}); err != nil {
		t.Fatalf("write after full read failed: %v", err)
	}
}

// ---------- 票 03：read 提示与区间状态的边界行为 ----------

// 部分读的 note 演进为区间语义：说明已读区间的编辑资格；整读可行分支保留
// 整读参数，续读参数与超长行 bash 提示保留。
func TestReadPartialNoteRangeSemantics(t *testing.T) {
	dir := cleanTempDir(t)
	path := writeNumberedLines(t, dir, "note.txt", 10)
	rd := NewReadToolWithRoot(dir)
	ctx := tool.WithFileState(context.Background(), tool.NewFileState())

	res, err := rd.Execute(ctx, map[string]any{"file_path": path, "offset": 1, "limit": 2})
	if err != nil {
		t.Fatalf("partial read failed: %v", err)
	}
	if !strings.Contains(res.Output, "edit/write is enabled for the line ranges you have read") {
		t.Fatalf("expected range-based eligibility note: %q", tailOf(res.Output))
	}
	if !strings.Contains(res.Output, "read the target range before editing it") {
		t.Fatalf("expected read-target-range guidance: %q", tailOf(res.Output))
	}
	// 整读可行（小文件）：保留整读参数（totalLines = 10 内容行 + 末尾空条目 = 11）。
	if !strings.Contains(res.Output, "To read the whole file in ONE call, pass limit >= 11") {
		t.Fatalf("expected whole-file read params: %q", tailOf(res.Output))
	}
	// 续读参数保留。
	if !strings.Contains(res.Output, "To continue reading, call again with offset=3, limit=2") {
		t.Fatalf("expected continuation params: %q", tailOf(res.Output))
	}

	// 中文重文件（整读不可行）：token 说明保留，区间语义同样生效。
	cjk := writeCJKFile(t, dir, "chinese.txt", 2000, 150)
	res2, err := rd.Execute(ctx, map[string]any{"file_path": cjk})
	if err != nil {
		t.Fatalf("cjk read failed: %v", err)
	}
	if !strings.Contains(res2.Output, "cannot be read in one call") {
		t.Fatalf("expected whole-file-too-large hint: %q", tailOf(res2.Output))
	}
	if !strings.Contains(res2.Output, "edit/write is enabled for the line ranges you have read") {
		t.Fatalf("expected range-based eligibility note on large file too: %q", tailOf(res2.Output))
	}
}

// 越界 offset 重复读：返回 no content（不判桩），且不清掉既有已读区间——
// 之后已读区间内的编辑照常放行（票 02 审查遗留补测）。
func TestReadOutOfRangeDoesNotClearRanges(t *testing.T) {
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "short.txt")
	if err := os.WriteFile(path, []byte("alpha\nbeta\ngamma\n"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	rd := NewReadToolWithRoot(dir)
	ed := NewEditToolWithRoot(dir)
	ctx := tool.WithFileState(context.Background(), tool.NewFileState())

	if _, err := rd.Execute(ctx, map[string]any{"file_path": path, "offset": 1, "limit": 2}); err != nil {
		t.Fatalf("partial read failed: %v", err)
	}
	res, err := rd.Execute(ctx, map[string]any{"file_path": path, "offset": 99})
	if err != nil {
		t.Fatalf("out-of-range read failed: %v", err)
	}
	if strings.Contains(res.Output, "Wasted call") {
		t.Fatal("out-of-range read must not hit reuse stub")
	}
	if !strings.Contains(res.Output, "no content") {
		t.Fatalf("expected range warning, got %q", res.Output)
	}
	// 已读区间 [1,2] 未被空范围读冲掉：行 1 编辑照常放行。
	if _, err := ed.Execute(ctx, map[string]any{"file_path": path, "old_string": "alpha", "new_string": "ALPHA"}); err != nil {
		t.Fatalf("edit after out-of-range read must pass (ranges preserved): %v", err)
	}
}

// 读后删除文件再读：报错且不返回复用桩（桩只在文件存在且指纹一致时命中）。
func TestReadAfterDeleteErrorsWithoutStub(t *testing.T) {
	dir := cleanTempDir(t)
	path := filepath.Join(dir, "gone.txt")
	if err := os.WriteFile(path, []byte("alpha\n"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	rd := NewReadToolWithRoot(dir)
	ctx := tool.WithFileState(context.Background(), tool.NewFileState())

	if _, err := rd.Execute(ctx, map[string]any{"file_path": path}); err != nil {
		t.Fatalf("first read failed: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove: %v", err)
	}
	_, err := rd.Execute(ctx, map[string]any{"file_path": path})
	if err == nil {
		t.Fatal("reading deleted file must error")
	}
	if strings.Contains(err.Error(), "Wasted call") {
		t.Fatalf("deleted file must not return reuse stub, got: %v", err)
	}
}
