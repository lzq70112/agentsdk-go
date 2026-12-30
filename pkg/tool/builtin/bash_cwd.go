package toolbuiltin

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
)

// bashCwdStore 维护 per-session 的持久工作目录（票 03）：bash 命令在同一会话
// 的调用间 cd 持久（官方 Bash 语义）。不落盘——会话重启回落 workdir，与官方
// CLI 进程退出不保留 cwd 一致；跨进程恢复场景由宿主显式传 workdir 覆盖。
type bashCwdStore struct {
	mu   sync.RWMutex
	cwds map[string]string // sessionID -> 持久 cwd（绝对路径）
}

func newBashCwdStore() *bashCwdStore {
	return &bashCwdStore{cwds: map[string]string{}}
}

func (s *bashCwdStore) get(sessionID string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cwd, ok := s.cwds[sessionID]
	return cwd, ok
}

func (s *bashCwdStore) set(sessionID, cwd string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cwds[sessionID] = cwd
}

func (s *bashCwdStore) clearAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cwds = map[string]string{}
}

// bashCwdProbeMarker 输出标记包裹探测 pwd：与命令自身输出隔离，避免模型
// 输出内容恰好是路径时误判。探测 pwd 附加在物化脚本末尾执行。
const bashCwdProbeMarker = "__AGENTSDK_CWD__"

// bashPrependCwdProbe 在物化脚本开头安装 EXIT trap 做 pwd 探测（票 03）：
// trap 必须在任何命令之前安装——否则（bash 实测）命令失败后 trap 行吞掉
// 非零退出码，破坏对齐 Claude Code 的非零退出语义；前置安装则 EXIT 保留
// 原退出码且探测必执行。cygpath 把 Windows Git Bash 的 POSIX 路径转回
// Windows 路径（FS 策略按 Windows 路径判定），无 cygpath 的环境回落 pwd。
func bashPrependCwdProbe(script string) string {
	return fmt.Sprintf("trap 'printf \"\\n%s%%s\\n\" \"$(cygpath -w \"$(pwd)\" 2>/dev/null || pwd)\"' EXIT\n", bashCwdProbeMarker) + script
}

// bashMaterializeScriptWithProbe 物化命令脚本并前置 pwd 探测 trap（票 03）。
func bashMaterializeScriptWithProbe(command string) (string, func(), error) {
	return bashMaterializeScript(bashPrependCwdProbe(command))
}

// bashExtractCwd 从命令输出中提取探测 pwd 并剥离探测行；未探测到返回空串。
func bashExtractCwd(output string) (cwd, cleaned string) {
	idx := strings.LastIndex(output, bashCwdProbeMarker)
	if idx < 0 {
		return "", output
	}
	rest := output[idx+len(bashCwdProbeMarker):]
	if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
		rest = rest[:nl]
	}
	cwd = strings.TrimSpace(rest)
	cleaned = strings.TrimRight(output[:idx], "\r\n") + output[idx+len(bashCwdProbeMarker)+len(rest):]
	return cwd, cleaned
}

// updateSessionCwd 命令结束后探测更新持久 cwd（探测行已由物化层追加）：
//   - 仅前台/流式路径调用（后台 job 生命周期长且并发，不更新，语义明确）；
//   - 探测目录必须存在且通过 FS 策略（越界/已删除拒绝更新并保持原值）；
//   - 显式 workdir 的调用不更新持久 cwd（模型显式指定即一次性语义）。
//
// 返回剥离探测行后的输出与越界被拒时的说明文字（note 非空时由调用方记入
// 结果 data["cwd_note"]，向模型说明 cwd 未更新的原因）。
func (b *BashTool) updateSessionCwd(ctx context.Context, explicitWorkdir bool, output string) (cleanedOutput, note string) {
	if explicitWorkdir {
		return output, ""
	}
	cwd, cleaned := bashExtractCwd(output)
	if cwd == "" {
		return cleaned, ""
	}
	if !filepath.IsAbs(cwd) {
		return cleaned, ""
	}
	if _, err := os.Stat(cwd); err != nil {
		return cleaned, ""
	}
	if b.policy != nil {
		if err := b.policy.Validate(cwd); err != nil {
			return cleaned, fmt.Sprintf("cwd unchanged: %s (denied by sandbox policy)", cwd)
		}
	}
	prev, _ := b.cwdStore.get(bashSessionID(ctx))
	b.cwdStore.set(bashSessionID(ctx), cwd)
	if b.cwdChanged != nil && prev != cwd {
		// 票 05：仅目录实际变化时通知（from 为空 = 会话首次记账）。
		b.cwdChanged(bashSessionID(ctx), prev, cwd)
	}
	return cleaned, ""
}

// persistentWorkdir 计算本次调用的起始目录与 cwd 探测开关：
//   - 显式 workdir（非空）= 一次性语义，用显式值、不探测不更新（false）；
//   - 否则有持久 cwd 用持久 cwd（探测开启），没有用 root（探测开启——探测
//     结果即"未 cd 仍在 root"，set 一次无副作用且简化逻辑）。
//
// 票 08：root 传参前先查会话 workdir 覆盖（EnterWorktree 进树后基准切树根）。
func (b *BashTool) persistentWorkdir(ctx context.Context, params map[string]interface{}, root string) (dir string, explicit bool, err error) {
	if b.workdirOverride != nil {
		if base := b.workdirOverride.BaseDir(ctx, root); base != root {
			root = base
		}
	}
	if raw, ok := params["workdir"]; ok && raw != nil {
		value, err := coerceString(raw)
		if err != nil {
			return "", false, fmt.Errorf("workdir must be string: %w", err)
		}
		if strings.TrimSpace(value) != "" {
			return "", true, nil
		}
	}
	if cwd, ok := b.cwdStore.get(bashSessionID(ctx)); ok {
		return cwd, false, nil
	}
	return root, false, nil
}

// SetCwdChanged 注入持久 cwd 变化回调（票 05）：探测发现会话 cwd 变化时以
// (sessionID, from, to) 通知 api 层发 CwdChanged 事件。nil = 清除（旧行为）。
func (b *BashTool) SetCwdChanged(fn func(sessionID, from, to string)) {
	if b == nil {
		return
	}
	b.cwdChanged = fn
}

// SetSessionWorkdir 注入会话工作目录覆盖层（票 08）：EnterWorktree 进树后
// bash 的起始目录基准切到树根。nil = 清除（旧行为）。
func (b *BashTool) SetSessionWorkdir(o *SessionWorkdirOverrides) {
	if b == nil {
		return
	}
	b.workdirOverride = o
}

// ClearAllSessionCwd 清空全部会话持久 cwd（票 08 进树/退出时由 api 层调用）：
// bash 侧 sessionID 来自 ctx 中间件态、api 侧来自会话字段，两端取值路径不同，
// 按单 key 重置可能落空；cwdStore 是进程内小状态面，进/退树时整体清空后
// 各会话自然回落自身基准（root 或覆盖层），无跨会话副作用。
func (b *BashTool) ClearAllSessionCwd() {
	if b == nil || b.cwdStore == nil {
		return
	}
	b.cwdStore.clearAll()
}

// SandboxPolicy 返回 bash 的 FS 策略（票 08：api 层进树时把树根 Allow 进
// 同一策略面；无策略返回 nil）。
func (b *BashTool) SandboxPolicy() sandbox.FileSystemPolicy {
	if b == nil {
		return nil
	}
	return b.policy
}
