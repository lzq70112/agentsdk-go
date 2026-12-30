package api

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/hooks"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
	toolbuiltin "github.com/lzq70112/agentsdk-go/pkg/tool/builtin"
)

// 票 08：EnterWorktree/ExitWorktree——agent 会话中途主动进入/退出独立 git
// 工作树。形态对齐票 09 plan 模式出入口（注册壳工具 + executor 特判）：
//   - 建树语义由宿主经 Options.WorktreeCreateFunc 注入（SDK 保持 git 无关，
//     宿主 im/worktree.go 复用线程工作树的既有建树链）；
//   - 进入后：会话 workdir 覆盖置为树根（bash 持久 cwd 基准与文件工具相对
//     路径基准一并切换，toolbuiltin.SessionWorkdirOverrides），并把树根
//     Allow 进会话 FS 策略（树目录通常在项目工作区外，沙箱会话树内读写
//     的前提）；
//   - 退出：恢复进入前基准，树保留不删（改动人工归并，与宿主「fork 改动
//     人工归并」取舍一致）；
//   - 非 git 项目：宿主回调返回可诊断错误（对照 im/worktree.go 中文报错口
//     径），原样透传不回落——按票面语义不回落到共享目录（回落会造成模型
//     误以为已在隔离树里写主工作区）；
//   - 会话 resume/fork：覆盖态不持久化，重启后回落宿主绑定的会话 workdir
//     （与票 03 bash 持久 cwd 同源取舍），树仍在盘、可再次 EnterWorktree
//     指向它或由用户清理。

// sessionWorktreeState 是单个会话的 worktree 态：inTree 表示当前处于树内；
// origin 记录进入前的工作目录基准（退出恢复用）；path/branch 是树元数据，
// 随结果回显给模型。
type sessionWorktreeState struct {
	inTree bool
	origin string
	path   string
	branch string
}

// sessionWorktreeStates 是 Runtime 级的会话 worktree 态登记表（对齐
// planModeStates 的会话隔离形态）：同一 Runtime 的多个会话各自独立。
type sessionWorktreeStates struct {
	mu       sync.Mutex
	sessions map[string]*sessionWorktreeState
}

func newSessionWorktreeStates() *sessionWorktreeStates {
	return &sessionWorktreeStates{sessions: map[string]*sessionWorktreeState{}}
}

func (s *sessionWorktreeStates) get(sessionID string) (sessionWorktreeState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.sessions[sessionID]
	if !ok {
		return sessionWorktreeState{}, false
	}
	return *st, true
}

// enter 记录会话进入树：origin 取当前覆盖基准（嵌套进入不覆盖首次 origin，
// 退出回到最初的目录），返回是否首次进入（幂等语义）。
func (s *sessionWorktreeStates) enter(sessionID, origin, path, branch string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := s.sessions[sessionID]; ok && st.inTree {
		return false
	}
	s.sessions[sessionID] = &sessionWorktreeState{inTree: true, origin: origin, path: path, branch: branch}
	return true
}

// exit 结束会话树内态并返回树元数据；会话不在树内时返回 false。
func (s *sessionWorktreeStates) exit(sessionID string) (sessionWorktreeState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.sessions[sessionID]
	if !ok || !st.inTree {
		return sessionWorktreeState{}, false
	}
	st.inTree = false
	return *st, true
}

// handleWorktreeTool 在 mode 拦截之后、PreToolUse 之前处理 worktree 出入口：
// 两者是目录切换语义（非读写操作），不适用 plan 只读门；但 plan 态下 Enter
// 会改工作目录（影响后续所有工具的基准），从严处理——plan 只读态拒绝进入。
func (t *runtimeToolExecutor) handleWorktreeTool(
	ctx context.Context,
	call model.ToolCall,
	denied func(error) (*tool.CallResult, error),
	appendResult func(string),
) (bool, *tool.CallResult, error) {
	if t.worktrees == nil {
		return false, nil, nil
	}
	switch canonicalToolName(call.Name) {
	case canonicalToolName(toolbuiltin.EnterWorktreeToolName):
		return t.handleEnterWorktree(ctx, call, denied, appendResult)
	case canonicalToolName(toolbuiltin.ExitWorktreeToolName):
		return t.handleExitWorktree(ctx, call, denied, appendResult)
	}
	return false, nil, nil
}

// worktreeCreate resolves the host create callback: tool shell carries the
// states reference; the runtime Options callback is wired at New() time onto
// the tool via setWorktreeCreate.
func (t *runtimeToolExecutor) worktreeCreate() toolbuiltin.WorktreeCreateFunc {
	return t.worktreeCreateFn
}

func (t *runtimeToolExecutor) handleEnterWorktree(
	ctx context.Context,
	call model.ToolCall,
	denied func(error) (*tool.CallResult, error),
	appendResult func(string),
) (bool, *tool.CallResult, error) {
	if t.effectivePermMode() == "plan" {
		res, err := denied(fmt.Errorf("%w: %q changes the session working directory and is not available in plan mode: exit plan mode (via ExitPlanMode approval) first", ErrToolUseDenied, toolbuiltin.EnterWorktreeToolName))
		return true, res, err
	}
	create := t.worktreeCreate()
	if create == nil {
		res, err := denied(fmt.Errorf("%w: %q is not configured: the host did not provide a worktree creation callback (Options.WorktreeCreateFunc); worktree isolation is unavailable in this runtime", ErrToolUseDenied, toolbuiltin.EnterWorktreeToolName))
		return true, res, err
	}
	prev, inTree := t.worktrees.get(t.sessionID)
	if inTree && prev.inTree {
		res, err := denied(fmt.Errorf("%w: session is already inside worktree %s (%s); call ExitWorktree first", ErrToolUseDenied, prev.path, prev.branch))
		return true, res, err
	}
	name := strings.TrimSpace(stringParam(call.Arguments, "name"))
	if name == "" {
		// 确定性缺省名：会话 ID 尾段（时间戳形态）已足够区分。
		name = strings.TrimPrefix(t.sessionID, "session-")
		if name == "" || len(name) > 40 {
			name = fmt.Sprintf("wt-%d", time.Now().UnixMilli())
		}
	}
	name = toolbuiltin.TrimWorktreeName(name)
	if name == "" {
		name = fmt.Sprintf("wt-%d", time.Now().UnixMilli())
	}
	// 进入前基准：优先既有覆盖基准（已在树内不可能，上面已拒），否则会话
	// 绑定的项目 workdir（宿主 SessionWorkdir 回调，多项目部署下与沙箱根
	// 不同——建树判仓必须落在会话仓上），最后回落沙箱根。
	origin := t.root
	if base, ok := t.workdirOverrideBase(); ok {
		origin = base
	} else if t.sessionWorkdir != nil {
		if wd := strings.TrimSpace(t.sessionWorkdir(t.sessionID)); wd != "" {
			origin = wd
		}
	}
	path, branch, err := create(origin, name)
	if err != nil {
		res, err2 := denied(fmt.Errorf("%w: EnterWorktree failed: %v", ErrToolUseDenied, err))
		return true, res, err2
	}
	t.worktrees.enter(t.sessionID, origin, path, branch)
	// 会话 workdir 覆盖置为树根：bash 持久 cwd 基准与文件工具相对路径基准
	// 一并切换（overrides 与 states 同一实例，New() 装配）。
	if t.workdirOverrides != nil {
		t.workdirOverrides.Set(t.sessionID, origin, path)
	}
	// 树根放行进 FS 策略：树目录在项目工作区外时，沙箱会话树内读写的门槛。
	if t.sandboxPolicy != nil {
		toolbuiltin.AllowWorktreePath(t.sandboxPolicy, path)
	}
	_ = ctx
	// bash 持久 cwd 同步切到树根：会话此前 cd 过时旧 cwd 指向主工作区，
	// 不切会让下一调 bash 仍在旧目录。
	t.resetBashSessionCwd(path)
	// 票 05 遗留复核：进树成功点发 WorktreeCreate + DirectoryAdded + CwdChanged
	//（source=worktree_enter）。旁路事件，失败仅记日志。
	t.emitWorktreeHooks(hooks.WorktreeCreate, hooks.DirectoryAddedPayload{
		Path:   path,
		Source: "worktree_enter",
	}, hooks.CwdChangedPayload{
		From:   origin,
		To:     path,
		Source: "worktree_enter",
	}, path, branch)
	output := fmt.Sprintf("已进入独立工作树：%s（分支 %s）。\nbash 与文件工具的工作目录已切到树根；完成后调用 ExitWorktree 切回 %s。树保留，改动由用户人工归并。", path, branch, origin)
	appendResult(output)
	now := time.Now()
	return true, &tool.CallResult{
		Call:        tool.Call{Name: call.Name, Params: call.Arguments, SessionID: t.sessionID},
		Result:      &tool.ToolResult{Success: true, Output: output, Data: map[string]any{"worktree_path": path, "branch": branch}},
		StartedAt:   now,
		CompletedAt: now,
	}, nil
}

func (t *runtimeToolExecutor) handleExitWorktree(
	ctx context.Context,
	call model.ToolCall,
	denied func(error) (*tool.CallResult, error),
	appendResult func(string),
) (bool, *tool.CallResult, error) {
	st, inTree := t.worktrees.exit(t.sessionID)
	if !inTree {
		res, err := denied(fmt.Errorf("%w: %q requires an active worktree session: call EnterWorktree first", ErrToolUseDenied, toolbuiltin.ExitWorktreeToolName))
		return true, res, err
	}
	origin := st.origin
	if t.workdirOverrides != nil {
		if _, _, ok := t.workdirOverrides.Restore(t.sessionID); ok {
			// 覆盖已清，基准回落宿主绑定 workdir / 沙箱根。
		}
	}
	t.resetBashSessionCwd(origin)
	// 票 05 遗留复核：退树点发 WorktreeRemove + CwdChanged（source=worktree_exit）。
	// 树保留在盘，Remove 指会话退出树内态（官方语义即离开工作树），非删树。
	t.emitWorktreeHooks(hooks.WorktreeRemove, hooks.DirectoryAddedPayload{}, hooks.CwdChangedPayload{
		From:   st.path,
		To:     origin,
		Source: "worktree_exit",
	}, st.path, st.branch)
	output := fmt.Sprintf("已退出工作树 %s，工作目录切回 %s。工作树保留在原处（分支 %s），未提交改动不丢弃，归并由用户人工完成。", st.path, origin, st.branch)
	appendResult(output)
	now := time.Now()
	return true, &tool.CallResult{
		Call:        tool.Call{Name: call.Name, Params: call.Arguments, SessionID: t.sessionID},
		Result:      &tool.ToolResult{Success: true, Output: output, Data: map[string]any{"restored_dir": origin, "worktree_path": st.path}},
		StartedAt:   now,
		CompletedAt: now,
	}, nil
}

// emitWorktreeHooks 发布工作树出入口的旁路 hooks 事件（票 05 遗留复核）：
// 主事件（WorktreeCreate/Remove）+ 进树附带的 DirectoryAdded + 两端的
// CwdChanged。失败仅记日志，不影响工具结果。
func (t *runtimeToolExecutor) emitWorktreeHooks(main hooks.EventType, dirAdded hooks.DirectoryAddedPayload, cwd hooks.CwdChangedPayload, path, branch string) {
	if t.hooks == nil {
		return
	}
	publish := func(evt hooks.Event, what string) {
		if err := t.hooks.publish(evt); err != nil {
			runtimeLogger.warnf("[api:worktree] %s hook failed: session=%s err=%v", what, t.sessionID, err)
		}
	}
	publish(hooks.Event{Type: main, Payload: hooks.WorktreeEventPayload{Path: path, Branch: branch}}, string(main))
	if dirAdded.Path != "" {
		publish(hooks.Event{Type: hooks.DirectoryAdded, Payload: dirAdded}, "DirectoryAdded")
	}
	if cwd.From != cwd.To {
		publish(hooks.Event{Type: hooks.CwdChanged, Payload: cwd}, "CwdChanged")
	}
}

// workdirOverrideBase 返回会话当前覆盖基准（无覆盖返回 false）。
func (t *runtimeToolExecutor) workdirOverrideBase() (string, bool) {
	if t.workdirOverrides == nil {
		return "", false
	}
	return t.workdirOverrides.Current(t.sessionID)
}

// resetBashSessionCwd 进树/退出时清空 bash 持久 cwd（bash 工具未注册或为
// 自定义 tools 面时跳过）。bash 侧 sessionID 取自 ctx 中间件态、api 侧取自
// 会话字段，两端 key 取值路径不同，按单 key 重置可能落空（残留旧树 cwd）；
// 清空后各会话自然回落自身基准（root 或覆盖层），下次 bash 探测重建。
func (t *runtimeToolExecutor) resetBashSessionCwd(dir string) {
	if t.bashTool != nil {
		t.bashTool.ClearAllSessionCwd()
	}
}

// stringParam 取字符串参数（缺省/非串返回空串）。
func stringParam(args map[string]any, key string) string {
	if args == nil {
		return ""
	}
	s, _ := args[key].(string)
	return s
}
