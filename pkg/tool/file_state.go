package tool

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// FileState 跟踪一个会话内 read/edit/write 对文件的状态记忆，为 edit/write
// 提供"先读后写"前置与外部修改冲突检测（票 03 区间级读状态，语义对齐 comate
// _read_state）：
//   - 每次成功 read 把本次返回的行区间并入该文件的已读区间集合（相邻/重叠
//     合并），分段读大文件的编辑资格可累加；
//   - edit 按「old_string 命中行范围完全落在已读区间内」判定（fullRead 视图
//     直接放行），未覆盖时拒绝并提示当前已读区间；
//   - write 只要求文件读过（任意区间）且指纹新鲜，不再要求读全（覆盖语义
//     不依赖旧内容全量）；
//   - 指纹 stale（外部修改）时区间集合整体作废，重新 read 后按新区间重建；
//   - edit/write 成功后提交新状态（区间平移/重置 + 新指纹），模型无需重读
//     （freshness）。
//
// 状态随 context 传递：运行时为每个会话构造一个 FileState 并经 WithFileState
// 注入工具 ctx。未注入（FromContext 返回 nil）时工具跳过全部守卫，行为与
// 历史版本一致——直接使用 SDK 的调用方不受影响。
type FileState struct {
	mu      sync.Mutex
	entries map[string]fileStateEntry
	locks   map[string]*sync.Mutex
}

// lineRange 是 1 基闭区间 [start,end] 的已读行区间。pkg/tool 私有类型不导出，
// builtin 侧只传行号 int 参数。
type lineRange struct {
	start int
	end   int
}

type fileStateEntry struct {
	fingerprint FileFingerprint
	// fullRead 表示最近一次观察是完整视图：read 单次读全（含空文件）、或
	// edit/write 的整文件写入（模型写了全文件 = 知道全文件）。fullRead 视图
	// 对 edit/write 守卫直接放行；复用桩闸门继续用它（仅 read 来源且
	// fullRead 的视图可命中，分段累加读全 ≠ fullRead，不参与去重）。
	fullRead bool
	// readRanges 是已读行区间集合（1 基闭区间，升序、互不重叠、相邻合并）。
	// 空集合 + fullRead=false 表示没有任何有效的行级已读记录。
	readRanges []lineRange
	// totalLines 是最近一次观察时的文件总行数（元信息，供调试与文案）。
	totalLines int
	// 票 02 复用桩：记录最近一次观察的来源与视图参数。sourceTool 取
	// "read"/"edit"/"write"，空值表示历史行为（edit/write 经 Commit* 记录的
	// 守卫指纹，不参与 read 复用去重）。viewOffset 为 1 基行号（parseOffset
	// 归一值）；viewLimit 为 parseLimit 归一值（0=未传 limit 走默认页，
	// N>0=显式 limit）。
	sourceTool string
	viewOffset int
	viewLimit  int
}

// WithFileState 在 ctx 上挂载会话文件状态表。
func WithFileState(ctx context.Context, state *FileState) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, fileStateKey{}, state)
}

type fileStateKey struct{}

// FileStateFromContext 取出会话文件状态表；未注入返回 nil。
func FileStateFromContext(ctx context.Context) *FileState {
	if ctx == nil {
		return nil
	}
	state, _ := ctx.Value(fileStateKey{}).(*FileState)
	return state
}

// NewFileState 构造一张空状态表。
func NewFileState() *FileState {
	return &FileState{
		entries: make(map[string]fileStateEntry),
		locks:   make(map[string]*sync.Mutex),
	}
}

// ObserveRead 记录一次 read 成功后的文件视图（票 02/票 03），供 read 复用桩
// 去重与 edit/write 写前置共用。fullRead=false 表示部分视图（truncated/空范
// 围）：既不满足复用去重（模型没看全，桩会骗它"已看过"），fullRead 语义也
// 不因部分读置位——分段读的编辑资格改由 readRanges 累加表达。
// viewOffset/viewLimit 为请求参数归一值（1 基行号；0=未传 limit 走默认页），
// 复用命中要求与最近一次 Read 视图完全一致；startLine/endLine 为本次返回的
// 1 基闭区间行号（returned==0 时为空区间 endLine<startLine，不并入也不冲掉
// 既有区间）；totalLines 为本次观察到的文件总行数。
func (s *FileState) ObserveRead(path string, fingerprint FileFingerprint, fullRead bool, viewOffset, viewLimit, startLine, endLine, totalLines int) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var ranges []lineRange
	if prev, ok := s.entries[path]; ok && prev.fingerprint.equal(fingerprint) {
		// 指纹一致：保留既有已读区间（空范围读不得冲掉已读资格）。
		ranges = prev.readRanges
	}
	// 首次观察或指纹已变（外部改过，旧区间作废）：从本次区间重建。
	if endLine >= startLine {
		ranges = mergeLineRange(ranges, startLine, endLine)
	}
	s.entries[path] = fileStateEntry{
		fingerprint: fingerprint,
		fullRead:    fullRead,
		readRanges:  ranges,
		totalLines:  totalLines,
		sourceTool:  "read",
		viewOffset:  viewOffset,
		viewLimit:   viewLimit,
	}
}

// ReadReuseHit 判定 read 复用桩是否命中（票 02，对齐 zcode 去重闸门）：
// 最近视图来自 read（edit/write 经 Commit* 记录的守卫指纹不算已读视图）、
// 是完整视图（fullRead，部分读返桩会骗模型"已看全"）、视图参数与本次请求
// 完全一致（换 offset/limit 读别的范围不算重复）、且指纹与磁盘当前状态一致
// （文件已被 Edit/Write/外部改动则不命中）。全部满足才命中；nil 状态表永不命中。
func (s *FileState) ReadReuseHit(path string, current FileFingerprint, viewOffset, viewLimit int) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	entry, ok := s.entries[path]
	s.mu.Unlock()
	return ok && entry.sourceTool == "read" && entry.fullRead &&
		entry.viewOffset == viewOffset && entry.viewLimit == viewLimit &&
		entry.fingerprint.equal(current)
}

// errFileNotRead 构造「文件未读」拒绝文案（GuardEdit/GuardWrite 共享单实现，
// 文案被测试逐字锁定，改动前先跑 pkg/tool 测试）。
func errFileNotRead(path string) error {
	return fmt.Errorf("file has not been read yet. Read it first before writing to it: %s", path)
}

// guardLookup 取 path 的状态 entry，无 entry 时拒绝（未读文案）——GuardEdit
// 与 GuardWrite 共享的查询单实现。
func (s *FileState) guardLookup(path string) (fileStateEntry, error) {
	s.mu.Lock()
	entry, ok := s.entries[path]
	s.mu.Unlock()
	if !ok {
		return fileStateEntry{}, errFileNotRead(path)
	}
	return entry, nil
}

// guardFresh 校验 entry 指纹与磁盘当前状态一致，不一致（外部修改/删除）拒绝
// （外部修改文案）——GuardEdit 与 GuardWrite 共享的 stale 检查单实现。
func (s *FileState) guardFresh(path string, entry fileStateEntry) error {
	current, err := fingerprintOf(path)
	if err != nil {
		return fmt.Errorf("stat file: %w", err)
	}
	if !entry.fingerprint.equal(current) {
		return fmt.Errorf("file has been modified since read, either by the user or by a linter. Read it again before attempting to write it: %s", path)
	}
	return nil
}

// GuardEdit 校验一次 edit 的写前置（票 03 区间语义）。检查顺序：
//  1. 无 entry → 未读（原文案）；
//  2. 指纹 stale → 外部修改（原文案，区间集合此时已整体作废）；
//  3. 命中行范围 [hitStart,hitEnd] 未被已读区间完全覆盖 → 区间提示（含命中
//     行号与当前已读区间列表）。
//
// fullRead 视图（单次读全/写后）直接放行；hitStart>hitEnd（空命中）直接通过。
// 未读与 stale 检查与 GuardWrite 共享单实现（guardLookup/guardFresh）。
func (s *FileState) GuardEdit(path string, hitStart, hitEnd int) error {
	if s == nil {
		return nil
	}
	if hitStart > hitEnd {
		return nil
	}
	entry, err := s.guardLookup(path)
	if err != nil {
		return err
	}
	if err := s.guardFresh(path, entry); err != nil {
		return err
	}
	if !entry.fullRead && !coverLineRange(entry.readRanges, hitStart, hitEnd) {
		return fmt.Errorf("%s but read ranges are %s; read the target range before editing: %s",
			editRangeHint(hitStart, hitEnd), formatLineRanges(entry.readRanges), path)
	}
	return nil
}

// GuardWrite 校验一次整文件覆盖写的写前置（票 03）：覆盖写不依赖旧内容全量，
// 不再要求读全——文件至少读过一次（任意区间或完整视图）且指纹新鲜即可；
// 从未读过的文件拒绝盲写。检查顺序：无 entry → 未读；无任何已读记录 → 未读；
// 指纹 stale → 外部修改。未读与 stale 检查与 GuardEdit 共享单实现
// （guardLookup/guardFresh）。
func (s *FileState) GuardWrite(path string) error {
	if s == nil {
		return nil
	}
	entry, err := s.guardLookup(path)
	if err != nil {
		return err
	}
	if !entry.fullRead && len(entry.readRanges) == 0 {
		return errFileNotRead(path)
	}
	return s.guardFresh(path, entry)
}

// editRangeHint 构造命中范围的文案片段（单行 / 多行两种形态）。
func editRangeHint(hitStart, hitEnd int) string {
	if hitStart == hitEnd {
		return fmt.Sprintf("editing line %d", hitStart)
	}
	return fmt.Sprintf("editing lines %d-%d", hitStart, hitEnd)
}

// CommitWrite 记录一次整文件写入成功后的状态（write 覆盖/新建、edit 建新
// 文件与填充空文件共用）：模型写了全文件 = 知道全文件，已读区间重置为
// [1,totalLines]、fullRead 置位，指纹更新为写后值（freshness）。
func (s *FileState) CommitWrite(path string, fingerprint FileFingerprint, totalLines int) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var ranges []lineRange
	if totalLines > 0 {
		ranges = []lineRange{{start: 1, end: totalLines}}
	}
	s.entries[path] = fileStateEntry{
		fingerprint: fingerprint,
		fullRead:    true,
		readRanges:  ranges,
		totalLines:  totalLines,
		sourceTool:  "write",
	}
}

// CommitEdit 在一次 edit 写回成功后提交新状态（票 03 平移失效）：hitStart/
// hitEnd 为本次替换在旧文件中覆盖的行号（1 基闭区间），newLines 为替换后该
// 处占据的行数。已读区间按「编辑点之前不动、命中处替换为新内容区间、之后按
// 行数差平移」重映射；replace_all 多命中由调用方从最后一个命中往前逐个调用
// （避免平移互踩）。totalLines 按行数差累计；指纹更新为写后值。写前是
// fullRead 视图（读全/写后）时保持全覆盖语义，区间直接重置为平移后的全文件。
func (s *FileState) CommitEdit(path string, fingerprint FileFingerprint, hitStart, hitEnd, newLines int) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[path]
	if !ok {
		// 无既有状态（守卫被跳过的调用方首次写）：只记写后指纹，无区间可平移。
		s.entries[path] = fileStateEntry{fingerprint: fingerprint, fullRead: true}
		return
	}
	// totalLines 为元信息（不参与守卫判定）：read 侧口径为 splitFileLines
	// 长度（末尾换行多计一个空条目），edit/write 侧为内容行数，两者并存。
	delta := newLines - (hitEnd - hitStart + 1)
	entry.totalLines += delta
	if entry.totalLines < 0 {
		entry.totalLines = 0
	}
	if entry.fullRead {
		// 写前是完整视图（读全/写后）：模型知道全文件，平移后仍覆盖全部，
		// 区间重置为平移后的全文件。
		if entry.totalLines > 0 {
			entry.readRanges = []lineRange{{start: 1, end: entry.totalLines}}
		} else {
			entry.readRanges = nil
		}
	} else {
		entry.readRanges, _ = shiftRangesForEdit(entry.readRanges, hitStart, hitEnd, newLines)
	}
	// 写后的内容模型未通过 read 看过：清除 read 视图属性（来源改为 edit、
	// 视图参数归零），不参与 read 复用桩去重（票 02 语义，对齐旧 Observe）。
	entry.sourceTool = "edit"
	entry.viewOffset, entry.viewLimit = 0, 0
	entry.fingerprint = fingerprint
	s.entries[path] = entry
}

// InvalidateRanges 在一次 edit 的接缝结构无法安全平移时整体作废已读区间
// （票 03「无法安全平移直接失效」条款）：命中片段与替换内容的尾随换行状态
// 不对称时，接缝行发生合并/裂开，区间平移的行号映射失真——置空区间、清
// fullRead，保留写后新鲜指纹与总行数（freshness 不回退）；模型重读后区间
// 重建恢复（与 stale 作废恢复同型）。写后内容不构成可复用的 read 视图。
func (s *FileState) InvalidateRanges(path string, fingerprint FileFingerprint, totalLines int) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[path]
	if !ok {
		entry = fileStateEntry{}
	}
	entry.fingerprint = fingerprint
	entry.readRanges = nil
	entry.fullRead = false
	entry.totalLines = totalLines
	entry.sourceTool = "edit"
	entry.viewOffset, entry.viewLimit = 0, 0
	s.entries[path] = entry
}

// DeleteEntry 按路径作废状态条目（票 05 rewind）：文件被回滚到历史时点后，
// 状态表缓存的指纹/已读视图已不可信（如 write 后 rewind 回写前），整条删除
// 强制模型重新 read 后再 edit/write，避免 stale 指纹误拒或误放行。路径不在
// 表中时为无操作。
func (s *FileState) DeleteEntry(path string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	delete(s.entries, path)
	s.mu.Unlock()
}

// StaleFiles 返回状态表中已观察、但当前指纹与磁盘不一致的文件（被外部改
// 动或已删除——模型缓存的视图过期）。供 runtime 在 bash 执行前后 diff 出
// "本次命令改了哪些已读文件"。未观察文件不列入；stat 出错（非不存在）时
// 跳过该文件（不因权限等瞬时错误误报）。列表按路径排序，输出稳定。
func (s *FileState) StaleFiles() []string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	paths := make([]string, 0, len(s.entries))
	for path := range s.entries {
		paths = append(paths, path)
	}
	entries := make(map[string]fileStateEntry, len(s.entries))
	for path, entry := range s.entries {
		entries[path] = entry
	}
	s.mu.Unlock()
	sort.Strings(paths)

	var stale []string
	for _, path := range paths {
		current, err := fingerprintOf(path)
		if err != nil {
			if os.IsNotExist(err) {
				stale = append(stale, path)
			}
			continue
		}
		if !entries[path].fingerprint.equal(current) {
			stale = append(stale, path)
		}
	}
	return stale
}

// WithLock 在 path 的互斥锁内执行 fn，使"比对指纹→写入→更新记录"窗口对同
// 文件的其他写操作串行（并发写同一文件时后到者基于新指纹判定，不会互踩）。
// state 为 nil 时直接执行 fn（无会话状态，无守卫需求）。
func (s *FileState) WithLock(path string, fn func() error) error {
	if s == nil {
		return fn()
	}
	s.mu.Lock()
	pathLock, ok := s.locks[path]
	if !ok {
		pathLock = &sync.Mutex{}
		s.locks[path] = pathLock
	}
	s.mu.Unlock()

	pathLock.Lock()
	defer pathLock.Unlock()
	return fn()
}

// mergeLineRange 把 1 基闭区间 [start,end] 并入集合（升序、重叠/相邻合并）。
func mergeLineRange(ranges []lineRange, start, end int) []lineRange {
	return normalizeLineRanges(append(ranges, lineRange{start: start, end: end}))
}

// normalizeLineRanges 对区间集合排序并合并重叠/相邻区间。
func normalizeLineRanges(ranges []lineRange) []lineRange {
	if len(ranges) == 0 {
		return nil
	}
	sorted := make([]lineRange, len(ranges))
	copy(sorted, ranges)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].start < sorted[j].start })
	out := sorted[:1]
	for _, r := range sorted[1:] {
		last := &out[len(out)-1]
		if r.start <= last.end+1 {
			if r.end > last.end {
				last.end = r.end
			}
			continue
		}
		out = append(out, r)
	}
	return out
}

// coverLineRange 判定 1 基闭区间 [start,end] 是否被区间集合完全覆盖。
func coverLineRange(ranges []lineRange, start, end int) bool {
	for _, r := range ranges {
		if r.end < start {
			continue // 完全在需求区间之前，无贡献
		}
		if r.start > start {
			return false // 缺口：start 处未被任何区间覆盖
		}
		if r.end >= end {
			return true
		}
		start = r.end + 1
	}
	return start > end
}

// shiftRangesForEdit 把已读区间集合按一次替换重映射（票 03 平移失效）：编辑
// 点之前不动；与命中相交的区间拆分（前段保留、后段平移）；命中处替换为
// newLines 行的新内容区间；命中之后整体平移 delta。返回新集合与行数差 delta。
func shiftRangesForEdit(ranges []lineRange, hitStart, hitEnd, newLines int) ([]lineRange, int) {
	delta := newLines - (hitEnd - hitStart + 1)
	var out []lineRange
	for _, r := range ranges {
		switch {
		case r.end < hitStart:
			out = append(out, r)
		case r.start > hitEnd:
			out = append(out, lineRange{start: r.start + delta, end: r.end + delta})
		default:
			if r.start < hitStart {
				out = append(out, lineRange{start: r.start, end: hitStart - 1})
			}
			if r.end > hitEnd {
				out = append(out, lineRange{start: hitEnd + 1 + delta, end: r.end + delta})
			}
		}
	}
	if newLines > 0 {
		out = append(out, lineRange{start: hitStart, end: hitStart + newLines - 1})
	}
	return normalizeLineRanges(out), delta
}

// formatLineRanges 把区间集合格式化为 "1-1800, 3601-4000" 形态（守卫错误
// 文案用）；空集合显示 "(none)"。
func formatLineRanges(ranges []lineRange) string {
	if len(ranges) == 0 {
		return "(none)"
	}
	parts := make([]string, len(ranges))
	for i, r := range ranges {
		parts[i] = fmt.Sprintf("%d-%d", r.start, r.end)
	}
	return strings.Join(parts, ", ")
}

// FileFingerprint 是写前置比对用的 stat 指纹。Windows 平台补 creation time
// （fileid 因 FileInfo 调用面无路径不可得，见票 #32 笔记）；非 Windows 平台
// dev/ino 为 stat.Dev/Ino。
type FileFingerprint struct {
	dev       uint64
	ino       uint64
	size      int64
	mtimeNsec int64
	ctimeNsec int64
}

func (f FileFingerprint) equal(other FileFingerprint) bool {
	return f.dev == other.dev && f.ino == other.ino &&
		f.size == other.size && f.mtimeNsec == other.mtimeNsec &&
		f.ctimeNsec == other.ctimeNsec
}

// fingerprintOf 对现存文件取 stat 指纹。
func fingerprintOf(path string) (FileFingerprint, error) {
	info, err := os.Stat(path)
	if err != nil {
		return FileFingerprint{}, err
	}
	return fileFingerprintFromInfo(info), nil
}

// FingerprintFromFileInfo 供工具在已持有 FileInfo 时直接取指纹（省一次 stat）。
func FingerprintFromFileInfo(info os.FileInfo) FileFingerprint {
	return fileFingerprintFromInfo(info)
}

func mtimeNsec(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}
