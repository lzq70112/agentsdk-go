package api

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	hooks "github.com/lzq70112/agentsdk-go/pkg/hooks"
	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

const subagentToolName = "subagent"

// hookAgentAllowedTools 是 agent 型 hook 子代理（dispatchHookAgent）的工具
// 白名单默认集：hook 子代理的职责是按 hook prompt 产出 JSON 决议，任务本身
// 只需只读检索类工具即可完成；收窄到只读最小集，避免 hook agent 以全量工具面
// （含写/执行类）运行。清单经 dispatch 写入子请求 ToolWhitelist（与类型
// AllowedTools 同一既有机制），清单外工具不下发、调用被拒。
var hookAgentAllowedTools = []string{"read", "glob", "grep", "webfetch", "websearch"}

// dispatchHookAgent 是 agent 型 hook（票 01 回炉项①）的编程式派发入口：
// 以默认通用型 agent 类型、只读最小工具白名单（hookAgentAllowedTools）、无身份
// 定制起一个真子代理（隔离上下文，buildSubOptions 硬阻断孙派生），hook prompt +
// 事件载荷 JSON 作为任务指令；返回子代理输出文本。未启用 subagent 工具
// （EnabledBuiltinTools 未含 subagent 或宿主自定义工具面）时返回可诊断错误
// ——不静默退化为 prompt 型。
func (t *subagentTool) dispatchHookAgent(ctx context.Context, hookName, instruction string) (string, error) {
	if t == nil || t.disabled {
		return "", fmt.Errorf("hooks: agent hook %q requires the subagent tool to be enabled", hookName)
	}
	sessionID, ok := ToolSessionIDFromContext(ctx)
	if !ok || strings.TrimSpace(sessionID) == "" {
		sessionID = "hook-agent"
	}
	agentType := t.lookupAgentType("")
	subSessionID := newSubSessionID(sessionID)
	subOpts := t.buildSubOptions(agentType, nil)
	// hook agent 工具面收窄：覆盖类型继承的子请求面，收窄到只读最小集。
	subOpts.subagentToolWhitelist = append([]string(nil), hookAgentAllowedTools...)
	start := time.Now()
	return t.dispatch(ctx, sessionID, subSessionID, "hook:"+hookName, buildDelegationMessage("hook:"+hookName, instruction), agentType, start, subOpts)
}

// defaultSubagentMaxConcurrent 是内置 subagent tool 后台任务的默认并发上限。
const defaultSubagentMaxConcurrent = 3

// defaultSubSessionCacheSize 是可追问子会话历史缓存的默认条数上限（内存治理
// qa-2026-12-31）：子会话历史整段驻留内存，不设上限时长寿命进程线性增长。
// 淘汰安全：被淘汰的子会话经宿主 SubagentHistoryLoader 从落盘快照回落加载。
const defaultSubSessionCacheSize = 200

// defaultAsyncTaskRetainLimit 是后台任务终态记录（含 output 全文）的默认保留
// 条数（内存治理 qa-2026-12-31）。在途任务永不淘汰；仅超限的旧终态按结束时间
// 淘汰。subagent_status/subagent_stop 的查询/停止在终态淘汰后按"找不到"拒绝。
const defaultAsyncTaskRetainLimit = 100

// subSessionCacheLimit 解析子会话缓存上限：优先取 Options.SubSessionCacheSize，
// 未设置（<=0）时回落默认值。
func subSessionCacheLimit(opts Options) int {
	if opts.SubSessionCacheSize > 0 {
		return opts.SubSessionCacheSize
	}
	return defaultSubSessionCacheSize
}

// asyncTaskRetainLimit 解析终态任务保留上限：未设置（<=0）时回落默认值。
func asyncTaskRetainLimit(opts Options) int {
	if opts.AsyncTaskRetainLimit > 0 {
		return opts.AsyncTaskRetainLimit
	}
	return defaultAsyncTaskRetainLimit
}

// subagentConcurrencyLimit 解析后台任务并发上限：优先取 Options.MaxConcurrentSubagents，
// 未设置（<=0）时回落到默认值。上限只约束后台任务；同步派发由 run loop 天然串行。
func subagentConcurrencyLimit(opts Options) int {
	if opts.MaxConcurrentSubagents > 0 {
		return opts.MaxConcurrentSubagents
	}
	return defaultSubagentMaxConcurrent
}

// subagentTool 让主 agent 能把一项自包含任务派发给子 agent 处理。
// 子 agent 采用隔离上下文：不继承主会话的对话历史，只带一条 delegation 消息
// 起步，并用自己的身份 system prompt 运行，从而避免被主会话内容带偏。
type subagentTool struct {
	opts    Options
	runtime *Runtime

	// disabled 为 true 时 Execute 直接返回拒绝。子 runtime 中该 tool 的
	// Name/Description/Schema 与主 runtime 一致，仅执行体变成 no-op，
	// 从机制上硬阻断孙 agent 派生（提示词只是软约束），最多 1 层。
	disabled bool

	// 异步派发状态：asyncCtx 与主 Runtime 同生命周期，Close 时取消并在
	// shutdownAsync 中等待全部在途任务退出，避免 goroutine 泄漏。
	asyncMu     sync.Mutex
	asyncWG     sync.WaitGroup
	asyncCtx    context.Context
	asyncCancel context.CancelFunc

	// 后台任务注册表：tasks 按子会话标识索引在途/已完成的后台任务，供
	// subagent_status / subagent_stop 查询与停止。生命周期与主 Runtime 绑定，
	// Close 时在 shutdownAsync 之后整体清空。
	taskMu sync.Mutex
	tasks  map[string]*asyncTask

	// lastStatusPoll 记录各会话最近一次真实 subagent_status 查询时刻（taskMu
	// 保护），供节流判定：后台任务以分钟计，模型若不等待直接连查，每秒可空转
	// 1-2 轮迭代烧光回合迭代上限。与 tasks 同锁同生命周期。
	lastStatusPoll map[string]time.Time

	// 后台任务并发上限：bgSlots 容量为 subagentConcurrencyLimit(opts)，拿不到槽位的
	// 派发直接拒绝，避免无上限地派生后台子 agent。仅约束后台任务，同步派发不受影响。
	bgSlots chan struct{}

	// 子会话缓存：subSessions 按子会话标识索引已成功完成的子会话历史快照，
	// 供主 agent 携带标识追问时在子会话自身上下文续跑（不读主历史、
	// 不读文件存储）。缓存生命周期与主 Runtime 绑定，Close 时整体清理。
	subMu        sync.Mutex
	subSessions  map[string]*subSessionEntry
	// subSessionOrder 记录写入序（FIFO），淘汰最旧条目用（GAP #78：字典序
	// 淘汰与注释不符）。同 id 重复写入不追加（视为刷新，仍在原位）。
	subSessionOrder []string
}

// subSessionEntry 是一个可追问子会话的内存缓存条目。
type subSessionEntry struct {
	History   []message.Message // 子会话自身截止目前的完整历史
	AgentType AgentType         // 首次派发使用的类型配置，追问时保持一致
	TypeName  string            // 首次派发传入的类型名（空表示默认通用型）
}

// newSubagentTool 创建一个 subagent tool。
// opts 必须是创建主 Runtime 时使用的 Options；创建子 Runtime 时会以它为基础，
// 保留工具面并把本 tool 标记为禁用 no-op 防递归，同时替换身份 system prompt、
// 注入子会话自身 history。
// 项目目录 .agents/subagents/ 下的类型定义文件在此加载，编程注册同名时优先。
// runtime 可在主 Runtime 创建后通过 bindRuntime 补绑。
func newSubagentTool(opts Options) *subagentTool {
	opts.AgentTypes = mergeAgentTypes(loadAgentTypesFromDir(opts.ProjectRoot), opts.AgentTypes)
	return &subagentTool{
		opts:           opts,
		disabled:       opts.subagentDisabled,
		tasks:          make(map[string]*asyncTask),
		lastStatusPoll: make(map[string]time.Time),
		bgSlots:        make(chan struct{}, subagentConcurrencyLimit(opts)),
		subSessions:    make(map[string]*subSessionEntry),
	}
}

// bindRuntime 补绑主 Runtime 引用（双向绑定：Runtime 关闭时据此取消在途异步任务），
// 并初始化异步派发的生命周期上下文。
func (t *subagentTool) bindRuntime(rt *Runtime) {
	if t == nil {
		return
	}
	t.runtime = rt
	if rt != nil {
		rt.subagent = t
	}
	t.asyncMu.Lock()
	defer t.asyncMu.Unlock()
	if t.asyncCancel == nil {
		t.asyncCtx, t.asyncCancel = context.WithCancel(context.Background())
	}
}

// Name 返回 tool 的唯一标识。
func (t *subagentTool) Name() string { return subagentToolName }

// HiddenFromDispatch 在子 runtime（disabled）中把本工具从下发列表隐藏：
// 递归派发已被 Execute 硬阻断，下发只会误导调用方高估自身能力；注册保留，
// 万一被误调用仍返回明确的拒绝文案而非 "tool not found"。
func (t *subagentTool) HiddenFromDispatch() bool { return t != nil && t.disabled }

// Description 返回给 LLM 看的 tool 说明。注册了 agent 类型时，末尾追加可用类型
// 清单，让主 agent 能按任务性质选择；未注册时返回基础文案，与历史行为一致。
func (t *subagentTool) Description() string {
	base := `当你判断当前对话中的某个任务需要专门能力、独立视角或更详尽分析时，调用此 tool 派生子 agent。
子 agent 在隔离的上下文中运行：它看不到当前对话历史，只依据你写的 instruction 工作，
并沿用项目的 rules/AGENTS.md 等上下文与工具面。因此 instruction 必须自包含。

何时使用：
- 需要对大量上下文做整体分析、审查、总结，且更适合作为一个独立任务完整执行
- 你希望某个任务被完整执行并返回可直接使用的结果，而不是自己一步步做完
- 任务耗时较长、当前对话不必等待其结果时，用 background=true 后台执行
- 对已派发的子 agent 追问时，把派发结果中的 sub_session_id 通过同名参数传回，子 agent 将带着此前完整工作记忆续跑，无需重述背景；执行失败或到达迭代上限被截断的子 agent 同样可凭 sub_session_id 续跑（被取消的除外）

何时不要使用：
- 简单可直接回答的问题，或只需一两次工具调用就能完成的事，亲自执行更快
- 还无法清楚描述任务目标时，先想清楚再派发

派发要求：
- 参数 name（必填，子任务标识）与 instruction（必填）缺一不可，缺 name 会被直接拒绝
- instruction 必须自包含：目标、范围、期望的产出要写清楚，子 agent 会得到与 instruction 完整度相称的结果

结果预期：
- 子 agent 返回该任务的完整执行结果（结论、关键证据、遗留问题），可直接使用
- 不要重新执行子 agent 已完成的工作；如需校验，只核对关键结论或抽查它的实际变更`

	if len(t.opts.AgentTypes) == 0 {
		return base
	}
	var b strings.Builder
	b.WriteString(base)
	b.WriteString("\n\n可用类型（通过 type 参数选择；不填使用默认通用型，全量继承主 agent 工具）：\n")
	for _, at := range t.opts.AgentTypes {
		name := strings.TrimSpace(at.Name)
		if name == "" {
			continue
		}
		desc := strings.TrimSpace(at.Description)
		if desc == "" {
			desc = "（无描述）"
		}
		fmt.Fprintf(&b, "- %s: %s\n", name, desc)
	}
	return b.String()
}

// subagentOutputContract 是追加给子 agent 的输出契约，确保子 agent 返回完整可用的结果
// 而不是一句话摘要——否则主 agent 只能返工甚至亲自重做，subagent 就失去了意义。
const subagentOutputContract = `【输出要求】返回该子任务的完整执行结果，主 agent 将直接使用：
1. 结论先行：第一句话说明你完成了什么、发现了什么；
2. 给出支撑结论的关键证据（涉及的文件路径、代码位置、命令输出、验证结果）；
3. 说明你具体做了什么、有哪些遗留问题或风险；
4. 不要只给一句话摘要。`

// Schema 描述 tool 参数。
func (t *subagentTool) Schema() *tool.JSONSchema {
	return &tool.JSONSchema{
		Type: "object",
		Properties: map[string]any{
			"name": map[string]any{
				"type":        "string",
				"description": "子 agent 的名称（必填），用于标识本次子任务",
			},
			"instruction": map[string]any{
				"type":        "string",
				"description": "需要子 agent 执行的具体任务说明",
			},
			"type": map[string]any{
				"type":        "string",
				"description": "子 agent 类型名称；不填使用默认通用型",
			},
			"background": map[string]any{
				"type":        "boolean",
				"description": "是否后台执行：true 时立即返回任务标识，子 agent 在后台运行，完成后通过 hooks 事件通知；默认 false 同步执行并等待结果",
			},
			"max_turns": map[string]any{
				"type":        "integer",
				"description": "子 agent 的最大轮次预算（1-200）：到限时子 agent 以 partial（未完成但可续）收尾，凭 sub_session_id 追问即可带完整工作记忆续跑；不传则沿用主 agent 的迭代上限配置",
			},
			"sub_session_id": map[string]any{
				"type":        "string",
				"description": "要追问的既有子会话标识（即派发结果中的 sub_session_id）；携带该标识时子 agent 带着此前完整工作记忆在原上下文续跑，无需重述背景，类型配置沿用首次派发",
			},
		},
		Required: []string{"name", "instruction"},
	}
}

// subagentMaxTurnsCeiling 是 max_turns 参数的硬上限（对齐 claude-code-go 的
// 200 轮封顶语义）：到限按宽容语义 partial 收尾，封顶防止调用方把无界预算伪装
// 成有限值。
const subagentMaxTurnsCeiling = 200

// parseSubagentMaxTurns 解析并校验 max_turns 参数：未传返回 0（沿用主 agent
// 迭代上限）；负数报错；超过上限封顶到 subagentMaxTurnsCeiling。
func parseSubagentMaxTurns(params map[string]any) (int, error) {
	raw, ok := params["max_turns"]
	if !ok || raw == nil {
		return 0, nil
	}
	n, ok := raw.(int)
	if !ok {
		if f, isFloat := raw.(float64); isFloat && f == float64(int(f)) {
			n = int(f)
		} else {
			return 0, errors.New("max_turns 必须是整数")
		}
	}
	if n < 0 {
		return 0, errors.New("max_turns 必须是非负整数（0 = 沿用主 agent 迭代上限）")
	}
	if n > subagentMaxTurnsCeiling {
		n = subagentMaxTurnsCeiling
	}
	return n, nil
}

// parseSubagentParams 解析并校验 tool 入参，返回去空白后的 name、instruction、
// 类型名、后台开关与要追问的子会话标识（空串表示首次派发）。
func parseSubagentParams(params map[string]any) (name, instruction, typeName string, background bool, subSessionID string, err error) {
	name, _ = params["name"].(string)
	instruction, _ = params["instruction"].(string)
	typeName, _ = params["type"].(string)
	background, _ = params["background"].(bool)
	subSessionID, _ = params["sub_session_id"].(string)
	name = strings.TrimSpace(name)
	instruction = strings.TrimSpace(instruction)
	typeName = strings.TrimSpace(typeName)
	subSessionID = strings.TrimSpace(subSessionID)
	if name == "" || instruction == "" {
		return "", "", "", false, "", errors.New("subagent tool 需要非空的 name 和 instruction 参数")
	}
	return name, instruction, typeName, background, subSessionID, nil
}

// defaultSubagentIdentityPrompt 是未指定 agent 类型时子 agent 的身份 system
// prompt。子 agent 不继承主 agent 的 system prompt，只拿到这份身份声明 + 项目
// rules/memory，因此必须在第一句明确它"是子 agent、不是主 agent、看不到主会话
// 历史"，避免它把自己当成主 agent 继续派发。
const defaultSubagentIdentityPrompt = `你是一个由主 agent 派发的子 agent，负责完成一项自包含的任务。

你不是主 agent，也看不到主会话的对话历史；你只能依据本次收到的任务说明工作，不要假设自己拥有任务说明之外的背景。

工作要求：
1. 自主使用可用工具完成任务，先检索、再动手；
2. 只聚焦被交付的任务范围，不要擅自扩大范围或执行任务说明之外的动作；
3. 完成后返回该任务的完整结果：结论先行，附关键证据（文件路径、命令输出、验证结果），并说明遗留问题或风险；
4. 不要只给一句话摘要。`

// subagentDisabledRefusal 是子 runtime 内 subagent tool 被调用时返回的拒绝文案。
// 它只是给模型的软提示；硬保证是 disabled 分支本身——调用不会触达派发逻辑。
// 测试复用同一常量，避免文案漂移。
const subagentDisabledRefusal = "你已经是子 agent，不能再派生子 agent；请直接使用现有工具完成当前任务。"

// buildDelegationMessage 构造交给子 agent 的任务消息：主 agent 写的 instruction
// 加上输出契约，确保子 agent 返回完整可用的结果。子 agent 的上下文从这条消息
// 开始，不再 fork 主会话历史。
func buildDelegationMessage(name, instruction string) string {
	return fmt.Sprintf("[Subtask] %s: %s\n\n%s", name, instruction, subagentOutputContract)
}

// newSubSessionID 生成子 agent 的独立 session id，避免与主 session 的持久化文件冲突。
func newSubSessionID(sessionID string) string {
	return fmt.Sprintf("%s-sub-%s", sessionID, uuid.New().String())
}

// parentContext 装配父 runtime 传给子 agent 派发链的全部继承状态（唯一装配点，
// 字段约定见 subagentParentContext）。实时禁用清单取自主 runtime 的当前值，
// 快照克隆防共享；runtime 为 nil 时保留 t.opts 快照原值。AGENTS.md 解析缓存
// 同取主 runtime 活值：ReloadAgentsMD 只更新 rt.opts（不回写 t.opts 注册时
// 拷贝），不读活值的话 reload 后派发的子会拿到旧解析、父子 prompt 分叉。
func (t *subagentTool) parentContext() subagentParentContext {
	pc := subagentParentContext{BaseOptions: t.opts}
	if t.runtime != nil {
		pc.BaseOptions.DisabledSkills = t.runtime.DisabledSkills()
		pc.BaseOptions.DisabledMCP = t.runtime.DisabledMCP()
		pc.BaseOptions.agentsMD = t.runtime.agentsMDCached()
	}
	return pc
}

// buildSubOptions 基于父继承状态构造子 Runtime 选项：子 agent 采用隔离上下文，
// 不 fork 主会话历史；身份 system prompt 由 agent 类型决定（为空时用默认），替换
// 子 runtime 的 identity 段，但保留 rules/memory 等项目上下文。子 runtime 内的
// subagent tool 标记为禁用 no-op，硬阻断孙 agent 派生（最多 1 层）。
// history 是子会话自身的历史：首次派发为 nil（全新上下文），追问续跑时传回先前快照。
func (t *subagentTool) buildSubOptions(agentType AgentType, history []message.Message) Options {
	// 继承宿主当前的禁用清单：子 runtime 会重建 skill 注册表并重连 MCP，
	// 不带清单的话 admin 禁用的条目会在子 agent 里复活。清单由装配点取自
	// 主 runtime 实时值（t.opts 是注册时的快照，不含运行期禁用），克隆防共享。
	subOpts := t.parentContext().BaseOptions
	subOpts.subagentDisabled = true
	// 会话环境附加段不继承：宿主回调按主会话 ID 生成环境段，对 sub-* 隔离
	// 会话无意义（子 agent 的环境上下文随任务指令由父会话下发）。
	subOpts.SessionSystemPromptExtra = nil
	// 压缩归档回调不继承：归档只接主会话（宿主按主会话 ID 落盘），sub-* 隔离
	// 会话压缩会写出无 history.json 的孤儿归档目录。
	subOpts.CompactArchiver = nil
	identity := strings.TrimSpace(agentType.SystemPrompt)
	if identity == "" {
		identity = defaultSubagentIdentityPrompt
	}
	subOpts.SystemPrompt = identity
	subOpts.HistoryLoader = func(string) ([]message.Message, error) {
		return message.CloneMessages(history), nil
	}
	// 类型 AllowedTools 真实生效（票 01 剩余缺口）：声明非空清单时记录，由
	// 派发处写入子请求的 ToolWhitelist（子请求面 = 清单，对照官方 sub-agents
	// 文档 tools 字段语义），清单外工具不下发、不可调用；空清单保持现状（全量
	// 继承）。收窄只作用于本类型派发的子请求，不影响主 agent 工具面与 KV 缓存。
	if len(agentType.AllowedTools) > 0 {
		subOpts.subagentToolWhitelist = append([]string(nil), agentType.AllowedTools...)
	}
	return subOpts
}

// subagentStreamContext 返回子 agent 专用的隔离 context：保留取消、超时与
// session 标识，但把流式事件出口换成 no-op，并换上独立的 streamForwardState。
// 主会话用 RunStream 时，子 agent 的文本 delta 与工具输出若沿用主会话的出口，
// 会被推入主事件流、混进用户可见的主回复，并置位主会话的转发状态；这里切断这条
// 通路。出口保持非 nil 是刻意的：detectStall 由「出口是否存在」推导，保留它才能
// 让子 agent 继续享有流式卡死检测与回退。
func subagentStreamContext(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = context.WithValue(ctx, streamEmitCtxKey, streamEmitFunc(func(context.Context, StreamEvent) {}))
	ctx = context.WithValue(ctx, streamForwardStateCtxKey, &streamForwardState{})
	return ctx
}

// dispatch 创建子 Runtime 并同步执行子任务，返回子 agent 的输出文本。
// prompt 是发给子 agent 的完整任务消息（delegation 包装后的指令）。执行成功后把
// 子会话历史快照写入缓存，供后续追问续跑。
func (t *subagentTool) dispatch(ctx context.Context, sessionID, subSessionID, name, prompt string, agentType AgentType, start time.Time, subOpts Options) (string, error) {
	subCtx := subagentStreamContext(ctx)
	subRuntime, err := New(subCtx, subOpts)
	if err != nil {
		runtimeLogger.warnf("[subagent] 创建子 Runtime 失败 main_session=%s name=%s: %v", sessionID, name, err)
		t.notifySubagentCompletion(sessionID, subSessionID, name, agentType, nil, "", err)
		return "", fmt.Errorf("创建子 agent 失败: %w", err)
	}
	defer subRuntime.Close()

	// W1：以子 Runtime 内的审批拒绝计数感知子会话内的审批拒绝——审批拒绝经
	// deniedCallResult 落 tool result 后回合照常继续，子 agent 读到拒绝原因后
	// 正常收尾，Run 不返回 error；不在此拦下，宿主工作流会把失败任务标 success
	//（失败记成功，2026-12-31 卡片实测 W1）。子 Runtime 独立实例，拒绝计数
	// 只归属本次派发，无并发串扰。
	denialBefore := subRuntime.approvalDenials.Load()

	// 子代理跟随父会话的推理力度档位与所选模型：两者均经回合 ctx 传递
	//（runLoop/runAgentWithMiddleware 注入），编程式派发可用 WithTurnReasoningEffort /
	// WithTurnModelName 显式指定。采样/选模参数不进消息前缀，父子会话的
	// KV/prompt cache 均不受档位影响；模型名未注入时子代理用默认模型。
	res, err := subRuntime.Run(subCtx, Request{
		SessionID:       subSessionID,
		Prompt:          prompt,
		ReasoningEffort: TurnReasoningEffortFromContext(subCtx),
		ModelName:       TurnModelNameFromContext(subCtx),
		ToolWhitelist:   subOpts.subagentToolWhitelist,
	})
	if err == nil && subRuntime.approvalDenials.Load() > denialBefore {
		output := ""
		if res != nil && res.Result != nil {
			output = strings.TrimSpace(res.Result.Output)
		}
		err = fmt.Errorf("子 agent 会话内工具调用被审批机制拒绝，任务未完成（子 agent 自述: %q）", output)
		runtimeLogger.warnf("[subagent] 子 agent 审批拒绝假成功 main_session=%s sub_session=%s name=%s duration=%s",
			sessionID, subSessionID, name, time.Since(start))
	}
	// 无论成功失败都取一次子会话历史快照：成功用于追问续跑与落盘，失败用于续跑
	// 与排查。SessionHistory 返回克隆，可安全交给回调与缓存。
	history, hasHistory := subRuntime.SessionHistory(subSessionID)
	if err != nil {
		runtimeLogger.warnf("[subagent] 子 agent 执行失败 main_session=%s sub_session=%s name=%s duration=%s: %v",
			sessionID, subSessionID, name, time.Since(start), err)
		// 失败也缓存子会话历史（对齐 Claude：到限/出错的子 agent 可凭
		// sub_session_id 续跑，而不是丢光上下文从零重派）。取消除外：取消等
		// 于用户亲手终止（subagent_stop / Runtime 关闭 / 父回合取消），语义上
		// 不可续；且父回合取消伴随历史回滚，续跑凭据也无从留存。
		if hasHistory && !errors.Is(err, context.Canceled) {
			t.storeSubSession(subSessionID, agentType, history)
		}
		t.notifySubagentCompletion(sessionID, subSessionID, name, agentType, history, "", err)
		return "", fmt.Errorf("子 agent 执行失败: %w", err)
	}
	// 缓存子会话历史供后续追问续跑：历史取自子 runtime 的内存快照
	// （SessionHistory 返回克隆），不经过文件存储。
	if hasHistory {
		t.storeSubSession(subSessionID, agentType, history)
	}

	output, stopReason := "", ""
	if res.Result != nil {
		output, stopReason = res.Result.Output, res.Result.StopReason
	}
	// 截断假成功检测：Run 无错但末轮 stop_reason 表示单次输出预算耗尽、且没有
	// 产出任何文本——reasoning 模型（思考与输出共享预算）面对整批大生成时会把
	// 预算烧在思考流上，收尾时无输出无工具调用，不在此拦下会被当正常完成回报
	// 给父回合（空报告假成功）。有文本产出时不算失败（工作可能已完成），仅把
	// stop_reason 透传给宿主自行判断。
	if strings.TrimSpace(output) == "" && isOutputLimitStopReason(stopReason) {
		err := fmt.Errorf("子 agent 输出被截断（stop_reason=%s）且未产出任何文本：单次输出预算已被推理/生成耗尽，任务未完成；请缩小任务粒度（小步派发）或调大 max_tokens 后重试", stopReason)
		runtimeLogger.warnf("[subagent] 子 agent 空输出截断 main_session=%s sub_session=%s name=%s duration=%s stop_reason=%s",
			sessionID, subSessionID, name, time.Since(start), stopReason)
		t.notifySubagentCompletion(sessionID, subSessionID, name, agentType, history, stopReason, err)
		return "", fmt.Errorf("子 agent 执行失败: %w", err)
	}
	t.notifySubagentCompletion(sessionID, subSessionID, name, agentType, history, stopReason, nil)
	return output, nil
}

// subagentFailureOutput 构造派发失败时返回给模型的工具结果文本。除错误原因外
// 一并透出 sub_session_id 与续跑指引：失败（含到达迭代上限被截断）的子会话历史
// 已进缓存与宿主落盘，模型凭 ID 追问即可带完整工作记忆续跑，无需从零重派
// （对齐 Claude Code 的 maxTurns→partial 语义：到限子 agent 标记未完成且可续）。
// 取消的子会话不缓存历史、续跑指引对其无意义，单列明确文案且不给 ID 指引。
func subagentFailureOutput(err error, subSessionID string) string {
	if errors.Is(err, context.Canceled) {
		return fmt.Sprintf("子 agent 已被取消: %v", err)
	}
	if errors.Is(err, ErrMaxIterations) {
		return fmt.Sprintf("子 agent 到达迭代上限被截断，任务未完成（partial）。其完整工作记忆已保留：携带 [sub_session_id: %s] 并以 sub_session_id 参数追问，即可带完整上下文继续该任务（无需重述背景）；也可把任务拆成更小的子任务重派。", subSessionID)
	}
	return fmt.Sprintf("%v\n\n[sub_session_id: %s]（子会话工作记忆已保留：携带该标识以 sub_session_id 参数追问，可带完整上下文续跑）", err, subSessionID)
}

// notifySubagentCompletion 调用宿主的子会话完成回调（若已配置）。回调在子会话历史
// 快照就绪后触发，同步派发与后台任务共用同一入口，保证宿主不漏接任何子会话。
// stopReason 是子会话末轮 stop_reason（创建失败/执行失败时为空）。
func (t *subagentTool) notifySubagentCompletion(mainSessionID, subSessionID, name string, agentType AgentType, history []message.Message, stopReason string, err error) {
	handler := t.opts.SubagentCompletionHandler
	if handler == nil {
		return
	}
	handler(SubagentCompletion{
		MainSessionID: mainSessionID,
		SubSessionID:  subSessionID,
		Name:          name,
		AgentType:     agentType.Name,
		History:       history,
		StopReason:    stopReason,
		Err:           err,
	})
}

// subagentEventForwardable 是子 agent → 父会话 hooks 总线的转发白名单。
// 子 agent 事件流对父会话默认不可见；新增事件类型必须在此显式加分支，
// 并评估该事件对父会话 UI 与会话记录的语义影响（防事件洪水污染父会话）。
// 未登记类型一律拒绝转发。
func subagentEventForwardable(evtType hooks.EventType) bool {
	switch evtType {
	case hooks.SubagentStart, hooks.SubagentComplete:
		return true
	default:
		return false
	}
}

// forwardSubagentEvent 是子 agent 生命周期事件发往 hooks 总线的统一转发
// 出口（白名单收口），供平台侧审计与监控。发布失败只告警：观测链路的
// 问题不应影响派发本身的结果与回传。
func forwardSubagentEvent(hooksExec *hooks.Executor, evt hooks.Event) {
	if hooksExec == nil {
		return
	}
	if !subagentEventForwardable(evt.Type) {
		runtimeLogger.warnf("[subagent] 事件类型 %s 未登记转发白名单，拒绝转发", evt.Type)
		return
	}
	if err := hooksExec.Publish(evt); err != nil {
		runtimeLogger.warnf("[subagent] 生命周期事件发布失败 type=%s: %v", evt.Type, err)
	}
}

// forwardEvent 把本 tool 关联 runtime 的 hooks 总线交给统一转发出口。
func (t *subagentTool) forwardEvent(evt hooks.Event) {
	if t == nil || t.runtime == nil {
		return
	}
	forwardSubagentEvent(t.runtime.hooks, evt)
}

// Execute 被 SDK tool executor 调用：为子 agent 准备隔离上下文（全新历史 + 身份
// system prompt），运行子任务并返回结果。子 runtime 中的本 tool 是 no-op：调用即
// 拒绝——这是阻断孙 agent 派生的硬保证（最多 1 层），不依赖模型自觉。
func (t *subagentTool) Execute(ctx context.Context, params map[string]any) (*tool.ToolResult, error) {
	if t.disabled {
		return &tool.ToolResult{
			Success: false,
			Output:  subagentDisabledRefusal,
		}, nil
	}
	start := time.Now()

	sessionID, ok := ToolSessionIDFromContext(ctx)
	if !ok || strings.TrimSpace(sessionID) == "" {
		return &tool.ToolResult{
			Success: false,
			Output:  "subagent tool 无法获取当前 session id",
		}, nil
	}

	name, instruction, typeName, background, resumeID, err := parseSubagentParams(params)
	if err != nil {
		return &tool.ToolResult{
			Success: false,
			Output:  err.Error(),
		}, nil
	}

	maxTurns, err := parseSubagentMaxTurns(params)
	if err != nil {
		return &tool.ToolResult{
			Success: false,
			Output:  err.Error(),
		}, nil
	}

	var agentType AgentType
	var history []message.Message
	var subSessionID string
	if resumeID != "" {
		// 追问路径：取回子会话自身的历史在原上下文续跑（不是主会话历史）。
		entry, entryErr := t.lookupSubSession(sessionID, resumeID, typeName)
		if entryErr != nil {
			return &tool.ToolResult{
				Success: false,
				Output:  entryErr.Error(),
			}, nil
		}
		agentType = entry.AgentType
		history = entry.History
		subSessionID = resumeID
	} else {
		// 首次派发：子 agent 从隔离上下文起步，历史为空，只带一条 delegation 消息。
		agentType = t.lookupAgentType(typeName)
		subSessionID = newSubSessionID(sessionID)
	}
	// 首次派发与追问都把指令包装成 delegation 消息（[Subtask] + 输出契约），
	// 追问时它作为新的一轮用户消息追加在子会话既有历史之后。
	prompt := buildDelegationMessage(name, instruction)

	t.forwardEvent(hooks.Event{
		Type:      hooks.SubagentStart,
		SessionID: sessionID,
		Payload: hooks.SubagentStartPayload{
			Name:      name,
			AgentID:   subSessionID,
			AgentType: agentType.Name,
		},
	})

	subOpts := t.buildSubOptions(agentType, history)
	// max_turns 显式传入时覆盖继承的主 agent 迭代上限（0 = 不覆盖）。到限
	// 语义由 dispatch 的 ErrMaxIterations 路径承接：partial 标记 + 历史缓存，
	// 凭 sub_session_id 可续跑（对齐 Claude Code maxTurns→partial）。
	if maxTurns > 0 {
		subOpts.MaxIterations = maxTurns
	}
	if background {
		return t.dispatchAsync(sessionID, subSessionID, name, instruction, prompt, agentType, start, subOpts), nil
	}

	output, err := t.dispatch(ctx, sessionID, subSessionID, name, prompt, agentType, start, subOpts)
	t.reportCompletion(sessionID, subSessionID, name, agentType, output, err, time.Since(start))
	if err != nil {
		return &tool.ToolResult{
			Success: false,
			Output:  subagentFailureOutput(err, subSessionID),
		}, nil
	}
	// 把 sub_session_id 一并写进 Output：模型只能看到 Output，看不到 Data，id 必须
	// 出现在这里才能被用于后续追问/续跑，否则同步派发的子会话对模型不可达。
	return &tool.ToolResult{
		Success: true,
		Output:  fmt.Sprintf("%s\n\n[sub_session_id: %s]", output, subSessionID),
		Data:    map[string]any{"sub_session_id": subSessionID},
	}, nil
}

// reportCompletion 在子任务结束后统一发布完成事件并记录成功日志。同步与异步路径
// 共用同一实现，保证事件契约与日志内容一致。
func (t *subagentTool) reportCompletion(sessionID, subSessionID, name string, agentType AgentType, output string, err error, duration time.Duration) {
	payload := hooks.SubagentCompletePayload{
		TaskID:    subSessionID,
		Name:      name,
		AgentType: agentType.Name,
		Duration:  duration,
	}
	if err != nil {
		payload.Status = "error"
		payload.Error = err.Error()
	} else {
		payload.Status = "success"
		payload.Output = truncateString(output, subagentOutputLimit)
		payload.OutputLength = len(output)
	}
	t.forwardEvent(hooks.Event{
		Type:      hooks.SubagentComplete,
		SessionID: sessionID,
		Payload:   payload,
	})
	if err != nil {
		return
	}
	runtimeLogger.printf("[subagent] 子 agent 执行成功 main_session=%s sub_session=%s name=%s duration=%s output_len=%d",
		sessionID, subSessionID, name, duration, len(output))
}

// dispatchAsync 把子任务放到独立 goroutine 中执行，立即返回"已派发"结果。
// goroutine 使用与主 Runtime 同生命周期的 asyncCtx：主 Runtime 关闭时任务被取消，
// shutdownAsync 会等待其退出，不泄漏 goroutine。wg 登记与关闭检查在同一把锁内
// 完成，保证关闭后不会有新任务绕过等待。
func (t *subagentTool) dispatchAsync(sessionID, subSessionID, name, instruction, prompt string, agentType AgentType, start time.Time, subOpts Options) *tool.ToolResult {
	// 并发上限：拿不到槽位直接拒绝，不阻塞主 agent 当前对话。
	select {
	case t.bgSlots <- struct{}{}:
	default:
		return &tool.ToolResult{
			Success: false,
			Output:  fmt.Sprintf("后台子任务已达并发上限 %d 个，请等待现有任务完成，或先用 subagent_stop 停止一个再重试。", cap(t.bgSlots)),
		}
	}

	t.asyncMu.Lock()
	if t.asyncCancel == nil {
		t.asyncMu.Unlock()
		<-t.bgSlots
		return &tool.ToolResult{
			Success: false,
			Output:  "主 Runtime 已关闭，无法派发后台子任务",
		}
	}
	ctx, cancel := context.WithCancel(t.asyncCtx)
	t.asyncWG.Add(1)
	t.asyncMu.Unlock()

	t.registerTask(&asyncTask{
		id:          subSessionID,
		sessionID:   sessionID,
		name:        name,
		instruction: instruction,
		status:      asyncTaskRunning,
		startedAt:   start,
		cancel:      cancel,
	})

	go func() {
		defer t.asyncWG.Done()
		defer func() { <-t.bgSlots }()
		defer cancel()
		output, err := t.dispatch(ctx, sessionID, subSessionID, name, prompt, agentType, start, subOpts)
		t.finishTask(subSessionID, output, err)
		t.reportCompletion(sessionID, subSessionID, name, agentType, output, err, time.Since(start))
		t.injectAsyncResult(sessionID, subSessionID, name, instruction, output, err)
	}()

	return &tool.ToolResult{
		Success: true,
		Output:  fmt.Sprintf("已派发子任务 %s（任务标识 %s）。子 agent 后台执行中，完成后通过 hooks 事件通知，当前对话不被阻塞。", name, subSessionID),
		Data: map[string]any{
			"task_id":        subSessionID,
			"sub_session_id": subSessionID,
			"async":          true,
		},
	}
}

// shutdownAsync 取消全部进行中的异步子任务并等待它们退出，由主 Runtime Close 调用。
func (t *subagentTool) shutdownAsync() {
	if t == nil {
		return
	}
	t.asyncMu.Lock()
	cancel := t.asyncCancel
	t.asyncCancel = nil
	t.asyncCtx = nil
	t.asyncMu.Unlock()
	if cancel != nil {
		cancel()
	}
	t.asyncWG.Wait()
}

// lookupSubSession 校验追问标识的归属（必须是当前主会话派发的），再从内存缓存
// 取回子会话条目。子会话标识形如 <主会话标识>-sub-<随机部分>，前缀校验先行，
// 防止跨会话误操作；typeName 非空时必须与首次派发的类型一致，保证追问时沿用的
// 类型追加提示词不漂移。
func (t *subagentTool) lookupSubSession(mainSessionID, subSessionID, typeName string) (*subSessionEntry, error) {
	if !strings.HasPrefix(subSessionID, mainSessionID+"-sub-") {
		return nil, fmt.Errorf("子会话标识 %q 不属于当前会话 %q，拒绝追问", subSessionID, mainSessionID)
	}
	t.subMu.Lock()
	entry, ok := t.subSessions[subSessionID]
	t.subMu.Unlock()
	if !ok {
		// 内存未命中：经宿主注入的 SubagentHistoryLoader 回落加载落盘快照
		// （进程重启后凭宿主持久化的历史续跑），失败按找不到拒绝。
		entry = t.loadSubSessionFromDisk(mainSessionID, subSessionID)
		if entry == nil {
			return nil, fmt.Errorf("找不到子会话 %q 的记录（标识无效或已被清理）", subSessionID)
		}
	}
	if typeName != "" && !strings.EqualFold(typeName, entry.TypeName) {
		return nil, fmt.Errorf("子会话 %q 的类型为 %q，与本次请求的 %q 不一致，追问须沿用首次派发的类型", subSessionID, entry.TypeName, typeName)
	}
	return entry, nil
}

// loadSubSessionFromDisk 经 SubagentHistoryLoader 加载宿主持久化的子会话快照，
// 加载成功即回填内存缓存。loader 未配置、加载失败或快照为空时返回 nil（由调用方
// 按"找不到子会话"拒绝）；归属前缀校验由调用方先行完成，这里不再重复。
func (t *subagentTool) loadSubSessionFromDisk(mainSessionID, subSessionID string) *subSessionEntry {
	if t.opts.SubagentHistoryLoader == nil {
		return nil
	}
	snap, err := t.opts.SubagentHistoryLoader(mainSessionID, subSessionID)
	if err != nil || len(snap.History) == 0 {
		if err != nil {
			runtimeLogger.warnf("[subagent] 子会话落盘快照加载失败 main_session=%s sub_session=%s: %v",
				mainSessionID, subSessionID, err)
		}
		return nil
	}
	agentType := t.lookupAgentType(snap.TypeName)
	t.storeSubSession(subSessionID, agentType, snap.History)
	return &subSessionEntry{
		History:   snap.History,
		AgentType: agentType,
		TypeName:  agentType.Name,
	}
}

// storeSubSession 缓存子会话的历史快照与类型配置。条目发布后不再修改，
// 同一标识的再次存储以新条目整体替换旧条目，读取方无需额外同步。
// 缓存有 LRU 上限（Options.SubSessionCacheSize，默认 defaultSubSessionCacheSize）：
// 超限淘汰最久写入的条目——条目按写入序排队，被淘汰的子会话经宿主
// SubagentHistoryLoader 回落加载（内存治理 qa-2026-12-31）。
func (t *subagentTool) storeSubSession(subSessionID string, agentType AgentType, history []message.Message) {
	if t == nil || subSessionID == "" {
		return
	}
	t.subMu.Lock()
	defer t.subMu.Unlock()
	if t.subSessions == nil {
		t.subSessions = make(map[string]*subSessionEntry)
	}
	if _, exists := t.subSessions[subSessionID]; !exists {
		t.subSessionOrder = append(t.subSessionOrder, subSessionID)
	}
	t.subSessions[subSessionID] = &subSessionEntry{
		History:   history,
		AgentType: agentType,
		TypeName:  agentType.Name,
	}
	t.evictSubSessionsLocked()
}

// evictSubSessionsLocked 按写入序（FIFO）淘汰最旧条目至上限以内（调用方持有
// subMu）。GAP #78 修复：此前按 id 字典序淘汰，与注释声明不符；现依
// subSessionOrder 从队首出队，字典序大的先写入者同样先被淘汰。
func (t *subagentTool) evictSubSessionsLocked() {
	limit := subSessionCacheLimit(t.opts)
	for len(t.subSessions) > limit && len(t.subSessionOrder) > 0 {
		oldest := t.subSessionOrder[0]
		t.subSessionOrder = t.subSessionOrder[1:]
		delete(t.subSessions, oldest)
	}
	// 队列与 map 失配的自愈（forget/clear 已同步维护，正常不会走到）。
	for i := 0; i < len(t.subSessionOrder); {
		if _, ok := t.subSessions[t.subSessionOrder[i]]; !ok {
			t.subSessionOrder = append(t.subSessionOrder[:i], t.subSessionOrder[i+1:]...)
			continue
		}
		i++
	}
}

// clearSubSessions 清空全部子会话缓存，由主 Runtime Close 调用，保证缓存
// 生命周期与主 runtime 一致，不跨 runtime 泄漏内存。
func (t *subagentTool) clearSubSessions() {
	if t == nil {
		return
	}
	t.subMu.Lock()
	defer t.subMu.Unlock()
	t.subSessions = nil
	t.subSessionOrder = nil
}

// forgetSubSession 删除单个子会话缓存，供 SDK 使用者显式清理。
func (t *subagentTool) forgetSubSession(subSessionID string) bool {
	if t == nil {
		return false
	}
	t.subMu.Lock()
	defer t.subMu.Unlock()
	if _, ok := t.subSessions[subSessionID]; !ok {
		return false
	}
	delete(t.subSessions, subSessionID)
	for i, id := range t.subSessionOrder {
		if id == subSessionID {
			t.subSessionOrder = append(t.subSessionOrder[:i], t.subSessionOrder[i+1:]...)
			break
		}
	}
	return true
}
