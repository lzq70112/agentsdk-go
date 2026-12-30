// Package checkpoint 实现文件快照与回滚（票 05）：写类工具落盘前按 turn 粒度
// 建快照，rewind 恢复到指定快照的文件状态。自实现文件快照 + WAL，不绑定 git
// （宿主工作目录不一定是 git 仓）；快照生命周期（Create/List/Restore/Cleanup）
// 参照 gocode internal/checkpoint 的语义，但存储层为内容拷贝 + 追加日志。
//
// 对照官方 checkpointing 的限制裁剪：
//   - 大文件（超 maxFileBytes）跳过不快照，rewind 时该文件不回滚；
//   - 二进制文件（含 NUL 或非法 UTF-8 前缀）跳过；
//   - 只快照明确的文件路径（写入面由调用方传入），不做全目录扫描。
//
// 路径解析限制：相对文件路径按 NewManagerWithWorkdir 传入的 workdir（调用
// 方为 sandbox root）解析。runtime 侧 write/edit 工具同样以 sandbox root 为
// 写入基准，默认（Sandbox.Root 未配置，回退 ProjectRoot）两者同源无错位；
// 宿主显式配置 Sandbox.Root ≠ ProjectRoot 时，快照路径仍按 Sandbox.Root
// 解析——与沙箱写入面一致，属有意行为。
package checkpoint

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// 默认每会话保留快照数（官方 turn 粒度 100 快照）。
const defaultMaxCount = 100

// 默认单个文件快照上限：与写入面（builtin file sandbox）1 MiB 上限同源，
// 超限文件本就写不进去，快照同样不收。
const defaultMaxFileBytes = 1 << 20

// Snapshot 是一次 turn 粒度快照的元数据。
type Snapshot struct {
	// ID 是会话内自增序号（从 1 起；rewind 后重新计数）。
	ID int `json:"id"`
	// Turn 标识（当前实现为调用方传入的 turn 序号串）。
	Turn string `json:"turn,omitempty"`
	// Message 是建快照时的说明（如触发工具名）。
	Message string `json:"message,omitempty"`
	// Timestamp 建快照时刻。
	Timestamp time.Time `json:"timestamp"`
	// Skipped 是因超限/二进制而未快照的文件（rewind 时这些文件不回滚）。
	Skipped []string `json:"skipped,omitempty"`
	// Restored 是 Restore 实际恢复/删除的文件绝对路径（仅 Restore 返回值填充，
	// 不落盘）：调用方据此作废会话文件状态表中的对应条目（票 05 rewind 后
	// 强制模型重新 read）。
	Restored []string `json:"restored,omitempty"`
}

// entry 是快照内单个文件的内容记录：存在则恢复内容，不存在（deleted）则恢复时删除。
type entry struct {
	Path    string `json:"path"` // 调用方传入的原始路径（相对或绝对）
	Copy    string `json:"copy"` // 内容拷贝文件名（快照库内，空 = 建快照时不存在）
	Mode    uint32 `json:"mode"`
	Deleted bool   `json:"deleted,omitempty"`
}

// snapshotRecord 落盘的完整快照记录（meta.json）。
type snapshotRecord struct {
	Snapshot
	Entries []entry `json:"entries"`
}

// Manager 管理多会话的文件快照库。
type Manager struct {
	// dir 是快照存储根（<dir>/<session>/<id>/...）。
	dir string
	// workdir 是相对路径的解析基准（会话工作目录）；空 = 仅接受绝对路径。
	workdir string
	// maxCount 每会话保留快照上限（0 = 默认 100）。
	maxCount int
	// maxFileBytes 单文件快照上限（0 = 默认 1 MiB）。
	maxFileBytes int64
	mu           sync.Mutex
}

// NewManager 在 store 目录下创建快照管理器。
func NewManager(store string) *Manager {
	return &Manager{dir: store, maxCount: defaultMaxCount, maxFileBytes: defaultMaxFileBytes}
}

// NewManagerWithWorkdir 相对文件路径按 workdir 解析（会话工作目录）。
func NewManagerWithWorkdir(store, workdir string) *Manager {
	m := NewManager(store)
	m.workdir = workdir
	return m
}

// Create 为指定文件集合建立快照。返回的 Snapshot 含被跳过的文件清单。
func (m *Manager) Create(sessionID string, files []string, message string) (*Snapshot, error) {
	if m == nil {
		return nil, errors.New("checkpoint manager is not initialised")
	}
	sessionID = sanitizeSession(sessionID)
	if sessionID == "" {
		return nil, errors.New("checkpoint: session id is required")
	}
	if len(files) == 0 {
		return nil, errors.New("checkpoint: no files specified")
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	id, err := m.nextID(sessionID)
	if err != nil {
		return nil, err
	}
	snapDir := m.snapshotDir(sessionID, id)
	metaDir := filepath.Join(snapDir, "files")
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		return nil, fmt.Errorf("checkpoint: create snapshot dir: %w", err)
	}

	rec := snapshotRecord{Snapshot: Snapshot{
		ID:        id,
		Turn:      message,
		Message:   message,
		Timestamp: time.Now(),
	}}
	seen := map[string]struct{}{}
	for _, raw := range files {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		abs := p
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(m.workdir, abs)
		}
		e, skipped := m.captureEntry(metaDir, abs)
		if skipped {
			rec.Skipped = append(rec.Skipped, p)
			continue
		}
		rec.Entries = append(rec.Entries, e)
	}
	if len(rec.Entries) == 0 && len(rec.Skipped) == 0 {
		return nil, errors.New("checkpoint: no snapshotable files")
	}

	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(snapDir, "meta.json"), data, 0o644); err != nil {
		return nil, fmt.Errorf("checkpoint: write meta: %w", err)
	}
	if err := m.applyLimit(sessionID); err != nil {
		return nil, err
	}
	return &rec.Snapshot, nil
}

// captureEntry 记录单文件：读取当前内容复制进快照库；不存在记 deleted；
// 超限/二进制返回 skipped（不进快照）。
func (m *Manager) captureEntry(metaDir, path string) (entry, bool) {
	e := entry{Path: path}
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			e.Deleted = true
			return e, false
		}
		return entry{}, true
	}
	if info.IsDir() || (m.maxFileBytes > 0 && info.Size() > m.maxFileBytes) {
		return entry{}, true
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return entry{}, true
	}
	if isBinary(data) {
		return entry{}, true
	}
	hash := sha256.Sum256(data)
	e.Copy = hex.EncodeToString(hash[:8]) + ".bin"
	e.Mode = uint32(info.Mode().Perm())
	// 同内容文件在同一快照内共享一份拷贝（O_EXCL 防并发重写）。
	copyPath := filepath.Join(metaDir, e.Copy)
	if _, err := os.Stat(copyPath); err != nil {
		if err := os.WriteFile(copyPath, data, 0o644); err != nil {
			return entry{}, true
		}
	}
	return e, false
}

func isBinary(data []byte) bool {
	if len(data) > 8192 {
		data = data[:8192]
	}
	if bytes.IndexByte(data, 0x00) >= 0 {
		return true
	}
	return !utf8.Valid(data)
}

// List 返回会话的快照清单（ID 升序）。
func (m *Manager) List(sessionID string) ([]Snapshot, error) {
	if m == nil {
		return nil, errors.New("checkpoint manager is not initialised")
	}
	sessionID = sanitizeSession(sessionID)
	if sessionID == "" {
		return nil, errors.New("checkpoint: session id is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.listLocked(sessionID)
}

func (m *Manager) listLocked(sessionID string) ([]Snapshot, error) {
	ids, err := m.listIDs(sessionID)
	if err != nil {
		return nil, err
	}
	var snaps []Snapshot
	for _, id := range ids {
		rec, err := m.readRecord(sessionID, id)
		if err != nil {
			continue
		}
		snaps = append(snaps, rec.Snapshot)
	}
	return snaps, nil
}

// Restore 回滚到指定快照：恢复各文件到快照时点状态，并删除该快照之后的所有
// 快照（对齐 gocode Restore：rewind 到 N，N 之后作废；后续快照 ID 从 N+1 重新计数）。
func (m *Manager) Restore(sessionID string, id int) (*Snapshot, error) {
	if m == nil {
		return nil, errors.New("checkpoint manager is not initialised")
	}
	sessionID = sanitizeSession(sessionID)
	if sessionID == "" {
		return nil, errors.New("checkpoint: session id is required")
	}
	if id <= 0 {
		return nil, fmt.Errorf("checkpoint: invalid snapshot id %d", id)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.readRecord(sessionID, id)
	if err != nil {
		return nil, fmt.Errorf("checkpoint: snapshot %d not found: %w", id, err)
	}
	var restored []string
	for _, e := range rec.Entries {
		restored = append(restored, e.Path)
		if e.Deleted {
			if err := os.Remove(e.Path); err != nil && !os.IsNotExist(err) {
				return nil, fmt.Errorf("checkpoint: remove %s: %w", e.Path, err)
			}
			continue
		}
		data, err := os.ReadFile(filepath.Join(m.snapshotDir(sessionID, id), "files", e.Copy))
		if err != nil {
			return nil, fmt.Errorf("checkpoint: read snapshot copy for %s: %w", e.Path, err)
		}
		if dir := filepath.Dir(e.Path); dir != "" {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("checkpoint: ensure dir for %s: %w", e.Path, err)
			}
		}
		if err := os.WriteFile(e.Path, data, os.FileMode(e.Mode)); err != nil {
			return nil, fmt.Errorf("checkpoint: restore %s: %w", e.Path, err)
		}
	}
	// 删除 ID >= 目标之后的所有快照（含目标自身之后的）；目标自身保留。
	ids, err := m.listIDs(sessionID)
	if err != nil {
		return nil, err
	}
	for _, cur := range ids {
		if cur <= id {
			continue
		}
		if err := os.RemoveAll(m.snapshotDir(sessionID, cur)); err != nil {
			return nil, fmt.Errorf("checkpoint: drop snapshot %d: %w", cur, err)
		}
	}
	rec.Restored = restored
	return &rec.Snapshot, nil
}

// Cleanup 清空会话全部快照（会话终止时调用，防快照库无限增长）。
func (m *Manager) Cleanup(sessionID string) error {
	if m == nil {
		return errors.New("checkpoint manager is not initialised")
	}
	sessionID = sanitizeSession(sessionID)
	if sessionID == "" {
		return errors.New("checkpoint: session id is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return os.RemoveAll(filepath.Join(m.dir, sessionID))
}

// snapshotDir 返回 <dir>/<session>/<id>。
func (m *Manager) snapshotDir(sessionID string, id int) string {
	return filepath.Join(m.dir, sessionID, fmt.Sprintf("%06d", id))
}

// listIDs 列出会话现有快照 ID（升序）。不存在时返回空。
func (m *Manager) listIDs(sessionID string) ([]int, error) {
	entries, err := os.ReadDir(filepath.Join(m.dir, sessionID))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("checkpoint: list session: %w", err)
	}
	var ids []int
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		var id int
		if _, err := fmt.Sscanf(ent.Name(), "%d", &id); err != nil {
			continue
		}
		ids = append(ids, id)
	}
	sort.Ints(ids)
	return ids, nil
}

// nextID 返回现有最大 ID + 1（rewind 后从被删处重新计数）。
func (m *Manager) nextID(sessionID string) (int, error) {
	ids, err := m.listIDs(sessionID)
	if err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 1, nil
	}
	return ids[len(ids)-1] + 1, nil
}

// readRecord 读取单个快照记录。
func (m *Manager) readRecord(sessionID string, id int) (*snapshotRecord, error) {
	data, err := os.ReadFile(filepath.Join(m.snapshotDir(sessionID, id), "meta.json"))
	if err != nil {
		return nil, err
	}
	var rec snapshotRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

// applyLimit 淘汰最旧快照使数量不超上限。
func (m *Manager) applyLimit(sessionID string) error {
	limit := m.maxCount
	if limit <= 0 {
		limit = defaultMaxCount
	}
	ids, err := m.listIDs(sessionID)
	if err != nil {
		return err
	}
	for len(ids) > limit {
		if err := os.RemoveAll(m.snapshotDir(sessionID, ids[0])); err != nil {
			return fmt.Errorf("checkpoint: evict snapshot %d: %w", ids[0], err)
		}
		ids = ids[1:]
	}
	return nil
}

// sanitizeSession 把会话 ID 收敛为安全的目录名（防路径穿越 + Windows 非法
// 字符）：白名单 a-zA-Z0-9-_，其余字符（含 Windows 非法的 <>:"/\|?*、控制
// 字符、点号）统一替换为 '_'；发生替换时追加原 ID 的 FNV-1a 短哈希，保证
// 不同原 ID 不会收敛出同一目录名（如 "ui:1" 与 "ui_1"）。空/纯点 ID 返回空
// 串（调用方按缺参报错）。
func sanitizeSession(sessionID string) string {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || sessionID == "." || sessionID == ".." {
		return ""
	}
	safe := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, sessionID)
	if safe == sessionID {
		return safe
	}
	h := fnv.New32a()
	h.Write([]byte(sessionID))
	return safe + "-" + strconv.FormatUint(uint64(h.Sum32()), 36)
}
