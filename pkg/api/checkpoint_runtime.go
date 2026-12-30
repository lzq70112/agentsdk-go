package api

import (
	"errors"
	"strings"
	"sync"

	"github.com/lzq70112/agentsdk-go/pkg/checkpoint"
)

// 票 05：Checkpoint/回滚（文件快照 + rewind）。写类工具（write/edit）执行前
// 自动按 turn 粒度建快照（上限 100，超限淘汰最旧），宿主可经 Rewind 恢复文件
// 状态。自实现文件快照 + WAL，不绑定 git（快照生命周期参照 gocode internal/
// checkpoint 语义重写；存储为内容拷贝 + meta.json）。配置 WithCheckpointStore
// 即启用，未配置时全部挂点短路、行为与历史版本一致。

// checkpointToolNames 是需要写前快照的工具（写入面）。NotebookEdit 为票 07
// 新增写入面：notebook 落盘前同样自动快照（full-parity checkpoint 语义覆盖）。
var checkpointToolNames = map[string]struct{}{
	"write":        {},
	"edit":         {},
	"notebookedit": {},
}

// checkpointParamsPath 提取写类工具的目标文件参数（file_path / notebook_path）。
func checkpointParamsPath(params map[string]any) (string, bool) {
	raw, ok := params["file_path"]
	if !ok {
		// NotebookEdit（票 07）以 notebook_path 指向目标文件。
		raw, ok = params["notebook_path"]
		if !ok {
			return "", false
		}
	}
	switch v := raw.(type) {
	case string:
		p := strings.TrimSpace(v)
		return p, p != ""
	case map[string]interface{}:
		// 内置 schema 的 file_path 是 {"path": ..., "is_absolute": ...} 变体
		// 时取 path 键。
		if inner, ok := v["path"].(string); ok {
			p := strings.TrimSpace(inner)
			return p, p != ""
		}
	}
	return "", false
}

// checkpointManagerFor 返回会话的快照管理器（未启用返回 nil）。
func (rt *Runtime) checkpointManagerFor(sessionID string) *checkpoint.Manager {
	if rt == nil || rt.checkpoints == nil {
		return nil
	}
	return rt.checkpoints.forSession(sessionID)
}

// snapshotBeforeWrite 是 runtimeToolExecutor 的写前快照挂点：调用是 write/edit
// 时按会话建快照。失败仅记日志：快照是旁路保护，阻塞正常写入会让一次快照故障
// 放大成工具故障。
func (t *runtimeToolExecutor) snapshotBeforeWrite(toolName string, params map[string]any) {
	if t == nil || t.checkpoints == nil {
		return
	}
	if _, ok := checkpointToolNames[canonicalToolName(toolName)]; !ok {
		return
	}
	path, ok := checkpointParamsPath(params)
	if !ok {
		return
	}
	if _, err := t.checkpoints.forSession(t.sessionID).Create(t.sessionID, []string{path}, toolName); err != nil {
		runtimeLogger.warnf("[api:checkpoint] snapshot before %s failed: session=%s err=%v", toolName, t.sessionID, err)
	}
}

// sessionCheckpointManagers 管理会话 → 快照管理器（随会话清理释放）。
type sessionCheckpointManagers struct {
	mu       sync.Mutex
	store    string
	workdir  string
	managers map[string]*checkpoint.Manager
}

func newSessionCheckpointManagers(store, workdir string) *sessionCheckpointManagers {
	return &sessionCheckpointManagers{store: store, workdir: workdir, managers: map[string]*checkpoint.Manager{}}
}

func (s *sessionCheckpointManagers) forSession(sessionID string) *checkpoint.Manager {
	sessionID = strings.TrimSpace(sessionID)
	if s == nil || s.store == "" || sessionID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if mgr, ok := s.managers[sessionID]; ok {
		return mgr
	}
	mgr := checkpoint.NewManagerWithWorkdir(s.store, s.workdir)
	s.managers[sessionID] = mgr
	return mgr
}

func (s *sessionCheckpointManagers) release(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if s == nil || sessionID == "" {
		return
	}
	s.mu.Lock()
	mgr, ok := s.managers[sessionID]
	delete(s.managers, sessionID)
	s.mu.Unlock()
	// 会话终止（ClearSession/容量淘汰）即清盘：释放内存引用并删除磁盘上的
	// 全部快照，防快照库无限增长。
	if ok && mgr != nil {
		_ = mgr.Cleanup(sessionID)
	}
}

// ListCheckpoints 返回会话的快照清单（ID 升序）。未启用快照库时报错。
func (rt *Runtime) ListCheckpoints(sessionID string) ([]checkpoint.Snapshot, error) {
	mgr := rt.checkpointManagerFor(sessionID)
	if mgr == nil {
		return nil, errors.New("checkpoint store is not configured (set WithCheckpointStore)")
	}
	return mgr.List(sessionID)
}

// Rewind 把会话工作目录回滚到指定快照：恢复文件状态并作废该快照之后的快照。
// 恢复涉及的文件条目从会话文件状态表中作废（缓存指纹/已读视图随文件回滚一
// 并失效，强制模型重新 read 后再 edit/write，避免 stale 指纹误拒）。后续
// Run 的转写在此基础上继续（历史不改写）。
func (rt *Runtime) Rewind(sessionID string, snapshotID int) (*checkpoint.Snapshot, error) {
	mgr := rt.checkpointManagerFor(sessionID)
	if mgr == nil {
		return nil, errors.New("checkpoint store is not configured (set WithCheckpointStore)")
	}
	snap, err := mgr.Restore(sessionID, snapshotID)
	if err != nil {
		return nil, err
	}
	if rt.fileStates != nil {
		state := rt.fileStates.forSession(sessionID)
		for _, path := range snap.Restored {
			state.DeleteEntry(path)
		}
	}
	return snap, nil
}
