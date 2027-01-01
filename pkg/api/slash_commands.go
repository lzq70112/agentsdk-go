package api

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// 本文件实现剩余缺口票 13 的 Runtime 手动压缩面（/compact 宿主命令的 SDK
// 侧执行体）：复用阈值压缩（maybeCompact）的摘要/替换/归档/事件链路，仅把
// 触发判断从「token 水位」换成「无条件 + 最小条数守卫」。
//
// 守卫：会话忙（在途回合）拒绝——压缩改写 History，与在途回合的写入互踩；
// 历史没有可压缩区间（未加载或条数不足，含已被并发请求压过）时按票 12 ②
// 幂等成功返回（compacted=false、无错），宿主据此回「当前上下文没有可压缩
// 的历史」之外的成功态文案（实际未执行压缩）。

// CompactSession 手动压缩指定会话的历史：无论 token 水位是否达到阈值，只要
// 存在可压缩区间就执行一次压缩（摘要 + 保留最近 PreserveCount 条 + 归档 +
// Pre/PostCompact 事件，trigger="manual"）。返回是否实际压缩与摘要字符数。
//
// 返回的错误（errors.Is 可判别）：
//   - ErrSessionBusy：会话有在途回合；
//   - ErrCompactNothingToCompact：会话未加载；
//   - 其他：摘要模型调用失败等。
func (rt *Runtime) CompactSession(ctx context.Context, sessionID string) (compacted bool, summaryChars int, err error) {
	if rt == nil || rt.compactor == nil {
		return false, 0, errors.New("api: compaction is not enabled (AutoCompact disabled)")
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return false, 0, errors.New("api: session id is empty")
	}
	if rt.SessionBusy(sessionID) {
		return false, 0, fmt.Errorf("%w: session %s has an active run", ErrSessionBusy, sessionID)
	}
	hist, ok := rt.histories.Loaded(sessionID)
	if !ok {
		return false, 0, fmt.Errorf("%w: session %s is not loaded", ErrCompactNothingToCompact, sessionID)
	}
	mdl := rt.opts.Model
	if mdl == nil {
		return false, 0, errors.New("api: compaction enabled but model is nil")
	}
	compacted, chars, err := rt.compactor.manualCompactWithFocus(ctx, hist, mdl, sessionID, "")
	return compacted, chars, err
}

// manualCompact 是 maybeCompact 的无条件变体：跳过 token 水位触发判断，其余
// （工具事务 span 回退、stripToolIO 摘要、Replace、归档、Pre/PostCompact 事件、
// 保留窗口）与阈值路径逐行同构。锁语义同 maybeCompact（compactor.mu 串行化，
// 与回合内压缩互斥）。
func (c *compactor) manualCompact(ctx context.Context, hist *message.History, mdl model.Model, sessionID string) (bool, int, error) {
	return c.manualCompactWithFocus(ctx, hist, mdl, sessionID, "")
}

// manualCompactWithFocus 是 manualCompact 的 focus 变体（票 01）：focus 非空时
// 拼入摘要 prompt 的侧重指令段；其余链路与 manualCompact 逐行同构。
//
// 票 12 ② 幂等语义：历史已无可压缩区间（条数不足，或已被并发/先行请求压缩
// 过）时返回 (false, 0, nil)——幂等成功而非 ErrCompactNothingToCompact。后者的
// 语义收窄为「会话未加载」（Runtime.CompactSession 入口处仍会报）。
func (c *compactor) manualCompactWithFocus(ctx context.Context, hist *message.History, mdl model.Model, sessionID, focus string) (bool, int, error) {
	if c == nil || hist == nil || !c.cfg.Enabled {
		return false, 0, errors.New("api: compaction is not enabled")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if mdl == nil {
		return false, 0, errors.New("api: compaction enabled but model is nil")
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	snapshot := hist.All()
	preserve := c.cfg.PreserveCount
	// 票 12 ②：manualCompactWithFocus 全程持 compactor.mu，同会话并发两次
	// /compact 在此天然串行——后到者看到的已是压缩后历史（无可压区间），按
	// 幂等成功返回（compacted=false、无错），不误报 ErrCompactNothingToCompact：
	// 「本次已被先行请求压过」是正常成功路径，宿主不应回「没有可压缩」误导
	// 用户，也不得对已压缩历史再压一次（双倍模型成本）。
	if preserve >= len(snapshot) {
		return false, 0, nil
	}

	cut := len(snapshot) - preserve
	for _, span := range toolTransactionSpans(snapshot) {
		if span.start < cut && cut < span.end {
			cut = span.start
			break
		}
	}
	if cut <= 0 {
		return false, 0, nil
	}

	// 触发方式 manual：与 threshold 同链路、不同标记，宿主归档与事件侧可区分。
	c.emitPreCompact(sessionID, CompactTriggerManual)
	summary, err := compressMessagesWithExtra(ctx, mdl, stripToolIO(snapshot[:cut]), buildCompactExtraPrompt(focus, c.compactInstructions))
	if err != nil {
		return false, 0, err
	}
	summary = strings.TrimSpace(summary)
	if summary == "" {
		return false, 0, errors.New("api: manual compaction produced an empty summary")
	}
	// 票 06：手动压缩成功即清零该会话的连续失败计数并解除熔断——手动通道
	// 本身不受熔断限制（保留用户主动权），成功则说明压缩链路恢复可用。
	c.thrashings.recordSuccess(sessionID)

	out := make([]message.Message, 0, 1+preserve)
	out = append(out, compactSummaryMessage(summary))
	out = append(out, snapshot[cut:]...)
	hist.Replace(out)
	c.notifyArchive(sessionID, CompactTriggerManual, snapshot[:cut], snapshot[cut:])
	c.emitPostCompact(sessionID, CompactTriggerManual, len(summary))
	runtimeLogger.printf("[compact] manual: before=%d after=%d summaryChars=%d", len(snapshot), len(out), len(summary))
	return true, len(summary), nil
}

// RuntimeMemoryDir 返回指定会话的 auto 记忆桶绝对路径与可用性。Memory 禁用
// 或未配置目录时 ok=false（宿主 /memory 命令据此回复不可用，而非伪装成空
// 清单）。会话 ID 必传：PerSession 桶按会话派生，BucketKey 宿主回调在此生效。
func (rt *Runtime) MemoryBucketDir(sessionID string) (dir string, ok bool) {
	if rt == nil || rt.memory == nil || rt.memory.store == nil {
		return "", false
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return "", false
	}
	return rt.memory.store.sessionBucketDir(sessionID), true
}

// ErrCompactNothingToCompact 表示会话历史没有可压缩区间（未加载或条数不足）。
var ErrCompactNothingToCompact = errors.New("api: nothing to compact")
func (rt *Runtime) MCPPromptCommands() []tool.MCPPromptCommandEntry {
	if rt == nil || rt.registry == nil {
		return nil
	}
	return rt.registry.MCPPromptCommands()
}

// ExecuteMCPPrompt 执行一次 prompts/get（宿主 /mcp:<server>:<prompt> 命令的
// 执行体）：按名字找到能力面工具并执行，args 以字符串键值传入（schema 校验
// 由 executor 链路负责）。toolName 形如 prompt__<server>__<name>（与
// MCPPromptCommands 返回的 ToolName 一致）。
func (rt *Runtime) ExecuteMCPPrompt(ctx context.Context, toolName string, args map[string]interface{}) (string, error) {
	if rt == nil || rt.executor == nil {
		return "", errors.New("api: runtime is nil")
	}
	res, err := rt.executor.Execute(ctx, tool.Call{Name: toolName, Params: args})
	if err != nil {
		return "", err
	}
	if res == nil {
		return "", errors.New("api: mcp prompt execution returned no result")
	}
	return res.Result.Output, nil
}

// PermissionMode 返回当前生效的权限模式（settings.Permissions.DefaultMode；
// 空串=默认模式，宿主 /permissions 只读面展示用，票 13）。
func (rt *Runtime) PermissionMode() string {
	if rt == nil {
		return ""
	}
	return rt.opts.permissionMode
}
