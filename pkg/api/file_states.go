package api

import (
	"strings"
	"sync"

	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// sessionFileStates 管理会话 → 文件状态表（read/edit/write 的先读后写前置与
// 外部修改检测）。表必须跨回合存活：runtimeToolExecutor 每回合重建，若表随
// 回合新建，"上一回合 read、这一回合 edit"会被误拒为未读。表随会话清理
// （ClearSession / 会话淘汰）。
type sessionFileStates struct {
	mu     sync.Mutex
	tables map[string]*tool.FileState
}

func newSessionFileStates() *sessionFileStates {
	return &sessionFileStates{tables: map[string]*tool.FileState{}}
}

// forSession 返回该会话的状态表，不存在则创建。sessionID 为空返回 nil
// （无会话标识的调用方跳过守卫，向后兼容直连 Executor 的场景）。
func (s *sessionFileStates) forSession(sessionID string) *tool.FileState {
	sessionID = strings.TrimSpace(sessionID)
	if s == nil || sessionID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := s.tables[sessionID]; ok {
		return st
	}
	st := tool.NewFileState()
	s.tables[sessionID] = st
	return st
}

// release 释放会话的状态表（会话清空或被淘汰时调用，防泄漏）。
func (s *sessionFileStates) release(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if s == nil || sessionID == "" {
		return
	}
	s.mu.Lock()
	delete(s.tables, sessionID)
	s.mu.Unlock()
}
