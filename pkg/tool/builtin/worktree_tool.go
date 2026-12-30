package toolbuiltin

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// 票 08：agent 主动 worktree 隔离的会话工作目录覆盖层。建树/删树语义由宿主
// 提供（SDK 保持 git 无关），本文件只做两件事：
//   - SessionWorkdirOverrides：会话 → 当前工作目录基准（进树=树根，退出=
//     恢复原值）。工具侧在解析路径前读它，把相对路径基准与默认目录从
//     沙箱根切换到覆盖值；
//   - EnterWorktree/ExitWorktree 注册壳工具：真实语义（建树回调、状态机、
//     FS 策略放行）在 pkg/api 的 executor 特判层（需要 Options 回调与
//     Runtime 状态，工具自身无从访问），直连 Executor 误调时返回明确引导
//     （与 EnterPlanMode 同款形态）。

// WorktreeCreateFunc 由宿主注入：在项目仓 projDir 下为 agent 建独立工作树，
// 返回树根绝对路径与分支名。失败（非 git 仓、git 不可用等）返回错误，由
// executor 落成可诊断的 tool result。
type WorktreeCreateFunc func(projDir, name string) (path, branch string, err error)

// SessionWorkdirOverrides 维护会话级工作目录覆盖（票 08）。进树时 Set 覆盖
// 值（并记录原值供退出恢复），退出时 Restore。不落盘——会话重启回落宿主
// 绑定的 workdir（与票 03 bash 持久 cwd 同源取舍：官方 CLI 进程退出同样
// 不保留）。
type SessionWorkdirOverrides struct {
	mu     sync.Mutex
	bySess map[string]*workdirOverride
}

type workdirOverride struct {
	original string
	current  string
}

func NewSessionWorkdirOverrides() *SessionWorkdirOverrides {
	return &SessionWorkdirOverrides{bySess: map[string]*workdirOverride{}}
}

// Set 记录覆盖：original 是进入前的基准（首次进入时固化，嵌套进入按原值
// 幂等），current 是树根。
func (s *SessionWorkdirOverrides) Set(sessionID, original, current string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bySess == nil {
		s.bySess = map[string]*workdirOverride{}
	}
	if ov, ok := s.bySess[sessionID]; ok {
		ov.current = current
		return
	}
	s.bySess[sessionID] = &workdirOverride{original: original, current: current}
}

// Restore 清除覆盖并返回进入前的基准；会话无覆盖时返回 ("", "", false)。
func (s *SessionWorkdirOverrides) Restore(sessionID string) (original, current string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ov, exists := s.bySess[sessionID]
	if !exists {
		return "", "", false
	}
	original, current = ov.original, ov.current
	delete(s.bySess, sessionID)
	return original, current, true
}

// Current 返回会话的当前覆盖值（无覆盖返回 false）。
func (s *SessionWorkdirOverrides) Current(sessionID string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ov, ok := s.bySess[sessionID]
	if !ok {
		return "", false
	}
	return ov.current, true
}

// BaseDir 返回工具解析相对路径的基准目录：有覆盖用覆盖值，否则回落 fallback
// （= 工具自身的沙箱根）。会话 ID 经 tool.SessionWorkdirKey 从 ctx 取，未注入
// 时（直连 Executor 的调用方）恒用 fallback。
func (s *SessionWorkdirOverrides) BaseDir(ctx context.Context, fallback string) string {
	if s == nil || ctx == nil {
		return fallback
	}
	sessionID := ToolSessionIDFromBuiltinCtx(ctx)
	if sessionID == "" {
		return fallback
	}
	if current, ok := s.Current(sessionID); ok {
		return current
	}
	return fallback
}

// ToolSessionIDFromBuiltinCtx 返回 executor 注入的会话 ID；未注入返回空串。
// key 经 pkg/tool 的共享类型定义（票 08），api 侧 WithToolSessionID 同源注入。
func ToolSessionIDFromBuiltinCtx(ctx context.Context) string {
	return tool.SessionIDFromContext(ctx)
}

// EnterWorktreeToolName / ExitWorktreeToolName 是 worktree 出入口工具名。
const (
	EnterWorktreeToolName = "EnterWorktree"
	ExitWorktreeToolName  = "ExitWorktree"
)

// errWorktreeNotGit 是非 git 项目建树的可诊断错误语义（宿主实现同口径；
// 测试与工具侧引导共用此值）。
// ErrWorktreeNotGit 是非 git 项目建树的可诊断错误语义（宿主实现同口径；
// 测试与工具侧引导共用此值）。
var ErrWorktreeNotGit = errors.New("项目目录不是 git 仓库，无法创建独立工作树")

// enterWorktreeTool / exitWorktreeTool 只负责注册（进模型下发列表与白名单）；
// 真实语义由 runtimeToolExecutor 在拦截链特判处理（需要宿主建树回调与会话
// workdir 状态面，工具自身无从访问）。
type enterWorktreeTool struct {
	states *SessionWorkdirOverrides
	create WorktreeCreateFunc
}

func newEnterWorktreeTool(states *SessionWorkdirOverrides) *enterWorktreeTool {
	return &enterWorktreeTool{states: states}
}

// NewEnterWorktreeTool / NewExitWorktreeTool 是 api 层注册用的导出构造（注册
// 壳无内部状态，状态面与建树回调由 executor 特判层持有）。
func NewEnterWorktreeTool() tool.Tool { return newEnterWorktreeTool(nil) }

// setCreate 注入宿主建树回调（测试装配用；生产装配在 api 层持状态面引用）。
func (t *enterWorktreeTool) setCreate(fn WorktreeCreateFunc) { t.create = fn }

func (t *enterWorktreeTool) Name() string { return EnterWorktreeToolName }

func (t *enterWorktreeTool) Description() string {
	return "进入独立 git 工作树：为当前会话创建隔离的 worktree 并把后续 bash/文件工具的工作目录切到树根，" +
		"与主工作区并排作业互不干扰。name 可选（省略时按会话确定性生成）。非 git 项目报错。" +
		"完成后调用 ExitWorktree 切回原目录；树保留，改动由用户人工归并。"
}

func (t *enterWorktreeTool) Schema() *tool.JSONSchema {
	return &tool.JSONSchema{
		Type: "object",
		Properties: map[string]interface{}{
			"name": map[string]interface{}{
				"type":        "string",
				"description": "Optional worktree name (branch suffix and directory label). Omit for a deterministic default.",
			},
		},
	}
}

func (t *enterWorktreeTool) Execute(_ context.Context, _ map[string]interface{}) (*tool.ToolResult, error) {
	return &tool.ToolResult{Success: false, Output: "EnterWorktree 只能在 Runtime 会话内由权限链处理，直连 Executor 调用不受支持"}, nil
}

type exitWorktreeTool struct {
	states *SessionWorkdirOverrides
}

func newExitWorktreeTool(states *SessionWorkdirOverrides) *exitWorktreeTool {
	return &exitWorktreeTool{states: states}
}

// NewExitWorktreeTool 是 api 层注册用的导出构造。
func NewExitWorktreeTool() tool.Tool { return newExitWorktreeTool(nil) }

func (t *exitWorktreeTool) Name() string { return ExitWorktreeToolName }

func (t *exitWorktreeTool) Description() string {
	return "退出独立工作树：把本会话 bash/文件工具的工作目录切回进入 EnterWorktree 前的目录。" +
		"工作树本身保留（未提交改动不丢弃），归并由用户人工完成。未进入工作树时调用报错。"
}

func (t *exitWorktreeTool) Schema() *tool.JSONSchema {
	return &tool.JSONSchema{Type: "object", Properties: map[string]interface{}{}}
}

func (t *exitWorktreeTool) Execute(_ context.Context, _ map[string]interface{}) (*tool.ToolResult, error) {
	return &tool.ToolResult{Success: false, Output: "ExitWorktree 只能在 Runtime 会话内由权限链处理，直连 Executor 调用不受支持"}, nil
}

// applyWorkdirOverride 把会话 workdir 覆盖接线到既有工具（票 08）：bash 的
// 持久 cwd 基准、read/write/edit/view_image/glob/grep 的路径解析基准在会话
// 进入 worktree 后切到树根。注册完成后调用一次；registry 里不存在对应工具
// 时跳过（EnabledBuiltinTools 裁剪面）。
// ApplyWorkdirOverride 把会话 workdir 覆盖接线到既有工具（票 08）：bash 的
// 持久 cwd 基准、read/write/edit/view_image/glob/grep 的路径解析基准在会话
// 进入 worktree 后切到树根。New() 装配期调用一次；registry 里不存在对应
// 工具时跳过（EnabledBuiltinTools 裁剪面）。
func ApplyWorkdirOverride(registry *tool.Registry, overrides *SessionWorkdirOverrides) {
	if registry == nil || overrides == nil {
		return
	}
	if bash := lookupBashTool(registry); bash != nil {
		bash.SetSessionWorkdir(overrides)
	}
	for _, name := range []string{"read", "write", "edit", "view_image", "glob", "grep"} {
		impl, err := registry.Get(name)
		if err != nil {
			continue
		}
		switch t := impl.(type) {
		case interface{ SetSessionWorkdirOverride(*SessionWorkdirOverrides) }:
			t.SetSessionWorkdirOverride(overrides)
		}
	}
}

func lookupBashTool(registry *tool.Registry) *BashTool {
	impl, err := registry.Get("bash")
	if err != nil {
		return nil
	}
	bash, _ := impl.(*BashTool)
	return bash
}

// AllowWorktreePath 把树根追加进 FS 策略放行面（票 08）：树目录通常落项目
// 工作区外，沙箱会话在树内读写的前提是策略放行；无策略或策略无 Allow 能力
//（自定义实现）时静默跳过——沙箱关闭会话本无边界。
func AllowWorktreePath(policy sandbox.FileSystemPolicy, path string) {
	type allower interface{ Allow(string) }
	if a, ok := policy.(allower); ok {
		a.Allow(path)
	}
}

// TrimWorktreeName 清洗会话/用户提供的树名：只留字母数字连字符下划线，防止
// 路径穿越（name 拼进树目录路径与分支名）。api 层 executor 特判在把 name
// 交给宿主建树回调前调用。
func TrimWorktreeName(name string) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		}
	}
	return b.String()
}
