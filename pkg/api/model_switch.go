package api

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/hooks"
	"github.com/lzq70112/agentsdk-go/pkg/message"
)

// sessionModelSwitches 记录会话 → 最近一次选中的模型标识。ModelSwitch hooks
// （票 12 遗留接线）在会话内模型标识变化时触发：标识取请求命名名（NamedModels
// 命中），否则档位名，否则 "default"。首次记录只建立基线不发事件——"切换"
// 需要一个此前模型；子代理回合不记账（其模型映射不代表主对话的选择）。
type sessionModelSwitches struct {
	mu     sync.Mutex
	lastBy map[string]string
}

func newSessionModelSwitches() *sessionModelSwitches {
	return &sessionModelSwitches{lastBy: map[string]string{}}
}

// record 记录会话本次选中模型，返回（上一标识, 是否构成切换）。sessionID 为空
// 不记账、不触发。
func (s *sessionModelSwitches) record(sessionID, modelKey string) (string, bool) {
	sessionID = strings.TrimSpace(sessionID)
	if s == nil || sessionID == "" || strings.TrimSpace(modelKey) == "" {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	prev, ok := s.lastBy[sessionID]
	s.lastBy[sessionID] = modelKey
	return prev, ok && prev != modelKey
}

func turnModelKey(selectedName string, selectedTier ModelTier) string {
	if name := strings.TrimSpace(selectedName); name != "" {
		return name
	}
	if tier := strings.TrimSpace(string(selectedTier)); tier != "" {
		return tier
	}
	return "default"
}

// emitPreModelSwitch 在回合选模变化时发布 PreModelSwitch（旁路能力，失败仅记
// 日志），发生在本回合模型调用之前。
func (rt *Runtime) emitPreModelSwitch(ctx context.Context, adapter *runtimeHookAdapter, evt hooks.ModelSwitchPayload) {
	if adapter == nil {
		return
	}
	emitCtx := ctx
	if emitCtx == nil {
		emitCtx = context.Background()
	}
	if err := adapter.PreModelSwitch(emitCtx, evt); err != nil {
		runtimeLogger.warnf("agentsdk: PreModelSwitch hook failed: session=%s from=%s to=%s err=%v", evt.SessionID, evt.From, evt.To, err)
	}
}

// modelSwitchPayloadKey 是回合 ctx 上的待发布 PostModelSwitch 载荷：PreModelSwitch
// 判定命中切换时挂载，runLoop 成功返回后消费发布（失败/取消路径不发布）。
type modelSwitchPayloadKey struct{}

func withModelSwitchPayload(ctx context.Context, evt hooks.ModelSwitchPayload) context.Context {
	if ctx == nil {
		return nil
	}
	return context.WithValue(ctx, modelSwitchPayloadKey{}, evt)
}

// emitPostModelSwitch 在切换回合成功收尾后发布 PostModelSwitch（旁路能力，
// 失败仅记日志）。
func (rt *Runtime) emitPostModelSwitch(adapter *runtimeHookAdapter, evt hooks.ModelSwitchPayload) {
	if adapter == nil {
		return
	}
	if err := adapter.PostModelSwitch(context.Background(), evt); err != nil {
		runtimeLogger.warnf("agentsdk: PostModelSwitch hook failed: session=%s from=%s to=%s err=%v", evt.SessionID, evt.From, evt.To, err)
	}
}

// emitPendingPostModelSwitch 消费回合 ctx 上挂载的切换载荷（无则跳过），
// 在切换回合成功收尾后发布 PostModelSwitch。
func (rt *Runtime) emitPendingPostModelSwitch(ctx context.Context, adapter *runtimeHookAdapter) {
	if ctx == nil {
		return
	}
	evt, ok := ctx.Value(modelSwitchPayloadKey{}).(hooks.ModelSwitchPayload)
	if !ok {
		return
	}
	rt.emitPostModelSwitch(adapter, evt)
}

// emitTurnCompletedNotification 在回合正常收尾时发布 Notification 事件
// （票 12 遗留接线；对照官方 Notification face 的 turn 完成/空闲提示语义；
// 旁路能力，失败仅记日志）。
func (rt *Runtime) emitTurnCompletedNotification(ctx context.Context, adapter *runtimeHookAdapter, sessionID string) {
	if adapter == nil {
		return
	}
	emitCtx := ctx
	if emitCtx == nil {
		emitCtx = context.Background()
	}
	if err := adapter.Notification(emitCtx, hooks.NotificationPayload{
		SessionID: sessionID,
		Message:   "Turn completed",
	}); err != nil {
		runtimeLogger.warnf("agentsdk: Notification hook failed: session=%s err=%v", sessionID, err)
	}
}

// emitTurnEntryHooks 发布回合入口两事件（票 05）：UserPromptSubmit（用户
// 消息落盘后、首次模型调用前，载荷携带原始 prompt）与 Setup（会话首回合
// 一次性，账记在 setupEmitted）。旁路事件，失败仅记日志。
// 票 01 三缺之三：UserPromptSubmit hook 返回的 additionalContext 以
// system-reminder 合成 user 消息注入历史（首模型调用前，KV cache 只追加）。
func (rt *Runtime) emitTurnEntryHooks(ctx context.Context, adapter *runtimeHookAdapter, prep preparedRun) {
	if adapter == nil {
		return
	}
	emitCtx := ctx
	if emitCtx == nil {
		emitCtx = context.Background()
	}
	sessionID := strings.TrimSpace(prep.normalized.SessionID)
	prompt := strings.TrimSpace(prep.prompt)
	var extraContext []string
	if adapter.executor != nil {
		results, err := adapter.executor.Execute(emitCtx, hooks.Event{Type: hooks.UserPromptSubmit, Payload: hooks.UserPromptSubmitPayload{
			Prompt: prompt,
		}})
		if err != nil {
			runtimeLogger.warnf("agentsdk: UserPromptSubmit hook failed: session=%s err=%v", sessionID, err)
		}
		for _, res := range results {
			if res.Output == nil {
				continue
			}
			if hso := res.Output.HookSpecificOutput; hso != nil && hso.AdditionalContext != "" {
				extraContext = append(extraContext, hso.AdditionalContext)
			}
		}
	}
	// 录制不依赖 executor：无 hooks 配置的会话事件仍要进响应载荷（票 12）。
	adapter.record(hooks.Event{Type: hooks.UserPromptSubmit, Payload: hooks.UserPromptSubmitPayload{Prompt: prompt}})
	if len(extraContext) > 0 && prep.history != nil {
		prep.history.Append(message.Message{
			Role:     "user",
			Content:  "<system-reminder>\n" + strings.Join(extraContext, "\n\n") + "\n</system-reminder>",
			Metadata: map[string]any{metadataTimestamp: time.Now().UnixMilli(), metadataSynthetic: true},
		})
	}
	// 票 06 #6：setupEmitted 的读写全走锁，防并发 Run 时 map 并发写 fatal。
	// hook 发布在锁外执行，不拖长临界区。
	rt.setupEmittedMu.Lock()
	if rt.setupEmitted == nil {
		rt.setupEmitted = map[string]bool{}
	}
	firstForSession := sessionID != "" && !rt.setupEmitted[sessionID]
	if firstForSession {
		rt.setupEmitted[sessionID] = true
	}
	rt.setupEmittedMu.Unlock()
	if firstForSession {
		if err := adapter.publish(hooks.Event{Type: hooks.Setup, Payload: hooks.SetupPayload{
			Source: "startup",
		}}); err != nil {
			runtimeLogger.warnf("agentsdk: Setup hook failed: session=%s err=%v", sessionID, err)
		}
	}
}
