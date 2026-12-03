package tool

import (
	"context"
	"fmt"
	"os"
	"sort"
	"sync"
	"time"
)

// FileState 跟踪一个会话内 read/edit/write 对文件的状态记忆，为 edit/write
// 提供"先读后写"前置与外部修改冲突检测（语义对齐 zcode/dsh）：
//   - edit/write 前必须由 read 观察过该文件（部分读不算读全，zcode 语义）；
//   - 写入前在 per-path 锁内比对 stat 指纹，文件被外部（用户/linter）改动则拒绝；
//   - edit/write 成功后更新指纹，模型无需重读（freshness）。
//
// 状态随 context 传递：运行时为每个会话构造一个 FileState 并经 WithFileState
// 注入工具 ctx。未注入（FromContext 返回 nil）时工具跳过全部守卫，行为与
// 历史版本一致——直接使用 SDK 的调用方不受影响。
type FileState struct {
	mu      sync.Mutex
	entries map[string]fileStateEntry
	locks   map[string]*sync.Mutex
}

type fileStateEntry struct {
	fingerprint FileFingerprint
	fullRead    bool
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

// Observe 记录一次文件观察（read 成功或 edit/write 写入成功后调用）。
// fullRead=false 表示部分读（truncated/offset 视图），不满足写前置。
func (s *FileState) Observe(path string, fingerprint FileFingerprint, fullRead bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries[path] = fileStateEntry{fingerprint: fingerprint, fullRead: fullRead}
}

// Guard 校验 path 满足写前置：已读、读全、且自上次观察后未被外部修改。
// 未通过时返回引导模型下一步动作的错误文案（文案对齐 zcode）。
func (s *FileState) Guard(path string) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	entry, ok := s.entries[path]
	s.mu.Unlock()
	if !ok {
		return fmt.Errorf("file has not been read yet. Read it first before writing to it: %s", path)
	}
	if !entry.fullRead {
		return fmt.Errorf("file has only been partially read; read the whole file in ONE read call (no offset/limit, or limit >= total line count) before editing it: %s. Files containing lines longer than 2000 characters can never be fully read - modify those via bash instead", path)
	}
	current, err := fingerprintOf(path)
	if err != nil {
		return fmt.Errorf("stat file: %w", err)
	}
	if !entry.fingerprint.equal(current) {
		return fmt.Errorf("file has been modified since read, either by the user or by a linter. Read it again before attempting to write it: %s", path)
	}
	return nil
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

// FileFingerprint 是写前置比对用的 stat 指纹。dev/ino 仅在非 Windows 平台
// 有效（Windows 无 inode，等价文件以 size+mtime 区分）。
type FileFingerprint struct {
	dev      uint64
	ino      uint64
	size     int64
	mtimeNsec int64
}

func (f FileFingerprint) equal(other FileFingerprint) bool {
	return f.dev == other.dev && f.ino == other.ino &&
		f.size == other.size && f.mtimeNsec == other.mtimeNsec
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
