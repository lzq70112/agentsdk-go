package api

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/config"
	"github.com/lzq70112/agentsdk-go/pkg/guard"
	hooks "github.com/lzq70112/agentsdk-go/pkg/hooks"
	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/plugin"
	"github.com/lzq70112/agentsdk-go/pkg/runtime/skills"
	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
	toolbuiltin "github.com/lzq70112/agentsdk-go/pkg/tool/builtin"
)

var newTracer = NewTracer

type streamContextKey string

const streamEmitCtxKey streamContextKey = "agentsdk.stream.emit"

// streamForwardState 跟踪一次 message 生命周期内的真 delta 透传状态。
// 生命周期单位是 message（BeforeAgent → 0 或多次 completeOnce（含升级/压缩）→ AfterAgent），
// 故状态在 BeforeAgent 重置、在 AfterAgent 收尾。
//
// 字段：
//   - forwarded: 底层 CompleteStream 是否已透传真 delta。AfterAgent 据此跳过 textBlock 假重放。
//   - started:   是否已为本次 message 发出 content_block_start（idx=0）。
//     升级场景下 completeOnce 会多次调用 CompleteStream，但一个 text 块只 start 一次。
type streamForwardState struct {
	forwarded atomic.Bool
	started   atomic.Bool
}

const streamForwardStateCtxKey streamContextKey = "agentsdk.delta.forward.state"

func withStreamEmit(ctx context.Context, emit streamEmitFunc) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if emit == nil {
		return ctx
	}
	return context.WithValue(ctx, streamEmitCtxKey, emit)
}

func streamEmitFromContext(ctx context.Context) streamEmitFunc {
	if ctx == nil {
		return nil
	}
	if emit, ok := ctx.Value(streamEmitCtxKey).(streamEmitFunc); ok {
		return emit
	}
	return nil
}

// Runtime exposes the unified SDK surface that powers CLI/CI/enterprise entrypoints.
type Runtime struct {
	opts      Options
	sbRoot    string
	registry  *tool.Registry
	executor  *tool.Executor
	hooks     *hooks.Executor
	histories *historyStore
	compactor *compactor
	deferred  *deferredToolState
	subagent  *subagentTool
	// bash 是内置 bash 工具实例（tools 自定义时为 nil）：后台 job 注册表挂
	// 在其上，Close 时经它终止全部在跑后台 job。
	bash      *toolbuiltin.BashTool
	reminders *reminderEngine
	crons     *cronEngine
	questions *questionRegistry
	// approvals 是内建交互式审批通道的登记表（票 02）：InteractiveToolApproval
	// 开启时构建，nil = 未启用（审批走 ToolApprovalBridge 或拒绝）。
	approvals *approvalRegistry
	// approvalDenials 累计本 Runtime 内「权限模式审批被拒/失败/无通道」次数
	//（W1 修复）：子 agent 派发链在子会话正常结束后据此判定任务实际未完成，
	// 把「带审批拒绝的正常结束」上报为失败，防止宿主工作流把失败任务标
	// success（失败记成功）。跨会话累计不精确无妨——派发链只看差值是否非零
	// 不够安全时以派发前后快照为准。
	approvalDenials atomic.Int64
	// planModes 是会话 → plan 态（票 09）：EnterPlanMode/ExitPlanMode 的
	// 激活状态与恢复模式。
	planModes *planModeStates
	// worktrees 是会话 → worktree 态（票 08）：EnterWorktree/ExitWorktree 的
	// 进出状态与树元数据；workdirOverrides 是配套的会话工作目录覆盖层。
	worktrees        *sessionWorktreeStates
	workdirOverrides *toolbuiltin.SessionWorkdirOverrides
	// setupEmitted 是 Setup hook 已发记账（票 05 hooks batch2）：会话 ID →
	// 已发。同一 Runtime 复跑多回合时 Setup 仅首回合发一次。
	// 票 06 #6：并发 Run 时 map 并发写会 fatal panic，读写一律走 setupEmittedMu。
	setupEmitted   map[string]bool
	setupEmittedMu sync.Mutex
	memory         *memoryRuntime
	// fileStates 是会话 → 文件状态表，为内置 read/edit/write 提供"先读后写"
	// 前置与外部修改检测（未初始化时工具行为与历史版本一致）。
	fileStates *sessionFileStates
	// prunes 是会话 → 修剪状态账本（ContextAssembler 的决策来源）：微压缩
	// 记账（票 04）与宿主 sidecar 恢复（票 05）都写这里。
	prunes *sessionPruneStates
	// modelSwitches 是会话 → 最近选中模型标识（票 12 遗留接线）：会话内模型
	// 切换时触发 Pre/PostModelSwitch hooks。
	modelSwitches *sessionModelSwitches
	// settingsAllowReload 是票 06 的回合期 settings.allow 现编译器（nil =
	// 无 re-loadable 磁盘源）：promote / 改 settings.json 不重启、下一回合
	// 即生效（对齐官方「规则改动即时生效」）。只读共享，无内部可变状态。
	settingsAllowReload *settingsAllowReloader
	// checkpoints 是会话 → 快照管理器（票 05）：写类工具落盘前自动快照与
	// Rewind 的状态面；nil 表示未启用（WithCheckpointStore 未设置）。
	checkpoints *sessionCheckpointManagers
	// assembler 是请求组装层：runLoop 每次模型调用前经它把历史组装成模型
	// 可见上下文（摘要段 + 水位线后按修剪状态过滤 + 增量）。
	assembler *contextAssembler
	// commands 是插件贡献的斜杠命令（名称排序，跨插件先到先得），只读快照；
	// 触发时机由宿主决定（SDK 不做 / 消息拦截）。
	commands []plugin.Command

	mu sync.RWMutex

	runMu     sync.Mutex
	runWG     sync.WaitGroup
	closeOnce sync.Once
	closeErr  error
	closed    bool

	// activeMu 保护 activeRuns（会话 → 在途回合），供 CancelSession 定位并取消；
	// Inject 也据其判断会话是否忙（BarrierPolicy 语义）。
	activeMu   sync.Mutex
	activeRuns map[string]*activeRun

	// compactReservations 记录手动压缩在途预订（票 39）：与 activeRuns 同锁，
	// 使「busy 检查 + 预订」原子化，消除 manualCompact 的 check-then-act TOCTOU。
	compactReservations map[string]struct{}

	// injectMu 保护 injectQueues（会话 → DEFER 排队的注入），回合结束时 drain。
	// injectCond 广播队列裁决完成：reminder 引擎据此在排队交付后再记触发
	// 冷却（票 08 #52，防 busy+DEFER 把规则静默吞掉）。
	injectMu     sync.Mutex
	injectCond   *sync.Cond
	injectQueues map[string][]Injection
	// injectDelivery 是队列投递的递增序号：每轮 drain 后 +1，等待方凭它判断
	// 「自己排队的那一批是否已被裁决（落盘或丢弃）」。
	injectDelivery uint64

	// steerMu 保护 steerQueues（会话 → 运行中收到的用户插话），runLoop 在
	// 工具批次与下一轮模型调用之间 drain 进 history（轮间 fold），回合结束
	// 兜底 drain 防滞留。见 Steer。
	steerMu     sync.Mutex
	steerQueues map[string][]message.Message
}

// New instantiates a unified runtime bound to the provided options.
func New(ctx context.Context, opts Options) (*Runtime, error) {
	opts = opts.withDefaults()
	opts = opts.frozen()

	initRuntimeLogger(opts.LogDir, opts.Verbose)

	// 初始化文件系统抽象层
	fsLayer := config.NewFS(opts.ProjectRoot, opts.EmbedFS)
	opts.fsLayer = fsLayer

	if err := materializeEmbeddedClaudeHooks(opts.ProjectRoot, opts.EmbedFS); err != nil {
		runtimeLogger.warnf("claude hooks materializer warning: %v", err)
	}

	builder := opts.SystemPromptBuilder
	if builder == nil {
		builder = NewSystemPromptBuilder()
	} else {
		builder = builder.Clone()
	}
	if text := strings.TrimSpace(opts.SystemPrompt); text != "" {
		builder.AddSection(SystemPromptSectionIdentity, text, SystemPromptPriorityIdentity)
	}

	if memory, err := loadAgentsMDCached(&opts, fsLayer); err != nil {
		runtimeLogger.warnf("agents.md loader warning: %v", err)
	} else if strings.TrimSpace(memory) != "" {
		builder.AddSection(SystemPromptSectionMemory, fmt.Sprintf("## Memory\n\n%s", strings.TrimSpace(memory)), SystemPromptPriorityMemory)
	}

	// auto memory 常驻提示（Memory 禁用时整段不注入）。PerSession 时不注入：
	// 该提示指向固定的桶根目录（New 时渲染一次，无法按会话派生），指引主对话
	// 主动写会造成跨会话串扰面——改为由 injectMemoryDirHint 按会话注入一条
	// 指向当前会话桶的提示（历史去重），抽取链路保持不变。
	if opts.Memory != nil && opts.Memory.enabled() && strings.TrimSpace(opts.Memory.Dir) != "" && !opts.Memory.PerSession {
		builder.AddSection(SystemPromptSectionMemoryUsage, renderMemoryUsagePrompt(opts.Memory.Dir), SystemPromptPriorityMemoryUsage)
	}

	settings, err := loadSettings(opts)
	if err != nil {
		return nil, err
	}
	opts.settingsSnapshot = settings
	opts = applyStreamStallFromSettings(opts, settings)
	opts = applyPermissionDenyFromSettings(opts, settings)
	opts = applyPermissionAllowFromSettings(opts, settings)
	opts = applyPermissionModeFromSettings(opts, settings)
	// 票 T2：方案 B 行为键消费接线（builtinToolsMode 三态/MaxSessions）。
	opts = applyBehaviorKeysFromSettings(opts, settings)
	// 票 T2：reasoningEffort（live 键）进 provider 档位链。
	opts = applyReasoningEffortFromSettings(opts, settings)
	// 票 06：promote 即时生效——settings.allow 的磁盘 re-loadable 面不再
	// New 期静态编译进 allowRules（否则删规则收不了权），改为 executor 每
	// 回合经 settingsAllowReloader 现读现编译，promote / 改 settings.json
	// 下一回合即生效，无需重启。静态基线只保留内存态（SettingsOverrides /
	// 显式 SettingsPath 无法区分时以磁盘为准——SettingsPath 文件本身也是
	// re-loadable 源，由 reloader 接管）。
	settingsAllowReload := newSettingsAllowReloader(opts)
	if settingsAllowReload != nil && settings.Permissions != nil {
		opts.permissionAllow = nil
		for _, rule := range settings.Permissions.Allow {
			if !settingsAllowReload.coversRule(rule) {
				compiled, _ := compileAllowRules([]string{rule})
				opts.permissionAllow = append(opts.permissionAllow, compiled...)
			}
		}
	}
	// 会话级 allowRules（票 01）：宿主注入的 Tool(specifier) 规则编译进运行
	// 期 allow 面（与 settings Allow 并列，deny 恒赢）；无法执行的规则告警。
	if sessionRules, unenforceable := compileAllowRules(opts.SessionAllowRules); len(sessionRules) > 0 || len(unenforceable) > 0 {
		for _, rule := range unenforceable {
			runtimeLogger.warnf("session allow rule %q is not enforced: only bare tool names and Bash/WebFetch selectors take effect", rule)
		}
		opts.permissionAllow = append(opts.permissionAllow, sessionRules...)
	}

	mdl, err := resolveModel(ctx, opts)
	if err != nil {
		return nil, err
	}
	opts.Model = mdl

	// 插件解析：手动注入 + PluginsDir 磁盘发现（DisabledPlugins 整体排除），
	// 单个插件加载失败只告警不阻断（对齐 skills/subagents loader 行为）。
	plugins, pluginErrs := resolvePlugins(opts)
	for _, err := range pluginErrs {
		runtimeLogger.warnf("plugin loader warning: %v", err)
	}
	opts.plugins = plugins

	sbox, sbRoot := buildSandboxManager(opts, settings)
	// 安全兜底检测器（票 04）：工作目录取沙箱根（=sbRoot），additionalDirectories
	// 与官方一致纳入 critical 面。nil 判定在 executor 内短路（直连 Executor 的
	// 调用方与旧测试零影响）。
	var additionalDirs []string
	if settings.Permissions != nil {
		additionalDirs = settings.Permissions.AdditionalDirectories
	}
	opts.guardPaths = guard.New(sbRoot, additionalDirs)
	// deny 清单用 settings 原文（非 opts.permissionDeny 编译态）：编译态丢掉了
	// 规则原始拼写，环境段要给模型看的是与 settings.json 一字不差的生效清单。
	var denyRules []string
	if settings.Permissions != nil {
		denyRules = settings.Permissions.Deny
	}
	builder.AddSection(SystemPromptSectionEnvironment, buildEnvironmentSection(opts.ProjectRoot, sbRoot, denyRules), SystemPromptPriorityEnvironment)

	// 子 Runtime spawn（subagent 派发 / 记忆抽取 / 记忆整理）经 buildSubOptions
	// 继承父 opts.skReg：走快照拷贝复用父已构建的注册表，不再逐个重读解析
	// SKILL.md（74 个 YAML 解析/spawn 的纯浪费）；快照语义保证父后续动态变更
	// 不影响已 spawn 的子。仅进程首个 Runtime（skReg 为 nil）走全量加载。
	var skReg *skills.Registry
	var skErrs []error
	if opts.skReg != nil {
		skReg, skErrs = copySkillsRegistry(opts.skReg)
	} else {
		skReg, skErrs = buildSkillsRegistry(opts)
	}
	for _, err := range skErrs {
		runtimeLogger.warnf("skill loader warning: %v", err)
	}
	opts.skReg = skReg

	subMgr, subErrs := buildSubagentsManager(opts)
	for _, err := range subErrs {
		runtimeLogger.warnf("subagent loader warning: %v", err)
	}
	opts.subMgr = subMgr

	if listing := buildSkillsListing(skReg); listing != "" {
		builder.AddSection(SystemPromptSectionSkills, listing, SystemPromptPrioritySkills)
	}
	if listing := buildSubagentsListing(subMgr); listing != "" {
		builder.AddSection(SystemPromptSectionSubagents, listing, SystemPromptPrioritySubagents)
	}

	registry := tool.NewRegistry()
	// memory_review 的桶目录解析闭包：延迟到工具 Execute 时才解析（此时
	// 会话 ID 已注入 ctx），Memory 禁用/无目录时为 nil，工具不注册。
	opts.memoryBucketDir = newMemoryBucketDirResolver(opts)
	// MCP server 配置先于 registerTools 收集：withToolSearch 的存在性判定
	// 需要 server 级 Deferred 标志（票11）；工具的实际连接注册仍在其后的
	// registerMCPServers 进行，此处只是纯配置合并，无 IO。
	// 票 03：项目级 .mcp.json（<ProjectRoot>/.mcp.json）并入合并面；单个
	// 来源解析失败只告警跳过（与 plugin loader 同降级语义），不阻断 New。
	projectMCPServers, projectMCPErr := config.LoadProjectMCP(opts.ProjectRoot)
	if projectMCPErr != nil {
		runtimeLogger.warnf("project .mcp.json load warning: %v", projectMCPErr)
		projectMCPServers = nil
	}
	opts.mcpServers = collectMCPServers(settings, opts.MCPServers, opts.DisabledMCP, pluginMCPServers(plugins), projectMCPServers)
	// webfetch 域名权限：把当前 sandbox 的网络策略交给工具（New 时已构造），
	// 工具 Execute 时按目标 host 校验；Manager 为 nil 时工具侧自行放行。
	opts.webFetchNetPolicy = sandboxNetworkPolicy(sbox)
	// 票 06：受限 bash 的 FS 写守卫与 Manager 同源（root + AllowedPaths +
	// memory 目录放行面），沙箱禁用时为 nil 不接线。
	opts.sandboxFS = sandboxFileSystemPolicy(sbox)
	// 票 07：出网白名单代理——沙箱启用 + settings 配置了域名白名单时启动
	// 宿主内嵌代理（fail-closed），受限 bash 经 HTTP(S)_PROXY 出网；代理监
	// 听失败则整次 New 失败（不静默降级成无白名单直连）。
	sandboxEnabled := settings == nil || settings.Sandbox == nil ||
		settings.Sandbox.Enabled == nil || *settings.Sandbox.Enabled
	allowDomains := settingsNetworkAllowDomains(settings)
	if sandboxEnabled && len(allowDomains) > 0 {
		netProxy, err := startSandboxNetworkProxy(allowDomains)
		if err != nil {
			return nil, err
		}
		opts.sandboxNetProxy = netProxy
	}
	// 票 05：快照相对路径解析基准默认与写入面同源（sandbox root），保证
	// rewind 恢复到模型实际写的路径。注意：宿主显式配置 Sandbox.Root ≠
	// ProjectRoot 时，快照相对路径按 Sandbox.Root 解析——与沙箱写入面一致
	//（write/edit 同样以 sandbox root 为基准），属有意行为；见 checkpoint
	// 包注释的同一限制说明。
	opts.checkpointWorkdir = sbRoot
	subagent, bash, err := registerTools(registry, opts, settings, opts.skReg)
	if err != nil {
		return nil, err
	}
	// 先连接再构建说明清单：单个 MCP 连接失败只降级跳过（不炸 New），清单
	// 按实际连通名单生成，避免模型看到配了却不可用的工具面。
	connectedMCPServers := registerMCPServers(ctx, registry, sbox, opts.mcpServers)
	if listing := buildMCPInstructionsListing(connectedMCPServers); listing != "" {
		builder.AddSection(SystemPromptSectionMCPInstructions, listing, SystemPromptPriorityMCPInstructions)
	}
	if listing := buildToolUseListing(registry); listing != "" {
		builder.AddSection(SystemPromptSectionToolUse, listing, SystemPromptPriorityToolUse)
	}
	executor := tool.NewExecutor(registry, sbox).
		WithOutputPersister(tool.NewOutputPersister()).
		WithMaxOutputSize(opts.MaxToolOutputSize)

	hookExec := newHookExecutor(opts, settings, subagent)
	compactor := newCompactor(opts.AutoCompact, opts.TokenLimit).withArchiver(opts.CompactArchiver)
	// 票 01：从 CLAUDE.md 家族提取 "Compact Instructions" 段注入压缩侧重。
	// 家族文本复用 loadAgentsMDCached 的解析结果（含 @import 展开），解析失败
	// 仅跳过注入——侧重指令是增强能力，不应阻断 New。
	if memory, merr := loadAgentsMDCached(&opts, fsLayer); merr == nil && strings.TrimSpace(memory) != "" {
		if instr := compactInstructionsFromClaudeMd(memory); instr != "" {
			compactor = compactor.withCompactInstructions(instr)
		}
	}
	// 票 12 P2：Pre/PostCompact 事件出口——compactor 生命周期先于回合级
	// runtimeHookAdapter，专用实例仅指 hooks executor（无录制、无安全钩）。
	compactor = compactor.withCompactHooks(&runtimeHookAdapter{executor: hookExec})

	tracer, err := newTracer(opts.OTEL)
	if err != nil {
		return nil, fmt.Errorf("otel tracer init: %w", err)
	}
	opts.tracer = tracer

	if opts.RulesEnabled == nil || (opts.RulesEnabled != nil && *opts.RulesEnabled) {
		loader := config.NewRulesLoader(opts.ProjectRoot)
		if _, err := loader.LoadRules(); err != nil {
			runtimeLogger.warnf("rules loader warning: %v", err)
		} else if rules := strings.TrimSpace(loader.GetContent()); rules != "" {
			builder.AddSection(SystemPromptSectionRules, fmt.Sprintf("## Project Rules\n\n%s", rules), SystemPromptPriorityRules)
		}
		if err := loader.Close(); err != nil {
			runtimeLogger.warnf("rules loader close warning: %v", err)
		}
	}
	opts.SystemPromptBuilder = builder
	opts.SystemPrompt = builder.Build()

	histories := newHistoryStore(opts.MaxSessions, opts.HistoryLoader)
	fileStates := newSessionFileStates()
	prunes := newSessionPruneStates()
	var checkpoints *sessionCheckpointManagers
	// 快照库目录双通道（票 14 遗留修复）：非导出字段（WithCheckpointStore）
	// 优先，回落导出字段 CheckpointStore（结构体字面量装配）。
	ckptStore := opts.checkpointStore
	if strings.TrimSpace(ckptStore) == "" {
		ckptStore = opts.CheckpointStore
	}
	if strings.TrimSpace(ckptStore) != "" {
		checkpoints = newSessionCheckpointManagers(ckptStore, opts.checkpointWorkdir)
	}
	// 空闲修剪记账与组装层共用同一账本：compactor 记账（maybeIdlePrune）、
	// ContextAssembler 过滤（assemble），修一处生效三处。
	compactor.withPrunes(prunes)
	// 会话被历史容量淘汰时同步释放其文件状态表与修剪状态账本，防泄漏。
	histories.onEvict = func(sessionID string) {
		fileStates.release(sessionID)
		prunes.release(sessionID)
		checkpoints.release(sessionID)
	}

	// deferred 机制开关：宿主关闭时不构建激活状态，deferred 标记的工具按
	// 普通路径全量下发（与机制引入前行为一致）。
	var deferred *deferredToolState
	if !opts.DisableDeferredTools {
		deferred = newDeferredToolState(registry)
	}

	rt := &Runtime{
		opts:          opts,
		sbRoot:        sbRoot,
		registry:      registry,
		executor:      executor,
		hooks:         hookExec,
		histories:     histories,
		compactor:     compactor,
		deferred:      deferred,
		subagent:      subagent,
		bash:          bash,
		reminders:     newReminderEngine(),
		commands:      resolveStandaloneCommands(opts),
		fileStates:    fileStates,
		prunes:        prunes,
		modelSwitches: newSessionModelSwitches(),
		checkpoints:   checkpoints,
		assembler:     newContextAssembler(prunes),
		// 票 06：promote 即时生效——re-loadable 的 settings.allow 回合期现编译
		// 器；无磁盘 settings 源（纯内存配置）时为 nil，零行为变化。
		settingsAllowReload: settingsAllowReload,
	}
	// 票 08 #52：队列裁决广播条件变量（与 injectMu 配对）。
	rt.injectCond = sync.NewCond(&rt.injectMu)
	if subagent != nil {
		subagent.bindRuntime(rt)
	}
	rt.bindSubagentCallbacks()
	// cron 引擎经统一注入入口写会话，任务创建时才惰性启动扫描循环；
	// 有工程根目录时绑定落盘存储并恢复 durable 任务。
	rt.crons = newCronEngine(rt.Inject, opts.ScheduledFireHandler)
	if opts.ProjectRoot != "" {
		rt.crons.attachStore(newCronStore(opts.ProjectRoot))
	}
	rt.questions = newQuestionRegistry()
	// 票 09：会话 plan 态登记表（EnterPlanMode/ExitPlanMode 的状态面）。
	rt.planModes = newPlanModeStates()
	// 票 08：会话 worktree 态与工作目录覆盖层（EnterWorktree/ExitWorktree 的
	// 状态面；同一实例同步切换工具基准目录）。宿主未注入 WorktreeCreateFunc
	// 时登记表仍构建——EnterWorktree 拒绝且可诊断。
	rt.worktrees = newSessionWorktreeStates()
	rt.workdirOverrides = toolbuiltin.NewSessionWorkdirOverrides()
	// 覆盖层接线到既有工具（bash/read/write/edit/view_image/glob/grep）：
	// EnabledBuiltinTools 裁剪面内不存在的工具自动跳过。
	toolbuiltin.ApplyWorkdirOverride(registry, rt.workdirOverrides)
	// 票 05 CwdChanged 真接线：bash 持久 cwd 变化回调 → 发布事件（旁路）。
	// 票 05 首轮只接了 hooks 测试面，生产 Runtime 装配点遗漏，此处补齐。
	if rt.bash != nil {
		rt.bash.SetCwdChanged(func(sessionID, from, to string) {
			rt.hooks.Publish(hooks.Event{Type: hooks.CwdChanged, Payload: hooks.CwdChangedPayload{
				From:   from,
				To:     to,
				Source: "bash_cd",
			}})
		})
	}
	// 票 02：内建交互式审批通道。仅 InteractiveToolApproval 开启且未配置
	// ToolApprovalBridge 时构建（Bridge 优先，宿主自有同步通道时事件通道不生效）。
	if opts.InteractiveToolApproval && opts.ToolApprovalBridge == nil {
		rt.approvals = newApprovalRegistry()
	}
	// auto memory 装配：确保记忆目录存在并构造写守卫（Memory 禁用时为 nil）。
	rt.memory = newMemoryRuntime(opts, sbRoot)
	if rt.memory != nil {
		// 后台抽取器：回合正常完成后经 maybeStartMemoryExtraction 触发。
		rt.memory.initExtractor(rt)
	}
	return rt, nil
}

func (rt *Runtime) beginRun() error {
	rt.runMu.Lock()
	defer rt.runMu.Unlock()
	if rt.closed {
		return ErrRuntimeClosed
	}
	rt.runWG.Add(1)
	return nil
}

// applyStreamStallFromSettings overlays any user-provided streamStall settings
// onto the already defaulted Options. Settings values are applied only when
// explicitly present so that programmatic defaults remain intact otherwise.
func applyStreamStallFromSettings(opts Options, settings *config.Settings) Options {
	if settings == nil || settings.StreamStall == nil {
		return opts
	}
	cfg := settings.StreamStall
	if cfg.Timeout != "" {
		if d, err := time.ParseDuration(cfg.Timeout); err == nil && d > 0 {
			opts.StreamStall.Timeout = d
		} else if err != nil {
			runtimeLogger.warnf("streamStall.timeout invalid %q: %v", cfg.Timeout, err)
		}
	}
	if cfg.FallbackEnabled != nil {
		opts.StreamStall.FallbackSet = cfg.FallbackEnabled
		opts.StreamStall.FallbackEnabled = *cfg.FallbackEnabled
	}
	return opts
}

func (rt *Runtime) endRun() {
	rt.runWG.Done()
}

// hasActiveRun 报告会话是否有在途回合（票 07 #53：同会话并发 Run 拒绝）。
func (rt *Runtime) hasActiveRun(sessionID string) bool {
	if rt == nil || strings.TrimSpace(sessionID) == "" {
		return false
	}
	rt.activeMu.Lock()
	defer rt.activeMu.Unlock()
	_, ok := rt.activeRuns[sessionID]
	return ok
}

// emitSessionStartHook 在会话首个 Run/RunStream 回合入口发布 SessionStart
// （票 07 #16：此前 adapter.SessionStart 全仓无调用点，settings.SessionStart
// 为死配置）。对齐官方语义：会话启动（每次 Run 开新会话）触发一次，载荷
// 携带会话 ID 与入口来源。旁路事件，失败仅记日志；录制经 prep.recorder
// 与 SessionEnd 同口径。无会话级记账——Run 每次调用即一次会话启动事件，
// 与 SessionEnd 生命周期对称。
func (rt *Runtime) emitSessionStartHook(sessionID string, recorder *hookRecorder) {
	if rt.hooks == nil {
		return
	}
	evt := hooks.Event{
		Type:      hooks.SessionStart,
		SessionID: sessionID,
		Payload: hooks.SessionStartPayload{
			SessionID: sessionID,
			Source:    "api",
		},
	}
	if err := rt.hooks.Publish(evt); err != nil {
		runtimeLogger.warnf("agentsdk: SessionStart hook failed: session=%s err=%v", sessionID, err)
	}
	if recorder != nil {
		recorder.Record(evt)
	}
}

// Run executes the unified pipeline synchronously.
func (rt *Runtime) Run(ctx context.Context, req Request) (*Response, error) {
	if rt == nil {
		return nil, ErrRuntimeClosed
	}
	if err := rt.beginRun(); err != nil {
		return nil, err
	}
	defer rt.endRun()

	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" {
		mode := rt.opts.modeContext()
		sessionID = defaultSessionID(mode.EntryPoint)
	}
	req.SessionID = sessionID

	// 票 07 #53：同会话互斥——已有在途回合时拒绝并发 Run
	//（ErrConcurrentExecution，对齐官方「同一会话不并发执行」语义）。
	if rt.hasActiveRun(sessionID) {
		return nil, fmt.Errorf("%w: session %s", ErrConcurrentExecution, sessionID)
	}

	prep, err := rt.prepare(ctx, req)
	if err != nil {
		return nil, err
	}
	// 票 07 #16：会话启动触发 SessionStart hook（对齐官方语义，旁路事件）。
	rt.emitSessionStartHook(sessionID, prep.recorder)
	// 回合开始前（含本轮用户消息），并把结果报告为 context.Canceled。
	// 票 07 #53：Options.Timeout > 0 时消费为单回合 deadline（对齐官方回合
	// 超时语义），到点按 ctx 取消路径收尾。票 G：deadline 可暂停——审批/
	// 提问等待期间不计时（官方 "the thread waits until you answer it"）。
	runCtx, cancel := context.WithCancel(prep.ctx)
	if rt.opts.Timeout > 0 {
		var cancelTimeout context.CancelFunc
		runCtx, cancelTimeout = tool.WithTurnDeadline(runCtx, rt.opts.Timeout)
		defer cancelTimeout()
	}
	defer cancel()
	prep.ctx = runCtx
	run := rt.beginActiveRun(sessionID, cancel, prep.history.All())
	defer rt.endActiveRun(run)

	// 票 T31 #82：sync Run 与 RunStream 收尾同语义——退出路径补发 SessionEnd
	// hook（reason 按 completed/canceled/error，旁路事件，失败仅记日志）。
	// 此前仅 async 路径发，H-05 对同步面偏宽。
	reason := "completed"
	defer func() {
		if rt.hooks != nil {
			//nolint:errcheck // session end events are non-critical notifications
			rt.hooks.Publish(hooks.Event{
				Type:      hooks.SessionEnd,
				SessionID: sessionID,
				Payload:   hooks.SessionEndPayload{SessionID: sessionID, Reason: reason},
			})
		}
	}()

	result, err := rt.runAgent(prep)
	if err != nil {
		if run.rollbackRequested() && errors.Is(err, context.Canceled) {
			prep.history.Replace(run.snapshot)
			reason = "canceled"
			return nil, context.Canceled
		}
		reason = "error"
		return nil, err
	}
	// 回合正常完成：触发后台记忆抽取（canceled/error 路径不经过此处）。
	rt.maybeStartMemoryExtraction(sessionID, prep.prompt)
	return rt.buildResponse(prep, result), nil
}

// RunStream executes the pipeline asynchronously and returns events over a channel.
func (rt *Runtime) RunStream(ctx context.Context, req Request) (<-chan StreamEvent, error) {
	if rt == nil {
		return nil, ErrRuntimeClosed
	}
	if strings.TrimSpace(req.Prompt) == "" && len(req.ContentBlocks) == 0 {
		return nil, errors.New("api: prompt is empty")
	}
	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" {
		mode := rt.opts.modeContext()
		sessionID = defaultSessionID(mode.EntryPoint)
	}
	req.SessionID = sessionID

	// 票 07 #53：同会话互斥（与 Run 同口径）。
	if rt.hasActiveRun(sessionID) {
		return nil, fmt.Errorf("%w: session %s", ErrConcurrentExecution, sessionID)
	}

	if err := rt.beginRun(); err != nil {
		return nil, err
	}

	// 缓冲区增大以吸收前端延迟（逐字符渲染等）导致的背压，避免 progress emit 阻塞工具执行
	out := make(chan StreamEvent, 512)
	progressChan := make(chan StreamEvent, 256)
	baseCtx := ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	// GAP #81：ctx 取消（StreamCancel 等）后 progress 事件丢弃不再静默——
	// 计入 dropStats，回合收尾时打点日志，宿主可感知 SSE 缺口。
	dropStats := &progressDropStats{}
	progressMW := newProgressMiddlewareWithStats(progressChan, dropStats)
	ctxWithEmit := withStreamEmit(baseCtx, progressMW.streamEmit())
	// 注入真 delta 透传状态：BeforeAgent 重置、回调透传 delta 时置位、AfterAgent 据此跳过假重放。
	ctxWithEmit = context.WithValue(ctxWithEmit, streamForwardStateCtxKey, &streamForwardState{})
	go func() {
		defer rt.endRun()
		defer close(out)

		prep, err := rt.prepare(ctxWithEmit, req)
		if err != nil {
			isErr := true
			out <- StreamEvent{Type: EventError, Output: err.Error(), IsError: &isErr}
			return
		}
		// 票 07 #16：会话启动触发 SessionStart hook（与 Run 同口径，旁路事件）。
		rt.emitSessionStartHook(req.SessionID, prep.recorder)

		// 登记可取消的在途回合：用户经 CancelSession 取消时回滚本轮写入的 history。
		// 票 07 #53：Options.Timeout > 0 时消费为单回合 deadline（与 Run 同口径）。
		// 票 G：deadline 可暂停（与 Run 同口径）。
		runCtx, cancel := context.WithCancel(prep.ctx)
		if rt.opts.Timeout > 0 {
			var cancelTimeout context.CancelFunc
			runCtx, cancelTimeout = tool.WithTurnDeadline(runCtx, rt.opts.Timeout)
			defer cancelTimeout()
		}
		prep.ctx = runCtx
		run := rt.beginActiveRun(req.SessionID, cancel, prep.history.All())
		defer rt.endActiveRun(run)
		defer cancel()

		done := make(chan struct{})
		go func() {
			defer close(done)
			dropping := false
			for event := range progressChan {
				if dropping {
					continue
				}
				select {
				case out <- event:
				case <-ctxWithEmit.Done():
					dropping = true
				}
			}
		}()

		var runErr error
		var result runResult
		defer func() {
			if rt.hooks != nil {
				reason := "completed"
				if run.rollbackRequested() && errors.Is(runErr, context.Canceled) {
					reason = "canceled"
				} else if runErr != nil {
					reason = "error"
				}
				//nolint:errcheck // session end events are non-critical notifications
				rt.hooks.Publish(hooks.Event{
					Type:      hooks.SessionEnd,
					SessionID: req.SessionID,
					Payload:   hooks.SessionEndPayload{SessionID: req.SessionID, Reason: reason},
				})
			}
		}()

		result, runErr = rt.runAgentWithMiddleware(prep, progressMW)
		close(progressChan)
		<-done
		// GAP #81：丢弃记账在收尾时暴露——非零即打日志，说明本回合有
		// progress 事件因 ctx 取消未送达。
		if dropped := dropStats.dropped.Load(); dropped > 0 {
			runtimeLogger.warnf("[api:RunStream] session=%s progress events dropped after cancel: %d",
				req.SessionID, dropped)
		}

		if run.rollbackRequested() && errors.Is(runErr, context.Canceled) {
			prep.history.Replace(run.snapshot)
			out <- StreamEvent{Type: EventCanceled, Output: "已取消当前回复"}
			return
		}
		if runErr != nil {
			isErr := true
			out <- StreamEvent{Type: EventError, Output: runErr.Error(), IsError: &isErr}
			return
		}
		// 回合正常完成：触发后台记忆抽取（canceled/error 路径不经过此处）。
		rt.maybeStartMemoryExtraction(req.SessionID, prep.prompt)
		rt.buildResponse(prep, result)
	}()
	return out, nil
}

// Close releases held resources.
func (rt *Runtime) Close() error {
	if rt == nil {
		return nil
	}
	rt.closeOnce.Do(func() {
		rt.runMu.Lock()
		rt.closed = true
		rt.runMu.Unlock()

		// 先停 cron 触发源：避免关闭期间新的到期注入继续落盘。
		if rt.crons != nil {
			rt.crons.stop()
		}

		rt.runWG.Wait()

		// 取消在途的异步子任务并等待其退出，避免 goroutine 泄漏。
		rt.subagent.shutdownAsync()
		// 清空子会话缓存：缓存生命周期与主 runtime 绑定，关闭即全部释放。
		rt.subagent.clearSubSessions()
		// 清空后台任务注册表：在 shutdownAsync 等待全部在途任务退出之后释放。
		rt.subagent.clearTasks()

		// 终止全部在跑后台 bash job（整树杀+限时等待），先于会话目录清理。
		if rt.bash != nil {
			rt.bash.ShutdownJobs()
		}

		// 停掉出网白名单代理（票 07）：生命周期与 Runtime 绑定。
		rt.opts.sandboxNetProxy.stop()

		// 停掉 auto memory 的后台工作（异步召回预取 + 抽取子代理）并等待退出。
		rt.memory.shutdown()

		var err error
		if rt.histories != nil {
			for _, sessionID := range rt.histories.SessionIDs() {
				if cleanupErr := cleanupBashOutputSessionDir(sessionID); cleanupErr != nil {
					runtimeLogger.warnf("api: session %q temp cleanup failed: %v", sessionID, cleanupErr)
				}
				if cleanupErr := cleanupToolOutputSessionDir(sessionID); cleanupErr != nil {
					runtimeLogger.warnf("api: session %q tool output cleanup failed: %v", sessionID, cleanupErr)
				}
			}
		}
		if rt.registry != nil {
			rt.registry.Close()
		}
		if rt.opts.tracer != nil {
			if e := rt.opts.tracer.Shutdown(); e != nil {
				err = errors.Join(err, e)
			}
		}
		rt.closeErr = err
	})
	return rt.closeErr
}

// Config returns the last loaded project config.
func (rt *Runtime) Config() *config.Settings {
	if rt == nil {
		return nil
	}
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return projectConfigFromSettings(rt.opts.settingsSnapshot)
}

// Settings exposes the merged settings.json snapshot for callers that need it.
func (rt *Runtime) Settings() *config.Settings {
	if rt == nil {
		return nil
	}
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return config.MergeSettings(nil, rt.opts.settingsSnapshot)
}

// UpdateSystemPrompt replaces the identity section of the system prompt.
// An empty text removes the identity section entirely. The change takes effect
// on the next Run/RunStream call — a request already in flight reads the prompt
// once at the start of its run loop and is unaffected by mid-run updates.
func (rt *Runtime) UpdateSystemPrompt(text string) {
	if rt == nil {
		return
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()

	if rt.opts.SystemPromptBuilder == nil {
		rt.opts.SystemPromptBuilder = NewSystemPromptBuilder()
	}
	rt.opts.SystemPromptBuilder.RemoveSection(SystemPromptSectionIdentity)
	if strings.TrimSpace(text) != "" {
		rt.opts.SystemPromptBuilder.AddSection(SystemPromptSectionIdentity, text, SystemPromptPriorityIdentity)
	}
	rt.opts.SystemPrompt = rt.opts.SystemPromptBuilder.Build()
}

// GetSystemPrompt returns the current fully-built system prompt.
func (rt *Runtime) GetSystemPrompt() string {
	if rt == nil {
		return ""
	}
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return rt.opts.SystemPrompt
}

// ReloadAgentsMD re-reads AGENTS.md from the project root and replaces the
// memory section of the system prompt. Takes effect on the next Run/RunStream.
func (rt *Runtime) ReloadAgentsMD() error {
	if rt == nil {
		return nil
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()

	memory, err := config.LoadAgentsMD(rt.opts.ProjectRoot, rt.opts.fsLayer)
	if err != nil {
		return fmt.Errorf("api: reload agents.md: %w", err)
	}
	// CLAUDE.md 家族（票 08）与 New() 的 loadAgentsMDCached 同口径并入：
	// root=项目根（.claude/local 层落点），stop=项目根的上一级（祖先链上界）。
	claudeStop := ""
	if root := strings.TrimSpace(rt.opts.ProjectRoot); root != "" {
		if abs, aerr := filepath.Abs(root); aerr == nil {
			claudeStop = filepath.Dir(abs)
		} else {
			claudeStop = filepath.Dir(filepath.Clean(root))
		}
	}
	if claude, cerr := config.LoadClaudeMdFamilyRooted(rt.opts.ProjectRoot, rt.opts.ProjectRoot, claudeStop); cerr != nil {
		runtimeLogger.warnf("claude.md family loader warning: %v", cerr)
	} else if strings.TrimSpace(claude) != "" {
		memory = strings.TrimSpace(claude + "\n\n" + strings.TrimSpace(memory))
	}

	if rt.opts.SystemPromptBuilder == nil {
		rt.opts.SystemPromptBuilder = NewSystemPromptBuilder()
	}
	rt.opts.SystemPromptBuilder.RemoveSection(SystemPromptSectionMemory)
	if strings.TrimSpace(memory) != "" {
		rt.opts.SystemPromptBuilder.AddSection(
			SystemPromptSectionMemory,
			fmt.Sprintf("## Memory\n\n%s", strings.TrimSpace(memory)),
			SystemPromptPriorityMemory,
		)
	}
	// 同步更新解析缓存：后续 spawn 的子 Runtime 复用此结果，保证子的 Memory
	// 段与父重建后的段落字节一致（否则子会拿到旧缓存、父子 prompt 分叉）。
	cached := memory
	rt.opts.agentsMD = &cached
	rt.opts.SystemPrompt = rt.opts.SystemPromptBuilder.Build()
	return nil
}

// UpdateSettings replaces the in-memory settings snapshot.
// The new snapshot is reflected immediately in Settings()/Config() getters
// and in the SandboxReport returned with each response.
// NOTE: fields like DisallowedTools and Env are read once during New()
// and are NOT re-evaluated at runtime — changing them via UpdateSettings
// does not affect already-registered tools or the sandbox manager.
// A restart is required for those fields to take effect.
func (rt *Runtime) UpdateSettings(s *config.Settings) {
	if rt == nil || s == nil {
		return
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	// Defensive clone: align with Settings() which clones on read.
	rt.opts.settingsSnapshot = config.MergeSettings(nil, s)
	// 票 05 遗留复核：settings 快照变更点发 ConfigChange（旁路，失败仅记日志）。
	// 键级 diff 由调用方按需消费；此处发事件面不比对快照内容（快照为整体替换
	// 语义，本就代表一次配置变更意图）。
	if rt.hooks != nil {
		if err := rt.hooks.Publish(hooks.Event{Type: hooks.ConfigChange, Payload: hooks.ConfigChangePayload{
			Source: "update_settings",
		}}); err != nil {
			runtimeLogger.warnf("agentsdk: ConfigChange hook failed: err=%v", err)
		}
	}
}

// AddMCPServer dynamically registers an MCP server at runtime.
// The cfg.Type determines the connection mode: "stdio" (Command+Args),
// "sse" (URL), or "http" (URL).
//
// 票14 幂等语义：同名 server（按 serverID=spec 判定）已注册时直接返回 nil
// （重复注册不重建连接、不报错），宿主 Admin 端点的重复下发天然收敛。
// deferred 面联动：server 标记 Deferred 时其工具在注册后并入 deferredToolState
// ——下发过滤、<available-deferred-tools> 清单段与 ToolSearch 发现面（注册表现读）
// 当回合即生效，修复票11 注记的「动态注册后下发过滤不生效」边界。
func (rt *Runtime) AddMCPServer(ctx context.Context, name string, cfg config.MCPServerConfig) error {
	if rt == nil {
		return fmt.Errorf("runtime is nil")
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()

	spec := mcpConfigToSpec(cfg)
	if strings.TrimSpace(spec) == "" {
		return fmt.Errorf("invalid MCP server config: empty spec")
	}
	// registry 把 serverID 规范化为 TrimSpace 后存储（registerMCPSession），
	// 幂等判定与后续 deferred 吸收按同一规范化键比较。
	serverID := strings.TrimSpace(spec)

	// 幂等：同 serverID 已注册即视为成功。ListMCPServers 内部取 registry 锁，
	// 此处持 rt.mu 调用安全（无锁序环：registry 不会反向取 rt.mu）。
	// 票04（缺陷 S2-01）：disabled 是重连预算耗尽的终态，幂等短路会让错误
	// 文案「re-register the server to recover」指引变成虚假成功死循环——
	// 命中且已 disabled 时先移除旧 server（旧 mcpSessionInfo 连同 disabled
	// 标记一并消失），再走下方正常注册路径重建。非 disabled 幂等语义不变。
	rebuildDisabled := false
	for _, info := range rt.registry.ListMCPServers() {
		if info.ServerID == serverID {
			if !rt.registry.IsMCPServerDisabled(serverID) {
				return nil
			}
			rebuildDisabled = true
			break
		}
	}
	if rebuildDisabled {
		// 先取旧工具名清 deferred 记账（Remove 后查不到），语义与
		// Runtime.RemoveMCPServer 一致；随后移除旧 server——旧 mcpSessionInfo
		// 连同 disabled 标记一并消失。
		if rt.deferred != nil {
			rt.deferred.evict(rt.registry.MCPServerToolNames(serverID))
		}
		if err := rt.registry.RemoveMCPServer(serverID); err != nil {
			return fmt.Errorf("re-register disabled mcp server %s: %w", serverID, err)
		}
	}

	opts := tool.MCPServerOptions{
		Headers:           cfg.Headers,
		Env:               cfg.Env,
		EnabledTools:      cfg.EnabledTools,
		DisabledTools:     cfg.DisabledTools,
		Deferred:          cfg.Deferred,
		TrustReadOnlyHint: cfg.TrustReadOnlyHint,
	}
	if cfg.TimeoutSeconds > 0 {
		opts.Timeout = time.Duration(cfg.TimeoutSeconds) * time.Second
	}
	if cfg.ToolTimeoutSeconds > 0 {
		opts.ToolTimeout = time.Duration(cfg.ToolTimeoutSeconds) * time.Second
	}

	if err := rt.registry.RegisterMCPServerWithOptions(ctx, serverID, name, opts); err != nil {
		return err
	}
	// deferred 面联动（票14）：把本 server 新注册的 deferred 工具并入
	// deferredToolState。此后 availableToolsForSession 对其做下发过滤，
	// systemPromptForSession 的清单段与 ToolSearch（注册表现读）同步可见。
	// 非 deferred server 的工具全量下发，无需记账。注册失败时不会走到这里。
	if cfg.Deferred && rt.deferred != nil {
		rt.deferred.absorb(rt.registry.MCPServerToolNames(serverID))
		// tool_search 缺位补挂：New() 时按当时的 deferred 配置判定是否附加
		// tool_search——宿主无任何 deferred server 时该工具不在注册表，动态
		// 添加 deferred server 后模型将无发现通道（死工具）。注册表现读语义
		// 保证补挂后的发现面覆盖后续注册。
		if _, err := rt.registry.Get(canonicalToolName(toolbuiltin.ToolSearchName)); err != nil {
			if err := rt.registry.Register(toolbuiltin.NewToolSearchToolFromRegistry(rt.registry)); err != nil {
				return err
			}
		}
	}
	return nil
}

// RemoveMCPServer disconnects and removes an MCP server by its serverID.
// 票14 收敛语义：server 的全部工具（含能力面）从注册表移除，会话级 deferred
// 激活集合中属于本 server 的名字一并清除——重放推导以注册表为准，残留条目
// 会让 rebuildFromHistory 反复激活已不存在的工具。进行中调用的收敛由
// registry.RemoveMCPServer 保证：会话句柄关闭后包装器的下次远程调用按
// 既有的会话关闭错误语义失败返回，不影响其余 server 与会话运行。
func (rt *Runtime) RemoveMCPServer(serverID string) error {
	if rt == nil {
		return fmt.Errorf("runtime is nil")
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.deferred != nil {
		rt.deferred.evict(rt.registry.MCPServerToolNames(serverID))
	}
	return rt.registry.RemoveMCPServer(serverID)
}

// ListMCPServers returns a snapshot of all registered MCP servers.
func (rt *Runtime) ListMCPServers() []tool.MCPServerInfo {
	if rt == nil {
		return nil
	}
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return rt.registry.ListMCPServers()
}

func mcpConfigToSpec(cfg config.MCPServerConfig) string {
	cfg.Type = strings.ToLower(strings.TrimSpace(cfg.Type))
	switch cfg.Type {
	case "stdio":
		return fmt.Sprintf("stdio://%s %s", cfg.Command, strings.Join(cfg.Args, " "))
	case "sse":
		return cfg.URL
	case "http", "":
		// Add +stream hint so the SDK uses Streamable HTTP transport
		// instead of SSE for plain https:// URLs.
		return addStreamHint(cfg.URL)
	default:
		return cfg.URL
	}
}

// addStreamHint adds a +stream hint to http(s) URLs that don't already have one.
func addStreamHint(url string) string {
	url = strings.TrimSpace(url)
	if url == "" {
		return url
	}
	lowered := strings.ToLower(url)
	if strings.HasPrefix(lowered, "https://") {
		return "https+stream://" + url[8:]
	}
	if strings.HasPrefix(lowered, "http://") {
		return "http+stream://" + url[7:]
	}
	return url
}

// ReloadSkill re-reads and re-registers a single skill from the filesystem.
// This is used when a SKILL.md file has been created or modified at runtime.
func (rt *Runtime) ReloadSkill(name string) error {
	if rt == nil {
		return fmt.Errorf("runtime is nil")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("skill name is empty")
	}

	skillDir := filepath.Join(rt.opts.ProjectRoot, ".agents", "skills", name)
	registration, err := skills.LoadSingleSkill(skillDir, rt.opts.fsLayer)
	if err != nil {
		return fmt.Errorf("api: reload skill %s: %w", name, err)
	}
	// 热重载路径同样对超大 SKILL.md 打 warn（与启动扫描 loadSkillDir 同款
	// 文案）：LoadSingleSkill 单 error 返回不宜承载非致命告警，这里以纯日
	// 志形态补齐缺口（票 skill-progressive-disclosure 回修③）。
	if w := skills.OversizeSkillWarning(filepath.Join(skillDir, "SKILL.md")); w != "" {
		runtimeLogger.warnf("skill loader warning: %v", w)
	}

	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.opts.skReg == nil {
		return fmt.Errorf("skills registry is nil")
	}
	// Unregister first to allow re-registration (Register would fail on duplicate name)
	rt.opts.skReg.Unregister(name)
	if err := rt.opts.skReg.Register(registration.Definition, registration.Handler); err != nil {
		return fmt.Errorf("api: register skill %s: %w", name, err)
	}
	return nil
}

// UnregisterSkill removes a skill from the registry by name.
func (rt *Runtime) UnregisterSkill(name string) bool {
	if rt == nil {
		return false
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.opts.skReg == nil {
		return false
	}
	return rt.opts.skReg.Unregister(name)
}

// DisabledSkills 返回当前禁用 skill 清单的快照。
func (rt *Runtime) DisabledSkills() []string {
	if rt == nil {
		return nil
	}
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return append([]string(nil), rt.opts.DisabledSkills...)
}

// agentsMDCached 返回当前 AGENTS.md 解析缓存快照（nil=尚未成功解析）。
// ReloadAgentsMD 持 rt.mu 写 rt.opts.agentsMD，而 subagentTool 持有的是注册
// 时的 opts 值拷贝（reload 不回写）——派发装配点必须经此活值读取，否则
// reload 后新派发的子 Runtime 拿旧解析结果，父子 prompt 的 Memory 段分叉。
// 读经 rt.mu 与写互斥；返回的 *string 不可变，调用方持有后共享安全。
func (rt *Runtime) agentsMDCached() *string {
	if rt == nil {
		return nil
	}
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return rt.opts.agentsMD
}

// DisabledMCP 返回当前禁用 MCP server 清单的快照。
func (rt *Runtime) DisabledMCP() []string {
	if rt == nil {
		return nil
	}
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return append([]string(nil), rt.opts.DisabledMCP...)
}

// SetDisabledSkills 运行时替换禁用 skill 清单：新增禁用项立即从主注册表移除，
// 完整清单随 buildSubOptions 继承给后续派发的所有子 runtime，保证禁用对主/子
// agent 一致生效。从清单移除的 skill 不会自动重新注册，宿主需显式 ReloadSkill。
func (rt *Runtime) SetDisabledSkills(names []string) {
	if rt == nil {
		return
	}
	normalized := normalizeDisabledNames(names)
	rt.mu.Lock()
	previous := disabledNameSet(rt.opts.DisabledSkills)
	rt.opts.DisabledSkills = normalized
	rt.mu.Unlock()
	// 只处理新增禁用项：已在清单中的重复移除无害但也无意义。
	for _, raw := range names {
		key := strings.ToLower(strings.TrimSpace(raw))
		if key == "" {
			continue
		}
		if _, existed := previous[key]; existed {
			continue
		}
		rt.UnregisterSkill(raw)
	}
}

// SetDisabledMCP 运行时替换禁用 MCP server 清单：新增禁用项立即从主 runtime
// 断开，完整清单随 buildSubOptions 继承给后续派发的所有子 runtime。从清单移除
// 的 server 不会自动重连，宿主需显式 AddMCPServer。
func (rt *Runtime) SetDisabledMCP(names []string) {
	if rt == nil {
		return
	}
	normalized := normalizeDisabledNames(names)
	rt.mu.Lock()
	rt.opts.DisabledMCP = normalized
	rt.mu.Unlock()
	// 已断开的 server 不在 ListMCPServers 里，天然只处理新增禁用项。
	for _, info := range rt.ListMCPServers() {
		if isDisabledServer(info.Name, normalized) {
			_ = rt.RemoveMCPServer(info.ServerID)
		}
	}
}

// ListSkills returns all registered skill definitions.
func (rt *Runtime) ListSkills() []skills.Definition {
	if rt == nil {
		return nil
	}
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	if rt.opts.skReg == nil {
		return nil
	}
	return rt.opts.skReg.List()
}

// Sandbox exposes the sandbox manager.
func (rt *Runtime) Sandbox() *sandbox.Manager {
	if rt == nil || rt.executor == nil {
		return nil
	}
	return rt.executor.Sandbox()
}

// SessionHistory returns a cloned snapshot of an existing session history.
func (rt *Runtime) SessionHistory(sessionID string) ([]message.Message, bool) {
	if rt == nil || rt.histories == nil {
		return nil, false
	}
	return rt.histories.Snapshot(sessionID)
}

// SessionContextUsage 返回会话当前上下文占用与窗口上限（tokens）。占用按
// 请求组装层的组装产物估算（Q6 口径）：摘要段 + 水位线后按修剪状态过滤 +
// 增量——被修剪决策滤掉的内容不计入，与模型实际收到的上下文同口径，进度条
// 不虚高；系统提示与可用工具定义的 overhead 照常计入。窗口上限取 compact
// 引擎的 limit；未启用自动压缩（compactor 为 nil）时回退 Options.TokenLimit，
// 再回退默认窗口。会话未加载（不存在或已被 LRU 逐出）时 ok=false。
func (rt *Runtime) SessionContextUsage(sessionID string) (used, limit int, ok bool) {
	bd, ok := rt.SessionContextBreakdown(sessionID)
	return bd.Used, bd.Limit, ok
}

// ContextBreakdown 描述会话上下文占用的构成分解，供宿主 UI 展示明细。
// Used 恒等于 Messages+SystemPrompt+Tools 之和，口径与 SessionContextUsage 一致。
type ContextBreakdown struct {
	Used         int // 总占用（tokens）
	Limit        int // 窗口上限（tokens）
	Messages     int // 历史消息 token
	SystemPrompt int // 系统提示词（含会话级 extra）token
	Tools        int // 可用工具定义 token
}

// SessionContextBreakdown 返回会话上下文占用的构成分解（消息/系统提示词/工具
// 定义）。消息成分按请求组装层的组装产物估算（与 SessionContextUsage 同口径，
// 即模型实际可见上下文）；会话未加载（不存在或已被 LRU 逐出）时 ok=false。
// 工具不细分来源（内置/MCP/技能在 registry 无来源标记）。
func (rt *Runtime) SessionContextBreakdown(sessionID string) (ContextBreakdown, bool) {
	if rt == nil || rt.histories == nil {
		return ContextBreakdown{}, false
	}
	hist, ok := rt.histories.Loaded(sessionID)
	if !ok {
		return ContextBreakdown{}, false
	}
	limit := defaultClaudeContextLimit
	if rt.compactor != nil {
		limit = rt.compactor.limit
	} else if rt.opts.TokenLimit > 0 {
		limit = rt.opts.TokenLimit
	}
	messages := 0
	counter := message.NaiveCounter{}
	for _, msg := range rt.assembler.assemble(sessionID, hist) {
		messages += counter.Count(msg)
	}
	systemPrompt := estimateStringTokens(rt.systemPromptForSession(sessionID, nil))
	tools := estimateToolTokens(availableToolsForSession(rt.registry, nil, rt.deferred))
	return ContextBreakdown{
		Used:         messages + systemPrompt + tools,
		Limit:        limit,
		Messages:     messages,
		SystemPrompt: systemPrompt,
		Tools:        tools,
	}, true
}

// ClearSession 清空指定 session 的历史记录。
// 返回 true 表示 session 存在并被清空，false 表示 session 不存在。
func (rt *Runtime) ClearSession(sessionID string) bool {
	if rt == nil || rt.histories == nil {
		return false
	}
	// 历史清空即会话终止：文件状态表、修剪账本与快照管理器一并释放，新会话从干净状态开始。
	rt.fileStates.release(sessionID)
	rt.prunes.release(sessionID)
	if rt.checkpoints != nil {
		rt.checkpoints.release(sessionID)
	}
	return rt.histories.Clear(sessionID)
}

// ClearSubagentSession 清除指定 subagent 子会话的缓存，使其无法再被追问。
// 返回 true 表示缓存存在并被清除，false 表示没有该子会话记录。
func (rt *Runtime) ClearSubagentSession(subSessionID string) bool {
	if rt == nil {
		return false
	}
	return rt.subagent.forgetSubSession(strings.TrimSpace(subSessionID))
}

// ----------------- internal helpers -----------------
