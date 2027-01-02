package api

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/guard"
	"github.com/lzq70112/agentsdk-go/pkg/hooks"
	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/runtime/subagents"
	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
	toolbuiltin "github.com/lzq70112/agentsdk-go/pkg/tool/builtin"
)

type toolSessionIDKey string

const toolSessionIDCtxKey toolSessionIDKey = "agentsdk.tool.sessionID"

// ToolSessionIDCtxKey 是工具执行 ctx 上会话 ID 的键（票 08 导出给
// toolbuiltin：SessionWorkdirOverrides.BaseDir 按 ctx 会话 ID 取覆盖基准）。
// 与 toolSessionIDCtxKey 同 key 同型，builtin 侧经此读取。
const ToolSessionIDCtxKey = toolSessionIDCtxKey

// turnReasoningEffortKey 是回合推理力度档位的 ctx 键：runLoop 注入本回合档位，
// 工具执行 ctx 由回合 ctx 派生，子代理派发据此继承父回合档位（父会话切换
// 档位后，后续派发的子代理回合同档执行）。
type turnReasoningEffortKey string

const turnReasoningEffortCtxKey turnReasoningEffortKey = "agentsdk.turn.reasoningEffort"

// WithTurnReasoningEffort 把回合的推理力度档位注入 ctx（low/medium/high）。
func WithTurnReasoningEffort(ctx context.Context, effort string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, turnReasoningEffortCtxKey, strings.TrimSpace(effort))
}

// TurnReasoningEffortFromContext 返回当前回合的推理力度档位；未注入返回空串
// （模型默认）。
func TurnReasoningEffortFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	effort, _ := ctx.Value(turnReasoningEffortCtxKey).(string)
	return effort
}

// turnModelNameKey 是回合所选模型名的 ctx 键：runAgentWithMiddleware 在选模
// 命中 NamedModels 时注入，子代理派发据此继承父会话所选模型（与档位继承
// 同一机制脉络——采样/选模参数走回合 ctx，不改动工具与派发函数签名）。
type turnModelNameKey string

const turnModelNameCtxKey turnModelNameKey = "agentsdk.turn.modelName"

// WithTurnModelName 把回合选用的模型名注入 ctx（NamedModels 的键）。
func WithTurnModelName(ctx context.Context, name string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, turnModelNameCtxKey, strings.TrimSpace(name))
}

// TurnModelNameFromContext 返回当前回合选用的模型名；未注入返回空串（默认模型）。
func TurnModelNameFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	name, _ := ctx.Value(turnModelNameCtxKey).(string)
	return name
}

// WithToolSessionID injects the current session id into the context so that
// custom tools (e.g. a subagent tool) can retrieve it via ToolSessionIDFromContext.
// 票 08：底座换 tool.WithSessionID 的共享 key 类型——builtin 工具侧
// （SessionWorkdirOverrides.BaseDir）经 tool.SessionIDFromContext 读同一值，
// 两端 key 类型一致才能跨包取到。
func WithToolSessionID(ctx context.Context, sessionID string) context.Context {
	return tool.WithSessionID(ctx, sessionID)
}

// 票 08：WithToolSessionID 底座换 tool.WithSessionID 后，读取必须走同一
// 共享 key（tool.SessionIDFromContext）——读旧 toolSessionIDCtxKey 恒取空。
func ToolSessionIDFromContext(ctx context.Context) (string, bool) {
	id := tool.SessionIDFromContext(ctx)
	return id, id != ""
}

type runtimeToolExecutor struct {
	executor  *tool.Executor
	hooks     *runtimeHookAdapter
	history   *message.History
	allow     map[string]struct{}
	root      string
	host      string
	sessionID string
	deferred  *deferredToolState
	questions *questionRegistry
	// deny 是 settings permissions.deny 编译后的规则（nil = 未配置），
	// 在 hooks 之前评估，命中即拒。
	deny []denyRule
	// allowRules 是 settings permissions.allow + 会话 allowRules 编译后的规则
	//（票 01，nil = 未配置）：deny 之后、沙箱/权限模式之前评估，命中即免审批
	// 直通；deny 恒赢（deny 评估点在前，allow 不可解除 deny）。
	allowRules []allowRule
	// guardPaths 是安全兜底检测器（票 04，pkg/guard，nil = 未装配）：deny/allow
	// 之后、mode 之前评估——critical-path rm 与 protected paths 命中即强制转
	// 审批（allowHit 清零，bypassPermissions 不豁免，官方 permission-modes.md
	// safety check 先于 allow 求值）。
	guardPaths *guard.Guard
	// toolGate 是宿主会话工具门卫回调（nil = 未装配）：deny 评估点旁按会话
	// 身份拒调，命中走 deniedCallResult。
	toolGate func(sessionID, toolName string) error
	// sessionSandbox 是会话沙箱策略门卫回调（长线票子票 B，nil = 未装配）：
	// deny 之后、mode 之前按会话绑定环境资源的 pin 版本沙箱策略收紧。
	sessionSandbox SessionSandboxPolicyResolver
	// sessionWorkdir 是宿主会话工作目录回调（Options.SessionWorkdir 透传，
	// nil = 未装配）：EnterWorktree 建树基准用它——多项目部署下会话绑定的
	// 项目仓与 Runtime ProjectRoot/沙箱根不同，建树判仓必须落在会话仓上。
	sessionWorkdir func(sessionID string) string
	// skillGate 是会话 skill 放行清单回调（长线票子票 A，nil = 未装配）：
	// 具体技能清单判定在 skill 执行入口（executeSkillWithGate）评估，
	// 清单外技能拒绝走 ErrToolUseDenied 落 tool result。
	skillGate SessionSkillGateResolver
	// memoryWrites 是 auto memory 的防双写记账（Memory 禁用时为 nil）：
	// write/edit 成功落记忆目录时置位，回合结束抽取时消费。
	memoryWrites *memoryRuntime
	// fileState 是本会话的文件状态表（read/edit/write 的先读后写前置与外部
	// 修改检测），跨回合共享；nil 表示未启用守卫（直连 Executor 的调用方）。
	fileState *tool.FileState
	// checkpoints 是会话 → 快照管理器（票 05）：nil 表示未启用快照
	//（WithCheckpointStore 未设置），写前快照挂点短路。
	checkpoints *sessionCheckpointManagers
	// permMode 是本 runtime 的运行期权限模式（票 01，空串 = 未配置）：
	// deny 之后、PreToolUse 之前按模式拦截写类工具。
	permMode string
	// sessionPermMode 是会话权限档位回调（审批档位票 03 前置，nil = 未装配）：
	// 非空返回值优先于 permMode（sessionPermModeFor），sub-* 子会话 ID 原样
	// 透传（宿主负责回退解析父会话策略）。
	sessionPermMode SessionPermModeResolver
	// sessionAllowRulesFn 是会话 allowRules 回调（审批档位票 03 前置，
	// nil = 未装配）：每回合按当前 sessionID 现解析编译，与静态 allowRules
	// 合并评估（sessionAllowRulesFor）。
	sessionAllowRulesFn SessionAllowRulesResolver
	// settingsAllowReload 是票 06 的回合期 settings.allow 现编译器（nil =
	// 无 re-loadable 磁盘源，回落纯静态 allowRules）：每回合现读磁盘
	// settings.json 的 Permissions.Allow 并编译，promote / 删规则不重启、
	// 下一回合即生效（对齐官方「规则改动即时生效」）。
	settingsAllowReload *settingsAllowReloader
	// settingsAllowReloadFn 是 reloader 的函数形（残留收口票 06，可注入计数
	// 桩做 memo 断言）：nil = 无 re-loadable 磁盘源。装配时与 settingsAllowReload
	// 二选一（直连 Executor 的测试用函数形）。
	settingsAllowReloadFn func() (compiled []allowRule, unenforceable []string)
	// sessionAllowOverride 是会话 allow 覆盖档位回调（残留收口票 06 /
	// B-DEF-20，nil = 未配置 = 并集现状）："" 并集、"restrict" 会话∩静态、
	// "replace" 仅会话；deny 面不受影响（sessionAllowRulesFor）。
	sessionAllowOverride func(sessionID string) string
	// sessionAllowMemo 是回合级 memo（残留收口票 06 / GB-402）：executor 每
	// Run 重建（nil 起步），首调惰性建 State 并缓存，同回合多次工具调用共享
	// 一次解析（磁盘读+宿主回调+编译各恰一次）；用指针规避 struct 拷贝锁
	//（withoutHistory 克隆同回合共享 memo，语义不变）。
	sessionAllowMemo *sessionAllowMemoState
	// registry 用于查工具只读元数据（mode 判定的事实源）；直连 Executor 的
	// 调用方可能为 nil（按非只读从严处理）。
	registry *tool.Registry
	// approval 是宿主审批回调（票 01 接缝）：mode 判定需审批时优先走它；
	// nil 时回退 approvals 内建通道，再无则需审批一律拒绝。
	approval func(sessionID, toolName string, params map[string]any) (approved bool, err error)
	// approvals 是内建交互式审批登记表（票 02）：InteractiveToolApproval
	// 开启且无宿主 Bridge 时非 nil，需审批的调用在其上挂起等待 DecideApproval。
	approvals *approvalRegistry
	// approvalDenials 是 Runtime 级审批拒绝累计计数（W1 修复，nil = 直连
	// Executor 的调用方）：审批被拒/失败/无通道时累加，子 agent 派发链据此
	// 把「带审批拒绝的正常结束」判定为任务失败。
	approvalDenials *atomic.Int64
	// approvalTimeout 是内建审批通道的决议超时（Options.ToolApprovalTimeout
	// 解析后注入；0 = 未配置，由 effectiveApprovalTimeout 回落默认）。
	approvalTimeout time.Duration
	// planModes 是会话 plan 态登记表（票 09）：nil = 未接线（工具误调由
	// 工具自身返回引导错误）。
	planModes *planModeStates
	// skillAllowedTools 是 skill 执行期的工具面收窄窗口（票 01 剩余缺口）：
	// skill 工具调用成功且其声明 allowed-tools 非空时置位，本回合内后续调用
	// 不在清单内即拒。executor 每 Run 新建 → skill 所在回合结束即恢复；nil =
	// 无活跃收窄（不声明 allowed-tools 的 skill 行为与现状一致）。
	skillAllowedTools map[string]struct{}
	// worktrees 是会话 worktree 态登记表（票 08）：nil = 未接线（工具误调由
	// 工具自身返回引导错误）。
	worktrees *sessionWorktreeStates
	// worktreeCreateFn 是宿主建树回调（Options.WorktreeCreateFunc，票 08）：
	// nil = 宿主未配置（EnterWorktree 拒绝且可诊断）。
	worktreeCreateFn toolbuiltin.WorktreeCreateFunc
	// workdirOverrides 是会话工作目录覆盖层（票 08）：进树后 bash 持久 cwd
	// 基准与文件工具相对路径基准切到树根；与 worktrees 同实例装配。
	workdirOverrides *toolbuiltin.SessionWorkdirOverrides
	// bashTool 是内置 bash 实例（tools 自定义时为 nil）：进树/退出时重置会话
	// 持久 cwd，避免树切换后 bash 仍从旧目录起跑。
	bashTool *toolbuiltin.BashTool
	// sandboxPolicy 是会话 FS 策略（票 08）：进树时把树根 Allow 进放行面
	//（树目录在项目工作区外的前提）。nil = 无边界（沙箱关闭）。
	sandboxPolicy sandbox.FileSystemPolicy
}

// requestApproval 解析需审批调用的处置通道（票 02）：宿主 ToolApprovalBridge
// 优先（同步回调，不挂起）；否则内建登记表挂起（事件+DecideApproval，emit
// 从回合 ctx 取，非流式运行无事件仅登记）；两者皆无返回 nil（票 01 拒绝语义）。
func (t *runtimeToolExecutor) requestApproval(ctx context.Context, toolName string, params map[string]any) (func() (bool, error), bool) {
	if t.approval != nil {
		return func() (bool, error) { return t.approval(t.sessionID, toolName, params) }, true
	}
	if t.approvals != nil {
		// ExitPlanMode 的审批事件 reason 体现 plan 语义：报配置默认模式
		// 会把计划审批误显为普通模式审批（TC-0905）。
		// reason 报会话生效档位（effectivePermMode 口径）：会话档位经
		// SessionPermModeResolver 生效时静态 t.permMode 与实际判定值不一致，
		// 审批卡会显示错误模式名（票 11 E2E tc-reason）。
		reason := fmt.Sprintf("权限模式 %q 要求审批", t.effectivePermMode())
		if toolName == ExitPlanModeToolName {
			reason = "plan 模式计划待批准"
		}
		adapter := &approvalBridgeAdapter{
			registry:  t.approvals,
			sessionID: t.sessionID,
			reason:    reason,
			timeout:   effectiveApprovalTimeout(t.approvalTimeout),
			emit:      streamEmitFromContext(ctx),
		}
		return func() (bool, error) { return adapter.Request(ctx, toolName, params) }, true
	}
	return nil, false
}

func (t *runtimeToolExecutor) withoutHistory() *runtimeToolExecutor {
	if t == nil {
		return nil
	}
	clone := *t
	clone.history = nil
	return &clone
}

// recordBatch 发布 PostToolBatch 事件（票 05）：一个（并行或顺序）工具批次
// 全部落盘后调用，载荷汇总调用数与失败数。旁路事件，失败仅记日志。
func (t *runtimeToolExecutor) recordBatch(calls []model.ToolCall, failed int) {
	if t == nil || t.hooks == nil || len(calls) == 0 {
		return
	}
	ids := make([]string, len(calls))
	names := make([]string, len(calls))
	for i, c := range calls {
		ids[i] = c.ID
		names[i] = c.Name
	}
	if err := t.hooks.publish(hooks.Event{Type: hooks.PostToolBatch, Payload: hooks.ToolBatchPayload{
		ToolUseIDs: ids,
		ToolNames:  names,
		Count:      len(calls),
		Failed:     failed,
	}}); err != nil {
		runtimeLogger.warnf("[api:toolExec] PostToolBatch hook failed: session=%s err=%v", t.sessionID, err)
	}
}

// recordApprovalDenial 累计一次「权限模式审批被拒/失败/无通道」（W1 修复）：
// 子 agent 派发链在子会话正常结束后读此计数判定任务实际未完成。nil 计数器
// （直连 Executor 的调用方）跳过，不影响主流程。
func (t *runtimeToolExecutor) recordApprovalDenial() {
	if t == nil || t.approvalDenials == nil {
		return
	}
	t.approvalDenials.Add(1)
}

// fileToolPathArgNames 是文件工具携带目标路径的参数名（票 02）。
var fileToolPathArgNames = []string{"file_path", "notebook_path", "path"}

// allowApprovedPath 把被批准调用的目标路径 Allow 进目标工具内置 FS 策略
// （票 02）：审批通过即该路径进入工具读写边界——否则批准后工具层仍按
// "path denied" 拒绝，审批通道形同虚设。路径取父目录（目录放行覆盖后续
// 同目录访问）；工具无 FS 策略或路径为空时零操作。
func (t *runtimeToolExecutor) allowApprovedPath(call model.ToolCall) {
	if t == nil || t.executor == nil || t.executor.Registry() == nil {
		return
	}
	impl, err := t.executor.Registry().Get(call.Name)
	if err != nil || impl == nil {
		return
	}
	type policyGetter interface {
		SandboxPolicy() sandbox.FileSystemPolicy
	}
	g, ok := impl.(policyGetter)
	if !ok {
		return
	}
	policy := g.SandboxPolicy()
	if policy == nil {
		return
	}
	for _, key := range fileToolPathArgNames {
		raw, _ := call.Arguments[key].(string)
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		candidate := raw
		if !filepath.IsAbs(candidate) {
			candidate = filepath.Join(t.root, candidate)
		}
		dir := filepath.Dir(filepath.Clean(candidate))
		type allower interface{ Allow(string) }
		if a, ok := policy.(allower); ok {
			a.Allow(dir)
			runtimeLogger.printf("[api:toolExec] audit: approved path %q allowed into tool %q fs policy (session=%s)", dir, call.Name, t.sessionID)
		}
		return
	}
}

// emitPermissionDenied 发布权限拒绝事件（票 05；旁路，失败仅记日志）。
func (t *runtimeToolExecutor) emitPermissionDenied(ctx context.Context, call model.ToolCall, mode, reason string) {
	if t == nil || t.hooks == nil {
		return
	}
	if err := t.hooks.publish(hooks.Event{Type: hooks.PermissionDenied, Payload: hooks.PermissionEventPayload{
		ToolName: call.Name,
		Params:   call.Arguments,
		Mode:     mode,
		Reason:   reason,
	}}); err != nil {
		runtimeLogger.warnf("[api:toolExec] PermissionDenied hook failed: session=%s err=%v", t.sessionID, err)
	}
}

// emitNotification 发布会话级 Notification 事件（票 12 遗留接线；旁路能力，
// 失败仅记日志，不影响主流程）。
func (t *runtimeToolExecutor) emitNotification(ctx context.Context, message string) {
	if t == nil || t.hooks == nil {
		return
	}
	emitCtx := ctx
	if emitCtx == nil {
		emitCtx = context.Background()
	}
	if err := t.hooks.Notification(emitCtx, hooks.NotificationPayload{
		SessionID: t.sessionID,
		Message:   message,
	}); err != nil {
		runtimeLogger.warnf("[api:toolExec] Notification hook failed: session=%s err=%v", t.sessionID, err)
	}
}

func (t *runtimeToolExecutor) isAllowed(ctx context.Context, name string) bool {
	canon := canonicalToolName(name)
	if canon == "" {
		return false
	}
	// 票 06 / GB-210：nil = 未配置（全放行，既有语义）；非 nil 空 map = 显式
	// 空白名单（调用方明确要求零工具面，全禁）。显式空清单被当「未配置」会让
	// 配置方要求的收窄静默失效，且未来新增高危工具时无第二道工具级闸。
	// combineToolWhitelists 交集为空时返回非 nil 空 map（request_helpers.go），
	// 两条信号在链路上游可区分。
	reqAllowed := t.allow == nil
	if t.allow != nil {
		if len(t.allow) == 0 {
			return false
		}
		reqAllowed = whitelistAllows(t.allow, canon)
	}
	subCtx, ok := subagents.FromContext(ctx)
	if !ok || len(subCtx.ToolWhitelist) == 0 {
		return reqAllowed
	}
	subSet := toLowerSet(subCtx.ToolWhitelist)
	if len(subSet) == 0 {
		return reqAllowed
	}
	_, subAllowed := subSet[canon]
	if t.allow == nil {
		return subAllowed
	}
	return reqAllowed && subAllowed
}

func (t *runtimeToolExecutor) Execute(ctx context.Context, call model.ToolCall) (*tool.CallResult, error) {
	return t.execute(ctx, call, true)
}

func (t *runtimeToolExecutor) execute(ctx context.Context, call model.ToolCall, appendHistory bool) (*tool.CallResult, error) {
	if t.executor == nil {
		return nil, errors.New("tool executor not initialised")
	}
	if !t.isAllowed(ctx, call.Name) {
		return nil, fmt.Errorf("tool %s is not whitelisted", call.Name)
	}

	appendToolResult := func(content string) {
		if !appendHistory || t.history == nil {
			return
		}
		t.history.Append(message.Message{
			Role: "tool",
			ToolCalls: []message.ToolCall{{
				ID:     call.ID,
				Name:   call.Name,
				Result: content,
			}},
		})
	}

	if len(call.Arguments) == 0 {
		if reg := t.executor.Registry(); reg != nil {
			if impl, err := reg.Get(call.Name); err == nil {
				if schema := impl.Schema(); schema != nil && len(schema.Required) > 0 {
					errMsg := fmt.Sprintf(
						"tool %q called with empty arguments but requires %v; "+
							"the API proxy likely stripped tool_use.input — check proxy configuration",
						call.Name, schema.Required)
					runtimeLogger.warnf("WARNING: %s (id=%s)", errMsg, call.ID)
					appendToolResult(errMsg)
					now := time.Now()
					return &tool.CallResult{
						Call:        tool.Call{Name: call.Name, Params: map[string]any{}, SessionID: t.sessionID},
						Result:      &tool.ToolResult{Success: false, Output: errMsg, Data: map[string]any{"error": "empty_arguments"}},
						StartedAt:   now,
						CompletedAt: now,
					}, nil
				}
			}
		}
	}

	// deniedCallResult 把拒绝错误落成 tool result 回给模型，让模型读到
	// 拒绝原因继续调整，而不是看到裸 error 中断整个回合。
	deniedCallResult := func(denyErr error) (*tool.CallResult, error) {
		errContent := toolCallResultContent(nil, denyErr)
		appendToolResult(errContent)
		now := time.Now()
		return &tool.CallResult{
			Call:        tool.Call{Name: call.Name, Params: map[string]any{}, SessionID: t.sessionID},
			Result:      &tool.ToolResult{Success: false, Output: errContent, Data: map[string]any{"error": denyErr.Error()}},
			Err:         denyErr,
			StartedAt:   now,
			CompletedAt: now,
		}, denyErr
	}

	// deny 规则在 hooks 之前评估：被拒的调用不应再触发 hook 副作用。
	// 票 03：文件路径规则相对模式锚定沙箱根（t.root）。
	if rule, hit := matchDeny(t.deny, call.Name, call.Arguments, t.root); hit {
		return deniedCallResult(fmt.Errorf("%w: denied by permissions.deny rule %q", ErrToolUseDenied, rule))
	}

	// allow 规则（票 01）：deny 之后、沙箱/权限模式之前评估——命中即免审批
	// 直通（绕过 mode 的 needApproval/denyMode 判定与审批桥），不命中走既有
	// 链路。评估顺序定稿（spec 决策 20）：deny → allow → 沙箱 → mode；
	// deny 评估点在前，allow 不可解除 deny。
	allowHit := false
	sessionAllow, unenforceableSession := t.sessionAllowRulesFor()
	for _, rule := range unenforceableSession {
		runtimeLogger.warnf("session allow rule %q is not enforced: only bare tool names and Bash/WebFetch/file-path selectors take effect", rule)
	}
	if rule, hit := matchAllow(sessionAllow, call.Name, call.Arguments, t.root); hit {
		allowHit = true
		// 审计日志（票 04）：allow 命中直通是免审批放行，落一条含规则原文、
		// 工具名与会话的常规诊断（printf 走文件 sink，不刷 stderr）。
		runtimeLogger.printf("[api:toolExec] audit: tool %q allowed by permissions.allow rule %q (session=%s)", call.Name, rule, t.sessionID)
	}

	// 会话沙箱策略（长线票子票 B）：deny 之后、mode 之前评估——会话绑定的
	// environment 资源策略是环境属性而非用户授权，先于权限模式；拒绝走同一
	// deniedCallResult 通道（hook 副作用同样不触发）。
	if sbErr := t.enforceSessionSandbox(call); sbErr != nil {
		return deniedCallResult(sbErr)
	}

	// 安全兜底（票 04）：deny/allow 之后、mode 之前评估——critical-path rm 与
	// protected paths 命中即强制转审批。allowHit 在此清零（官方：safety check
	// 先于 allow 求值，allow rule 不预批）；bypassPermissions 的 mode 直通也
	// 不豁免（强制 permissionNeedApproval）；plan 只读门的 denyMode 恒更严，
	// 保持原判定不放宽。
	heldDecision := permissionPass

	// permissions.ask 三态消费（票 05，gap-fix #13）：allow 评估之后接入——
	// deny 已在前段先行短路，ask 命中即转审批（heldDecision 置 needApproval
	// 并清 allowHit，不再走 allow 直通），优先级 deny > ask > allow 天然成立。
	// 走既有审批桥（requestApproval），无桥按既有 mode_hold 语义拒绝。
	if askRules, askUnenf := t.askRulesFor(); len(askRules) > 0 {
		for _, rule := range askUnenf {
			runtimeLogger.warnf("permissions.ask rule %q is not enforced: only bare tool names and Bash/WebFetch/file-path selectors take effect", rule)
		}
		if rule, hit := matchAsk(askRules, call.Name, call.Arguments, t.root); hit {
			allowHit = false
			heldDecision = permissionNeedApproval
			runtimeLogger.printf("[api:toolExec] audit: tool %q held for approval by permissions.ask rule %q (session=%s)", call.Name, rule, t.sessionID)
		}
	}

	// guardAuditLogged 是本调用的 guard 命中 audit 记账（残留收口票 07）：
	// 覆参复检再次命中时不再落第二条 "safety guard held"——一次 guard 命中
	// 事件一条审计记录，重复记录会污染审计计数。
	guardAuditLogged := false
	guardHeldReason := ""
	if t.guardPaths != nil {
		if reason, hit := t.guardPaths.Evaluate(call.Name, call.Arguments); hit {
			allowHit = false
			runtimeLogger.printf("[api:toolExec] audit: safety guard held tool %q (session=%s reason=%s)", call.Name, t.sessionID, reason)
			guardAuditLogged = true
			guardHeldReason = reason
			if decision := modeDecisionForCommand(t.registry, t.effectivePermMode(), call.Name, bashCommandArg(call.Arguments)); decision != permissionDenyMode {
				heldDecision = permissionNeedApproval
			}
		}
	}

	// 会话环境白名单落地（长线票子票 B 遗留补接）：会话沙箱策略的
	// ChildEnvAllowlist 段按会话落到 bash 实例的 per-session 覆盖（nil 段
	// 清覆盖回落全局名单）；策略未绑定会话恒清覆盖，零行为变化。
	if canonicalToolName(call.Name) == "bash" {
		t.applySessionChildEnvAllowlist()
	}

	// 会话 skill 清单（长线票子票 A）：skill 工具调用的 command 参数命中
	// 会话绑定的 agent 资源 pin 版本放行清单才放行（deny 之后、mode 之前，
	// 与会话沙箱门卫同落点；被拒的调用不触发 hook 副作用）。清单为 nil =
	// 未绑定/未配置，零收窄；非 skill 工具不受此门卫影响（工具面收窄走
	// ToolWhitelist 既有机制）。
	if canon := canonicalToolName(call.Name); canon == skillToolName && t.skillGate != nil {
		if allowed := t.skillGate(t.sessionID); len(allowed) > 0 {
			name, _ := call.Arguments["command"].(string)
			name = strings.ToLower(strings.TrimSpace(name))
			if name != "" {
				if _, ok := allowed[name]; !ok {
					return deniedCallResult(fmt.Errorf("%w: skill %q is not in the session skill allowlist (agent resource); allowed: %s",
						ErrToolUseDenied, name, sortedKeys(allowed)))
				}
			}
		}
	}

	// skill 执行期工具面收窄（票 01 剩余缺口）：deny 之后、mode 之前评估。
	// skill 调用本身永不被收窄窗口拒（清单内调用成功后才会置位窗口，skill
	// 不在清单时窗口在置位前评估，恒放行）。语义基准=官方 skills 文档
	// 「allowed-tools 限制 skill 执行期间可用的工具」。
	if t.skillAllowedTools != nil {
		canon := canonicalToolName(call.Name)
		if _, ok := t.skillAllowedTools[canon]; !ok {
			allowed := sortedKeys(t.skillAllowedTools)
			return deniedCallResult(fmt.Errorf("%w: tool %q is not in the allowed-tools list of the active skill (allowed: %s); the restriction lasts for the skill's execution window", ErrToolUseDenied, call.Name, allowed))
		}
	}

	// plan 模式出入口（票 09）：EnterPlanMode/ExitPlanMode 在 mode 拦截之前
	// 特判处理（它们是 plan 态自身的进出机制，不适用 plan 只读门）。
	if handled, res, err := t.handlePlanModeTool(ctx, call, deniedCallResult,
		func(content string) { appendToolResult(content) }); handled {
		return res, err
	}

	// worktree 出入口（票 08）：EnterWorktree/ExitWorktree 在 mode 拦截之前
	// 特判处理（目录切换语义，非读写操作；plan 只读态内部自行拒绝进入）。
	if handled, res, err := t.handleWorktreeTool(ctx, call, deniedCallResult,
		func(content string) { appendToolResult(content) }); handled {
		return res, err
	}

	// 会话 ID 必须在 hooks 之前注入：memoryWriteGuard 的 origin_session_id
	// 溯源补写在 PreToolUse 内从 ctx 解析当前会话，晚注入会让主对话自写记忆
	// 时解析不到 ID、溯源键丢失。
	ctx = WithToolSessionID(ctx, t.sessionID)
	// 会话工具门卫：宿主按会话身份拒调，与 deny 同在 hooks 之前评估——被拒
	// 的调用不应触发 hook 副作用；命中走 deniedCallResult。
	if t.toolGate != nil {
		if gateErr := t.toolGate(t.sessionID, call.Name); gateErr != nil {
			return deniedCallResult(fmt.Errorf("%w: %v", ErrToolUseDenied, gateErr))
		}
	}
	// 票 01 三缺之二：PreToolUse 评估点前移到权限模式判定之前——hook 的
	// allow（免审批直通）/ ask（转审批桥）决议要先于 mode 审批分支产出才有
	// 意义。deny 规则、沙箱、安全兜底、toolGate 仍在本评估点之前（被拒的
	// 调用不触发 hook 副作用，与既有注释一致）。决议经 hookRunCarrier 回传。
	carrier := &hookRunCarrier{}
	if t.approval != nil {
		carrier.approval = func(toolName string, params map[string]any) (bool, error) {
			return t.approval(t.sessionID, toolName, params)
		}
	}
	ctx = withHookCarrier(ctx, carrier)
	var (
		params map[string]any
		preErr error
	)
	if t.hooks != nil {
		params, preErr = t.hooks.PreToolUse(ctx, coreToolUsePayload(call))
	}
	if preErr != nil {
		return deniedCallResult(preErr)
	}
	if params != nil {
		call.Arguments = params
		// 票 06 / GB-207：hook UpdatedInput 覆参后必须复检 deny 与 guard——
		// deny/guard 评估点在 PreToolUse 之前用原参判定，hook（或被攻陷的
		// hook）改写 file_path/command 等关键参数到 deny/保护路径即旁路安全
		// 边界。deny 命中直接拒；guard 命中复用 heldDecision 强制审批通道
		// （无审批桥即拒），不重跑 allow/沙箱/mode（hook 的 ask/allow 决议
		// 不因复检作废，覆盖后的参数经审批桥人工确认）。
		if rule, hit := matchDeny(t.deny, call.Name, call.Arguments, t.root); hit {
			return deniedCallResult(fmt.Errorf("%w: denied by permissions.deny rule %q (re-checked after hook parameter override)", ErrToolUseDenied, rule))
		}
		if t.guardPaths != nil {
			if reason, hit := t.guardPaths.Evaluate(call.Name, call.Arguments); hit {
				allowHit = false
				// 残留收口票 07：audit 去重——原参已命中并落过 audit 时复检
				// 不再落第二条（一次 guard 命中事件一条审计记录）；原参未命中
				// 时本条即首条，照常落（含 after hook parameter override 标记）。
				if !guardAuditLogged {
					runtimeLogger.printf("[api:toolExec] audit: safety guard held tool %q after hook parameter override (session=%s reason=%s)", call.Name, t.sessionID, reason)
					guardAuditLogged = true
				}
				if heldDecision == permissionPass {
					heldDecision = permissionNeedApproval
				}
				guardHeldReason = reason
			}
		}
	}

	// 权限模式拦截（票 01）：deny 之后、toolGate/PreToolUse 之前——deny >
	// mode 的优先级在这里体现；需审批走 approval 桥（票 02 通道），无桥则拒。
	// 票 09：会话 plan 态经 effectivePermMode 覆盖配置模式。
	// 票 09：拒绝文案同用生效模式（写死配置值会把 plan 态拒绝报成原模式）。
	// allow 命中（票 01，用户拍板）：只免审批——needApproval 判定跳过
	//（default/acceptEdits 档位下命中命令不再转审批，spec 决策 20「白名单
	// 自动放行」中间档取消）；plan 只读门的直接拒绝（denyMode）不豁免——
	// 对齐官方：plan 模式只读计划，allow 命中也不放行写操作。
	effectiveMode := t.effectivePermMode()
	decision := modeDecisionForCommand(t.registry, effectiveMode, call.Name, bashCommandArg(call.Arguments))
	if heldDecision != permissionPass {
		decision = heldDecision
	}
	if decision == permissionPass && effectiveMode == "bypassPermissions" {
		// 审计日志（票 04）：bypassPermissions 档位恒放行，落一条含档位、
		// 工具名与会话的常规诊断，便于事后审计该档位下的全部直通。
		runtimeLogger.printf("[api:toolExec] audit: tool %q passed through under permission mode %q (session=%s)", call.Name, effectiveMode, t.sessionID)
	}
	// 票 01 三缺之二：PreToolUse hook 决议消费。豁免边界分两支：
	// - askApproved（hook ask → 审批桥已批）：用户已经由审批桥人工批准过本次
	//   调用，属用户授权落地，不再二次审批——包括 guardPaths 的强制审批
	//  （heldDecision），否则用户刚批完又被同一道门拦回，审批桥形同虚设；
	//   安全语义未破（批准动作本身就是 safety 决议），对齐官方「ask = 询问
	//   用户，用户答允即放行」语义。
	// - allow（hook allow 直通）：只豁免 mode 档位的 needApproval，且 guardPaths
	//   强制审批（heldDecision ≠ pass）与 plan 只读门 denyMode 不豁免——allow
	//   是 hook 的自动判定，没有用户人工授权背书，safety 先于 hook（官方
	//   permission-modes.md）。
	// hook deny 已在前移评估点内拒绝，不落此分支。
	hookApproved := carrier.askApproved || (carrier.allow && heldDecision == permissionPass)
	if decision != permissionPass && !(decision == permissionNeedApproval && (allowHit || hookApproved)) {
		// 票 12 遗留接线：工具需审批/被权限模式拦下 → Notification 事件
		//（对照官方 Notification face 的 permission 面语义；旁路，失败仅记日志）。
		if decision == permissionNeedApproval {
			t.emitNotification(ctx, fmt.Sprintf("Permission needed to use %s (mode %s)", call.Name, effectiveMode))
		}
		// 票 05：审批触发点发 PermissionRequest（旁路，失败仅记日志）。
		if decision == permissionNeedApproval {
			if err := t.hooks.publish(hooks.Event{Type: hooks.PermissionRequest, Payload: hooks.PermissionEventPayload{
				ToolName: call.Name,
				Params:   call.Arguments,
				Mode:     effectiveMode,
				Reason:   "approval_required",
			}}); err != nil {
				runtimeLogger.warnf("[api:toolExec] PermissionRequest hook failed: session=%s err=%v", t.sessionID, err)
			}
		}
		if request, ok := func() (func() (bool, error), bool) {
			if decision == permissionNeedApproval {
				return t.requestApproval(ctx, call.Name, call.Arguments)
			}
			return nil, false
		}(); ok {
			// 票 G：审批等待期间回合 deadline 暂停计时（官方 "the thread
			// waits until you answer it"），决议/超时/取消退出后恢复；
			// 父取消（手动停止）穿透暂停仍生效。
			tool.PauseTurnDeadline(ctx)
			approved, err := func() (bool, error) {
				defer tool.ResumeTurnDeadline(ctx)
				return request()
			}()
			switch {
			case err != nil:
				t.recordApprovalDenial()
				t.emitPermissionDenied(ctx, call, effectiveMode, "approval_failed")
				return deniedCallResult(fmt.Errorf("%w: approval failed for %q under mode %q: %v", ErrToolUseDenied, call.Name, effectiveMode, err))
			case approved:
				// 宿主批准，放行执行。票 02：界外路径被批准后把目标 Allow
				// 进工具内置 FS 策略——否则批准后工具层仍会 "path denied"
				// 二次拦截，审批通道形同虚设（对齐官方：审批即该路径的
				// Working Directory 扩张）。
				t.allowApprovedPath(call)
			default:
				t.recordApprovalDenial()
				t.emitPermissionDenied(ctx, call, effectiveMode, "user_rejected")
				return deniedCallResult(fmt.Errorf("%w: tool %q rejected by user under permission mode %q", ErrToolUseDenied, call.Name, effectiveMode))
			}
		} else {
			t.recordApprovalDenial()
			t.emitPermissionDenied(ctx, call, effectiveMode, "mode_hold")
			holdErr := modeHoldError(effectiveMode, call.Name)
			// 残留收口票 07：guard 强制审批无桥被拒时，拒绝文案附 guard 命中
			// 原因（含覆参后的目标路径）——模型与审计侧能直接看到是哪个参数
			// 触发了安全兜底，而不是只有笼统的 mode 名。
			if guardHeldReason != "" {
				holdErr = fmt.Errorf("%v (safety guard: %s)", holdErr, guardHeldReason)
			}
			return deniedCallResult(fmt.Errorf("%w: %v", ErrToolUseDenied, holdErr))
		}
	}

	// 票 06 #17：此处原有一段 toolGate 重复评估（与 WithToolSessionID 上方
	// 同函数第一处逐字相同，被拒路径到不了这里）已删除，保持单次评估语义。

	// 票 01：PreToolUse 评估点已前移至权限模式判定之前（hook allow/ask 决议
	// 先于 mode 审批分支产出）；此处只消费决议。

	// 票 05：写类工具落盘前自动快照（旁路，失败仅记日志）。
	t.snapshotBeforeWrite(call.Name, call.Arguments)

	callSpec := tool.Call{
		Name:   call.Name,
		Params: call.Arguments,
		Path:   t.root,
		Host:   t.host,
		// TODO(GB-309): 无资源限流——CPU/内存/磁盘的 usage 面恒零值（票 14
		// 已移除进程堆假采样，Enforce 对零值 usage 恒通过；真实可执行约束仅
		// 剩 bash 并发进程上限，由 Sandbox.ResourceLimit.MaxProcesses 接线）。
		// 真实采样需跨平台 cgroup/job object 接线，另立票回填。
		SessionID: t.sessionID,
	}
	if emit := streamEmitFromContext(ctx); emit != nil {
		callSpec.StreamSink = func(chunk string, isStderr bool) {
			evt := StreamEvent{
				Type:      EventToolExecutionOutput,
				ToolUseID: call.ID,
				Name:      call.Name,
				Output:    chunk,
			}
			evt.IsStderr = &isStderr
			emit(ctx, evt)
		}
	}
	// 结构化工具事件出口：工具经 tool.ToolEventSink 推送协议事件（如 task
	// 工具的清单全量快照），此处适配为 StreamEvent 复用既有事件流管道，并
	// 补全会话标识。闭包捕获外层 ctx 与 sessionID，避免依赖工具侧再包装后
	// 的 ctx。
	sessionID := t.sessionID
	// 票 05：task 四件套的条目级事件适配为同名 hooks 事件（旁路，失败仅记
	// 日志）。独立于 emit 注入——非流式 Run 也发（hooks 事件不依赖事件流
	// 管道）。
	emitTaskHooks := func(ev tool.ToolEvent) {
		if ev.Type != toolbuiltin.TaskCreatedEventType && ev.Type != toolbuiltin.TaskCompletedEventType {
			return
		}
		hookType := hooks.TaskCreated
		if ev.Type == toolbuiltin.TaskCompletedEventType {
			hookType = hooks.TaskCompleted
		}
		if entry, ok := ev.Payload.(toolbuiltin.TaskEntry); ok {
			if err := t.hooks.publish(hooks.Event{Type: hookType, Payload: hooks.TaskEventPayload{
				TaskID:      entry.ID,
				Subject:     entry.Subject,
				Description: entry.Description,
				Status:      string(entry.Status),
				BlockedBy:   entry.BlockedBy,
			}}); err != nil {
				runtimeLogger.warnf("[api:toolExec] %s hook failed: session=%s err=%v", ev.Type, sessionID, err)
			}
		}
	}
	if emit := streamEmitFromContext(ctx); emit != nil {
		ctx = tool.WithToolEventSink(ctx, func(_ context.Context, ev tool.ToolEvent) {
			emit(ctx, StreamEvent{Type: ev.Type, Name: ev.Name, Output: ev.Payload, SessionID: sessionID})
			emitTaskHooks(ev)
		})
	} else {
		ctx = tool.WithToolEventSink(ctx, func(_ context.Context, ev tool.ToolEvent) {
			emitTaskHooks(ev)
		})
	}

	// 会话文件状态表：内置 read/edit/write 据此做"先读后写"前置与外部修改
	// 检测；fileState 为 nil 时工具侧跳过守卫（行为与历史版本一致）。
	if t.fileState != nil {
		ctx = tool.WithFileState(ctx, t.fileState)
	}
	// 提问挂起原语：ask_user_question 工具经它登记问题并阻塞等待答案。
	// emit 可能为 nil（非流式运行），适配器内部自行跳过事件推送。
	if t.questions != nil {
		ctx = tool.WithQuestionAsker(ctx, &questionAskerAdapter{
			registry:  t.questions,
			sessionID: t.sessionID,
			emit:      streamEmitFromContext(ctx),
		})
	}
	// stale 文件提示：bash 执行前后对比会话文件状态表，本次命令改动了
	// 已读文件时在结果附加重读注记（状态表在 runtime 层，bash 工具不感知；
	// before 集合排除 bash 之前就已 stale 的文件，避免把旧账算到本次头上）。
	watchStale := canonicalToolName(call.Name) == "bash" && t.fileState != nil
	var staleBefore map[string]struct{}
	if watchStale {
		staleBefore = stalePathSet(t.fileState.StaleFiles())
	}
	result, err := t.executor.Execute(ctx, callSpec)
	// 票 13 GA-S3-08：工具以 (result, result.Error) 返回「输出捕获失败」类
	// 错误（如 bash spool 初始化失败）时，必须收敛成 err 返回——模型侧
	// content 走 toolCallResultContent 错误分支（{"error":...}），下游
	// toolResultIsError 才能标记 is_error，模型才能看见失败而非空输出成功。
	if err == nil && result != nil && result.Result != nil && !result.Result.Success && result.Result.Error != nil {
		err = result.Result.Error
	}
	// 票 02-b / GB-102：ErrSymlinkDetected 统一拒绝码——FS 工具经
	// OpenValidated 句柄面拒绝的 symlink/reparse 穿透在此收敛为机器可判
	// 的 error code（Data["error"]="symlink_detected"），票 14 的 guard
	// 呈现与上层错误分类直接消费 errors.Is(err, sandbox.ErrSymlinkDetected)，
	// 不再解析错误文案。不改变 err 本身与既有呈现。
	annotateSymlinkDenial(result, err)
	// skill 执行期收窄窗口置位（票 01 剩余缺口）：skill 调用成功且结果声明
	// allowed-tools 非空时，窗口在本 executor（=本回合）内生效——不在清单内
	// 的后续调用被拒；回合结束 executor 丢弃，工具面自动恢复。
	if err == nil && result != nil && result.Result != nil {
		if data, ok := result.Result.Data.(map[string]any); ok {
			t.noteSkillToolResult(canonicalToolName(call.Name), data)
		}
	}
	if watchStale {
		changed := staleChangedFiles(t.fileState.StaleFiles(), staleBefore)
		if len(changed) > 0 {
			// 票 12 遗留接线：本次命令改动了已读文件 → FileChanged 事件
			//（旁路能力，失败仅记日志，不影响工具结果）。
			if hookErr := t.hooks.FileChanged(ctx, hooks.FileChangedPayload{
				SessionID: t.sessionID,
				Files:     changed,
			}); hookErr != nil {
				runtimeLogger.warnf("[api:toolExec] FileChanged hook failed: session=%s err=%v", t.sessionID, hookErr)
			}
			if hint := staleFileHint(changed); hint != "" && result != nil && result.Result != nil {
				if result.Result.Output == "" {
					result.Result.Output = hint
				} else {
					result.Result.Output += "\n" + hint
				}
			}
		}
	}
	if err != nil {
		runtimeLogger.warnf("[api:toolExec] tool=%s id=%s session=%s failed: %v", call.Name, call.ID, t.sessionID, err)
	} else {
		// 防双写记账：主对话成功写入记忆目录 → 跳过本轮后台抽取。
		t.memoryWrites.noteSuccessfulMemoryWrite(call.Name, call.Arguments, t.sessionID)
	}
	content := toolCallResultContent(result, err)

	if t.hooks != nil {
		if hookErr := t.hooks.PostToolUse(ctx, coreToolResultPayload(call, result, err)); hookErr != nil && err == nil {
			appendToolResult(content)
			return result, hookErr
		}
		// 票 05：工具执行失败分支发 PostToolUseFailure（旁路事件，失败仅记
		// 日志）；成功调用不发。
		if err != nil {
			if hookErr := t.hooks.publish(hooks.Event{Type: hooks.PostToolUseFailure, Payload: coreToolResultPayload(call, result, err)}); hookErr != nil {
				runtimeLogger.warnf("[api:toolExec] PostToolUseFailure hook failed: session=%s err=%v", t.sessionID, hookErr)
			}
		}
	}

	appendToolResult(content)
	// 票 01 三缺之三：PostToolUse hook 的 additionalContext 以 system-reminder
	// 附在 tool result 末尾（下一轮上下文可见）。
	if len(carrier.additionalContext) > 0 {
		appendToolResult("<system-reminder>\n" + strings.Join(carrier.additionalContext, "\n\n") + "\n</system-reminder>")
	}
	t.appendImageInjection(call, result)
	t.activateDeferredTools(call, result)
	return result, err
}

func (t *runtimeToolExecutor) appendCallResult(call model.ToolCall, result *tool.CallResult, err error) {
	if t == nil || t.history == nil {
		return
	}
	t.history.Append(message.Message{
		Role: "tool",
		ToolCalls: []message.ToolCall{{
			ID:     call.ID,
			Name:   call.Name,
			Result: toolCallResultContent(result, err),
		}},
	})
	t.appendImageInjection(call, result)
	// 并发工具批次的结果统一经此落盘（withoutHistory 克隆使 execute 内不落），
	// tool_search 的激活注入也在此补接，与串行路径行为一致。
	t.activateDeferredTools(call, result)
}

// appendImageInjection 在工具结果落盘后，把工具返回的图片以合成 user 消息
// 注入会话历史：工具结果通道（tool role 消息）是纯文本，无法携带图片，图片
// 块经 user 消息的 ContentBlocks 进入下一轮模型请求（消息层与两个模型适配器
// 均已支持 image block，Data 以 data URI 发送）。串行段（execute）与并发段
// （appendCallResult）两个结果落盘点都会调用；注入只发生在主 goroutine 的
// 落盘时序里，顺序与工具调用顺序一致，无并发写。图片 base64 只进 history
// 消息，不进日志与 hooks payload（两者只取 Output 文本）。
//
// 本路径直连 history.Append 绕过 Inject 路由的强制补标，必须自带合成标记：
// api.synthetic=true 让微压缩按 isSyntheticMessage 整条豁免（回合内工作材料
// 原样保留）且 isRealUserMessage 不再把它误判为回合起点；不带 synthetic_type
// 键，pruneSyntheticInjections 按 type 计数即不参与——历史图片通知不删。
func (t *runtimeToolExecutor) appendImageInjection(call model.ToolCall, result *tool.CallResult) {
	if t == nil || t.history == nil || result == nil || result.Result == nil || len(result.Result.Images) == 0 {
		return
	}
	blocks := make([]message.ContentBlock, 0, len(result.Result.Images))
	for _, img := range result.Result.Images {
		if img.Data == "" {
			continue
		}
		blocks = append(blocks, message.ContentBlock{
			Type:      message.ContentBlockImage,
			MediaType: img.MediaType,
			Data:      img.Data,
		})
	}
	if len(blocks) == 0 {
		return
	}
	t.history.Append(message.Message{
		Role:          "user",
		Content:       fmt.Sprintf("[system] 工具 %s 返回的 %d 张图片已注入本条消息，请直接查看。", call.Name, len(blocks)),
		ContentBlocks: blocks,
		Metadata: map[string]any{
			metadataTimestamp: time.Now().UnixMilli(),
			metadataSynthetic: true,
			"kind":            "tool_image",
			"tool":            call.Name,
		},
	})
}

func toolCallResultContent(result *tool.CallResult, err error) string {
	if err != nil {
		content := fmt.Sprintf(`{"error":%q}`, err.Error())
		// 工具失败时保留已产生的部分输出（如 bash 链式命令中前序命令的
		// stdout/stderr——bash 的 result.Output 已合并两路流）：只回错误码
		// 会让调用方无从定位失败原因，只能盲目重试或拆步重跑。
		if result != nil && result.Result != nil {
			if partial := strings.TrimSpace(result.Result.Output); partial != "" {
				content += "\n" + partial
			}
		}
		return content
	}
	if result != nil && result.Result != nil {
		return result.Result.Output
	}
	return ""
}

func stalePathSet(paths []string) map[string]struct{} {
	if len(paths) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		set[path] = struct{}{}
	}
	return set
}

// staleChangedFiles 对比 bash 执行前后的 stale 文件集合，返回本次命令新改动
// 的已读文件路径（FileChanged 事件与重读注记共用同一事实源）。
func staleChangedFiles(after []string, before map[string]struct{}) []string {
	var changed []string
	for _, path := range after {
		if _, ok := before[path]; !ok {
			changed = append(changed, path)
		}
	}
	return changed
}

// staleFileHint 为本次命令新改动的已读文件生成一行重读注记（文案与
// FileState.Guard 的 stale 错误同族）；无命中返回空串（结果不附加任何内容）。
func staleFileHint(changed []string) string {
	if len(changed) == 0 {
		return ""
	}
	return fmt.Sprintf("Note: files read earlier were modified by this command: %s. Re-read them before further edits.", strings.Join(changed, ", "))
}

func coreToolUsePayload(call model.ToolCall) hooks.ToolUsePayload {
	return hooks.ToolUsePayload{Name: call.Name, Params: call.Arguments}
}

func coreToolResultPayload(call model.ToolCall, res *tool.CallResult, err error) hooks.ToolResultPayload {
	payload := hooks.ToolResultPayload{Name: call.Name}
	if res != nil && res.Result != nil {
		payload.Result = res.Result.Output
		payload.Duration = res.Duration()
	}
	payload.Err = err
	return payload
}

// activateDeferredTools 在 tool_search 执行落盘后消费其 activated 名单：
// 激活集合单调只增（幂等去重），仅对本次新激活的工具以合成 user 消息把完整
// 定义追加 history 末尾（deferredActivationMessage）——tools 数组不变，模型
// 经消息流获得定义后当回合即可调用（执行入口走注册表，与下发解耦）。
// 串行落盘点（execute）与并发落盘点（appendCallResult）都会到达这里。
func (t *runtimeToolExecutor) activateDeferredTools(call model.ToolCall, result *tool.CallResult) {
	if t == nil || t.deferred == nil || t.history == nil || canonicalToolName(call.Name) != canonicalToolName(toolbuiltin.ToolSearchName) {
		return
	}
	if result == nil || result.Result == nil || result.Result.Data == nil {
		return
	}
	data, ok := result.Result.Data.(map[string]any)
	if !ok || len(data) == 0 {
		return
	}
	raw, ok := data["activated"]
	if !ok {
		return
	}
	var names []string
	if list, ok := raw.([]string); ok {
		names = list
	} else if values, ok := raw.([]any); ok {
		for _, value := range values {
			if name, ok := value.(string); ok && name != "" {
				names = append(names, name)
			}
		}
	}
	if len(names) == 0 {
		return
	}
	activated := t.deferred.activate(t.sessionID, names)
	if len(activated) == 0 {
		return
	}
	t.history.Append(deferredActivationMessage(activated))
}

// noteSkillToolResult 依据 skill 工具执行结果置位/清空 allowed-tools 收窄窗口
// （票 01 剩余缺口）。Data 携带 registry 写入的 metadata（allowed-tools 清单）；
// 清单为空时不置位（不声明 = 不收窄，回归红线）。窗口声明在 skill 调用成功
// 后生效，覆盖先前窗口（同回合先后调用多个 skill 时以最后者为准）。
func (t *runtimeToolExecutor) noteSkillToolResult(toolName string, data map[string]any) {
	if t == nil || toolName != "skill" {
		return
	}
	meta, _ := data["metadata"].(map[string]any)
	var names []string
	if meta != nil {
		if raw, ok := meta["allowed-tools"]; ok {
			switch v := raw.(type) {
			case []string:
				names = v
			case []any:
				for _, item := range v {
					if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
						names = append(names, s)
					}
				}
			}
		}
	}
	if len(names) == 0 {
		t.skillAllowedTools = nil
		return
	}
	set := make(map[string]struct{}, len(names)+1)
	for _, name := range names {
		if key := canonicalToolName(name); key != "" {
			set[key] = struct{}{}
		}
	}
	set["skill"] = struct{}{}
	t.skillAllowedTools = set
}

// sortedKeys 返回集合键的字典序列表（拒绝文案列出当前允许面）。
func sortedKeys(set map[string]struct{}) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// annotateSymlinkDenial 票 02-b：把 sandbox.ErrSymlinkDetected 拒绝标注为
// 统一拒绝码（Data["error"]="symlink_detected"；无 Result 的裸 err 调用补
// 一个失败 Result 使下游 data 通道可判）。不吞错误、不改成功路径。
func annotateSymlinkDenial(result *tool.CallResult, err error) {
	if err == nil || result == nil || !errors.Is(err, sandbox.ErrSymlinkDetected) {
		return
	}
	if result.Result == nil {
		result.Result = &tool.ToolResult{
			Success: false,
			Output:  fmt.Sprintf(`{"error":"symlink_detected","detail":%q}`, err.Error()),
			Data:    map[string]any{"error": "symlink_detected"},
		}
		return
	}
	if data, ok := result.Result.Data.(map[string]any); ok {
		if _, exists := data["error"]; !exists {
			data["error"] = "symlink_detected"
		}
	}
}
