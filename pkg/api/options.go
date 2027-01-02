package api

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/config"
	"github.com/lzq70112/agentsdk-go/pkg/guard"
	hooks "github.com/lzq70112/agentsdk-go/pkg/hooks"
	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/middleware"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/plugin"
	"github.com/lzq70112/agentsdk-go/pkg/runtime/skills"
	"github.com/lzq70112/agentsdk-go/pkg/runtime/subagents"
	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
	toolbuiltin "github.com/lzq70112/agentsdk-go/pkg/tool/builtin"
)

var (
	ErrMissingModel        = errors.New("api: model factory is required")
	ErrConcurrentExecution = errors.New("concurrent execution on same session is not allowed")
	ErrRuntimeClosed       = errors.New("api: runtime is closed")
	ErrMaxIterations       = errors.New("max iterations reached")
	ErrToolUseDenied       = errors.New("api: tool use denied by hook")
)

var resolveProjectRoot = ResolveProjectRoot

var filepathAbs = filepath.Abs

type EntryPoint string

const (
	EntryPointCLI               EntryPoint = "cli"
	EntryPointCI                EntryPoint = "ci"
	EntryPointPlatform          EntryPoint = "platform"
	defaultEntrypoint                      = EntryPointCLI
	defaultMaxSessions                     = 1000
	defaultStopReinjectionLimit            = 3
	defaultStreamStallTimeout              = 60 * time.Second
)

type ModelTier string

const (
	ModelTierLow  ModelTier = "low"  // Low cost: Haiku
	ModelTierMid  ModelTier = "mid"  // Mid cost: Sonnet
	ModelTierHigh ModelTier = "high" // High cost: Opus
)

type ModeContext struct {
	EntryPoint EntryPoint
}

type SandboxOptions struct {
	Root          string
	AllowedPaths  []string
	NetworkAllow  []string
	ResourceLimit sandbox.ResourceLimits
	// ChildEnvAllowlist 是 bash 子进程环境白名单：非空时子进程环境仅保留
	// 名单内的变量（外加系统必需项），宿主其余环境变量（如 .env 注入的
	// 凭据）不再全量继承——模型经 printenv/env 直接读取宿主凭据的通道
	// 被封死。空切片 = 保持旧行为（全量继承）。
	ChildEnvAllowlist []string
	// BashAllowlist 是 bash 命令白名单：非 nil 时启用，命令必须命中至少
	// 一条模式（段级全命中）才放行，空切片即全禁；nil = 不启用（灰度期
	// 兜底）。模式语法与 permissions.deny 的 Bash selector 一致（"dws:*"
	// 前缀 / "docker ps" 精确 / "docker * ps" 通配）。启用后引号外的命令
	// 替换/进程替换恒拒绝——评估顺序 allow 白名单 → deny 规则 → 执行，
	// allow 管入口、deny 继续管名单内命令。
	BashAllowlist []string
}

type StreamStallConfig struct {
	Timeout time.Duration `json:"timeout"`
	// FallbackEnabled 是 fallback 的生效值（默认 true）。编程式配置请用
	// FallbackSet 三态指针：bool 无法区分「未设置」与「显式 false」（票 T31
	// #82：显式配 Timeout 而未配 fallback 时曾被零值静默关闭）。FallbackSet
	// 非 nil 时 it 覆盖默认；JSON 载荷的 fallback_enabled 仍落 FallbackEnabled。
	FallbackEnabled bool `json:"fallback_enabled"`
	// FallbackSet 三态显式配置（票 T31 #82）：nil=未配置（默认启用）；
	// 非 nil=显式 true/false。JSON 反序列化不填充此字段——settings 面
	// 经 *config.StreamStallConfig.FallbackEnabled *bool 三态在
	// applyStreamStallFromSettings 处映射到这里。
	FallbackSet *bool `json:"-"`
}

// MemoryOptions 配置 auto memory 子系统（spec docs/spec/2026-10-31-auto-memory.md）。
type MemoryOptions struct {
	// Enabled 三态开关：nil（默认）= 启用；显式 false = 整链路禁用（常驻提示、
	// 召回、写守卫、沙箱放行均无痕）。bool 无法区分"未设置"与"显式禁用"，
	// 沿用 RulesEnabled 的指针三态先例。
	Enabled *bool
	// Dir 记忆目录；空 = ~/.agents/memory/<bucket>（bucket 由 ProjectRoot
	// 绝对路径规范化派生）。非空时整体覆盖默认派生。
	Dir string
	// ExtraDirs 只读召回源（宿主挂载的用户手写知识目录）：只参与召回，
	// 永不附过期警示，写入一律拒绝。
	ExtraDirs []string
	// SelectorTier 是二期 LLM 选择器的模型档位；一期 keyword 选择器不使用。
	SelectorTier ModelTier

	// PerSession 开启会话级记忆隔离：auto 记忆桶按会话细分（<Dir>/sessions/
	// <sanitize(sessionID)>/），召回只扫当前会话的桶、抽取与游标也落在该桶内，
	// 多用户 IM 场景下不同会话的记忆互不串扰；extraDirs 仍是跨会话共享的召回源。
	// 常驻 memory-usage 提示在 PerSession 下不注入——主对话不再被指引主动写
	// 记忆，记忆统一由回合后的抽取链路维护（"用户明确要求记住"由抽取兜底）。
	PerSession bool

	// BucketKey 定制会话桶派生键（仅 PerSession=true 生效）：非 nil 时以返回
	// 值替代 sessionID 作为桶名，多个会话即可共享同一记忆桶（典型：宿主按
	// 项目归属返回 "project:<id>"，项目下所有会话记忆互通）。返回空串/纯空白
	// 回落 sanitize(sessionID)（默认行为，绝不落 "default" 桶）；回调 panic
	// 同样回落并告警。宿主须保证回调线程安全且快速返回（召回/抽取/整理每回
	// 合路径都会调用），禁止阻塞。
	BucketKey func(sessionID string) string

	// Dreaming 三态开关：nil（默认）= 启用后台整理（comate
	// memory_dreaming_enabled 默认开）；显式 false = 关闭自动整理，仅保留
	// 抽取与手动 memory_review。
	Dreaming *bool
	// DreamMinHours 是两次后台整理的最小间隔（小时），comate
	// _memory_dreaming_min_hours 默认 6。<=0 视为默认值。
	DreamMinHours float64

	// ExtractCooldownMinutes 是两次后台抽取的最小间隔（票 12 频率上限）：
	// 会话回合结束触发的抽取受冷却门约束，冷却期内游标照常推进（消息不会
	// 重复抽取，只是当批不生成记忆）。0 = 默认 30 分钟；负数 = 不冷却（旧
	// 行为，每回合都可抽取）。
	ExtractCooldownMinutes float64
	// ExtractMinNewMessages 是触发抽取的最小新增消息数（票 12 噪声门槛）：
	// 游标后新消息不足该数时跳过本轮（游标保留，与下次一起抽）。0 = 默认 3；
	// 负数 = 不设门槛（旧行为）。
	ExtractMinNewMessages int
	// ExtractMinConfidence 是抽取记忆的置信门槛（票 12）：strict 写守卫校验
	// frontmatter confidence 键，低于门槛（high>medium>low）的写入被拒。
	// 空 = 默认 "medium"；"off" = 不校验（旧行为）。
	ExtractMinConfidence string

	// autoDerived 标记本配置由 withDefaults 从 nil 派生（宿主未配置 Memory）。
	// 默认派生配置只保留一期语义（常驻提示/召回/写守卫），后台抽取不启用：
	// 抽取有子代理模型调用与记忆目录写盘副作用，不应在宿主从未提及 Memory
	// 时静默发生（spec §8 偏离点，见 maybeStartMemoryExtraction）。
	autoDerived bool
}

// enabled 报告 memory 是否启用：nil 配置 / nil 开关 / 显式 true 均视为启用。
func (m *MemoryOptions) enabled() bool {
	return m == nil || m.Enabled == nil || *m.Enabled
}

// dreamingEnabled 报告后台整理是否启用：nil 配置 / nil 开关 / 显式 true 均视
// 为启用（comate 默认开）。
func (m *MemoryOptions) dreamingEnabled() bool {
	return m == nil || m.Dreaming == nil || *m.Dreaming
}

// dreamMinHours 返回生效的整理冷却小时数（未配置或非法值回退默认 6）。
func (m *MemoryOptions) dreamMinHours() time.Duration {
	if m != nil && m.DreamMinHours > 0 {
		return time.Duration(m.DreamMinHours * float64(time.Hour))
	}
	return 6 * time.Hour
}

// extractCooldown 返回生效的抽取冷却时长（票 12 频率上限）：0/未配置 = 默认
// 30 分钟；负数 = 不冷却（旧行为）。
func (m *MemoryOptions) extractCooldown() time.Duration {
	if m == nil {
		return 30 * time.Minute
	}
	if m.ExtractCooldownMinutes < 0 {
		return 0
	}
	if m.ExtractCooldownMinutes == 0 {
		return 30 * time.Minute
	}
	return time.Duration(m.ExtractCooldownMinutes * float64(time.Minute))
}

// extractMinNewMessages 返回生效的抽取最小新增消息数（票 12）：0/未配置 =
// 默认 3；负数 = 不设门槛。
func (m *MemoryOptions) extractMinNewMessages() int {
	if m == nil || m.ExtractMinNewMessages == 0 {
		return 3
	}
	return m.ExtractMinNewMessages
}

// extractMinConfidence 返回生效的置信门槛（票 12）：空 = "medium"；"off" =
// 不校验。
func (m *MemoryOptions) extractMinConfidence() string {
	if m == nil || strings.TrimSpace(m.ExtractMinConfidence) == "" {
		return "medium"
	}
	return strings.ToLower(strings.TrimSpace(m.ExtractMinConfidence))
}

func (m *MemoryOptions) withDefaults(projectRoot string) *MemoryOptions {
	var cfg MemoryOptions
	if m != nil {
		cfg = *m
	}
	if cfg.SelectorTier == "" {
		cfg.SelectorTier = ModelTierLow
	}
	if !cfg.enabled() {
		return &cfg
	}
	dir := strings.TrimSpace(cfg.Dir)
	if dir == "" {
		// ProjectRoot 为空时 memory 视为禁用（没有可靠的桶名可派生）。
		if strings.TrimSpace(projectRoot) == "" {
			cfg.Enabled = boolValuePtr(false)
			return &cfg
		}
		home, ok := memoryHomeDir()
		if !ok {
			cfg.Enabled = boolValuePtr(false)
			return &cfg
		}
		dir = defaultMemoryDir(home, projectRoot)
	}
	if abs, err := filepathAbs(dir); err == nil {
		dir = abs
	}
	cfg.Dir = dir
	return &cfg
}

func (c StreamStallConfig) withDefaults() StreamStallConfig {
	cfg := c
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultStreamStallTimeout
	}
	// 票 T31 #82：三态语义——FallbackSet 未配置时 fallback 保持默认启用；
	// 仅显式 false 才关闭。此前 bool 零值被误读为「显式关闭」，显式配置
	// Timeout 而未配 fallback 的宿主 fallback 被静默关。
	if cfg.FallbackSet != nil {
		cfg.FallbackEnabled = *cfg.FallbackSet
	} else if !cfg.FallbackEnabled {
		cfg.FallbackEnabled = true
	}
	return cfg
}

type SkillRegistration struct {
	Definition skills.Definition
	Handler    skills.Handler
}

type SubagentRegistration struct {
	Definition subagents.Definition
	Handler    subagents.Handler
}

// SubagentCompletion 描述一次子 agent 完成事件。History 是该子会话自身的隔离历史
// 快照（不含主会话历史），宿主可据此在 SDK 之外持久化子会话，便于排查问题。
// StopReason 是子会话最后一个回合的原始 stop_reason（执行失败或创建失败时为空），
// 宿主可据此识别"输出被截断"类异常收尾。
type SubagentCompletion struct {
	MainSessionID string
	SubSessionID  string
	Name          string
	AgentType     string
	History       []message.Message
	StopReason    string
	Err           error
}

// SubagentHistorySnapshot 是宿主持久化的子会话历史快照（SubagentHistoryLoader
// 的返回载荷）。History 是子会话自身的隔离历史（不含主会话历史）；TypeName 是
// 首次派发的类型名（空 = 默认通用型），续跑时据此还原子 agent 的身份提示词并
// 做追问类型校验。
type SubagentHistorySnapshot struct {
	History  []message.Message
	TypeName string
}

type ModelFactory interface {
	Model(ctx context.Context) (model.Model, error)
}

type ModelFactoryFunc func(context.Context) (model.Model, error)

func (fn ModelFactoryFunc) Model(ctx context.Context) (model.Model, error) {
	if fn == nil {
		return nil, ErrMissingModel
	}
	return fn(ctx)
}

// 压缩归档触发方式：CompactTriggerThreshold 为水位达到阈值触发的主动压缩，
// CompactTriggerReactive 为 prompt-too-long 触发的反应式压缩（含自动压缩未
// 配置时的兜底路径），CompactTriggerManual 为宿主 /compact 手动命令触发（票 13）。
const (
	CompactTriggerThreshold = "threshold"
	CompactTriggerReactive  = "reactive"
	CompactTriggerManual    = "manual"
)

// CompactArchive 是压缩归档回调的载荷：一次压缩提交后，被替换出内存历史的
// 原始消息切片与边界元数据。SDK 不接触磁盘——存哪里、怎么存全部由宿主决定。
type CompactArchive struct {
	// SessionID 是发生压缩的会话 ID。
	SessionID string
	// Trigger 是压缩触发方式：CompactTriggerThreshold 或 CompactTriggerReactive。
	Trigger string
	// SummarizedCount 是被摘要掉的消息条数（含工具消息）。
	SummarizedCount int
	// PreserveCount 是压缩提交后保留在内存历史的原始消息条数（不含摘要消息）。
	PreserveCount int
	// Messages 是被替换掉的原始消息切片（含工具消息），为独立克隆，宿主可
	// 长期持有。
	Messages []message.Message
}

// CompactArchiver 在压缩提交点被调用，把被替换的原始消息递给宿主归档。
// 注入即开启；返回错误仅记日志、压缩照常提交，回合不受影响。
type CompactArchiver func(CompactArchive) error

// Options configures the unified SDK runtime.
type Options struct {
	EntryPoint        EntryPoint
	Mode              ModeContext
	ProjectRoot       string
	EmbedFS           fs.FS
	SettingsPath      string
	SettingsOverrides *config.Settings
	SettingsLoader    *config.SettingsLoader

	// SessionWorkdir 返回会话当前绑定的项目工作目录（空串 = 未绑定，跳过
	// 注入）。每回合现读：目录下存在 AGENTS.md 时以合成消息追加注入其内容
	//（路径+内容 sha 去重，变更补注入 supersede 版本）。只追加历史末尾、
	// 注入后不改写既有消息，符合 KV cache 契约。
	SessionWorkdir func(sessionID string) string

	// WorktreeCreateFunc 是宿主建树回调（票 08 EnterWorktree/ExitWorktree）：
	// 在项目仓 projDir 下为 agent 创建独立工作树，返回树根绝对路径与分支名；
	// 失败（非 git 仓、git 不可用等）返回错误并原样透传给模型（可诊断，不回
	// 落）。nil = 未配置，EnterWorktree 拒绝且可诊断；ExitWorktree 无条件可用
	// （有进树态时切回原目录）。SDK 保持 git 无关——建树/分支命名/落位全部
	// 由宿主决定（主仓 im/worktree.go 复用线程工作树的既有链）。
	WorktreeCreateFunc toolbuiltin.WorktreeCreateFunc

	Model        model.Model
	ModelFactory ModelFactory

	ModelPool            map[ModelTier]model.Model
	SubagentModelMapping map[string]ModelTier

	// NamedModels 按名字注册可选模型（宿主在 New 前为每个配置条目构建好
	// 实例）。回合请求经 Request.ModelName 按名选用——会话级模型选择的机制
	// 基础：模型名是请求级参数（业界惯例），实例池启动时固化、切换零重启。
	// 名字匹配大小写敏感（宿主保证配置清单内名字唯一）。
	NamedModels map[string]model.Model

	DefaultEnableCache bool

	SystemPrompt        string
	SystemPromptBuilder *SystemPromptBuilder
	RulesEnabled        *bool // nil = 默认启用，false = 禁用

	// SessionSystemPromptExtra 按会话返回追加到 system prompt 末尾的环境
	// 附加段（空串 = 无附加）。每次模型调用现读（systemPromptForSession）：
	// 宿主用它把会话级常量（绑定工作目录/临时目录等环境上下文）放进
	// system prompt 层（comate <system_env> 同款思路），替代随每条 user
	// 消息重复注入——消息历史零拷贝、压缩零影响、会话内累积成本 O(1)。
	// 仅主对话回合生效：子 agent 与记忆抽取/整理 fork 显式置空（环境段按
	// 主会话 ID 生成，对 sub-* 隔离会话无意义）。返回文本由宿主自行排版
	//（纯段落即可，它不在消息流里，无需 <system-reminder> 包装）。
	SessionSystemPromptExtra func(sessionID string) string

	Middleware             []middleware.Middleware
	MiddlewareTimeout      time.Duration
	MaxIterations          int
	Timeout                time.Duration
	TokenLimit             int
	TokenBudget            TokenBudgetConfig
	MaxToolOutputSize      int
	ToolConcurrency        int
	StopReinjectionLimit   int
	StreamStall            StreamStallConfig
	MaxSessions            int
	MaxConcurrentSubagents int
	// SubSessionCacheSize 是可追问子会话历史缓存的条数上限（内存治理
	// qa-2026-12-31）：超限按 LRU 淘汰最旧条目；被淘汰的子会话若宿主配置了
	// SubagentHistoryLoader 仍可从落盘快照回落加载续跑，追问能力不受损。
	// <=0 回落默认值 defaultSubSessionCacheSize；显式需要无上限时设一个
	// 足够大的正数。
	SubSessionCacheSize  int
	AsyncTaskRetainLimit int
	HistoryLoader        func(sessionID string) ([]message.Message, error) // restores persisted session history
	Tools                []tool.Tool
	EnabledBuiltinTools  []string
	DisallowedTools      []string
	CustomTools          []tool.Tool
	// ToolFilter 在每轮模型调用前按回合上下文过滤下发给模型的工具定义：
	// 入参是运行回合的 ctx 与本轮已组装的工具定义，返回值即模型实际可见的
	// 列表（返回入参切片表示不过滤）。典型用途：按回合身份隐藏渠道专属
	// 工具——如收件人绑定的发送类工具在无收件人身份的管理端/后台回合中
	// 直接不可见，而非调用后报错。只影响模型可见性，不影响工具注册与执行；
	// nil 表示不过滤。随 buildSubOptions 继承给子 runtime。
	ToolFilter func(ctx context.Context, defs []model.ToolDefinition) []model.ToolDefinition

	// SessionToolGate 按会话身份拒绝工具执行的宿主回调（会话工具门卫）：
	// 在权限 deny 评估点旁、PreToolUse 之前调用，命中即把拒绝原因落成
	// tool result 回给模型（回合不中断，模型读到原因自我纠正），与权限拒绝
	// 同一落点。典型用途：宿主内某类会话物理断手——工具保留在下发列表
	// （工具面跨会话一致，KV 前缀不分叉），仅执行层按会话拒调。
	// 返回 nil 放行；缺省 nil 时零行为变化。
	SessionToolGate func(sessionID, toolName string) error

	// SessionSandboxPolicy 按会话返回会话级沙箱策略（长线票子票 B
	// environment 沙箱策略资源化）：宿主按会话绑定的 environment 资源
	// pin 版本返回策略快照，runtimeToolExecutor 在 permissions.deny 之后、
	// 权限模式之前按会话收紧（增量收紧语义，只减不放：FS AllowedPaths 是
	// 追加放行目录；NetworkAllowDomains/BashAllowlist 非空即启用白名单门）。
	// nil 函数或返回 nil = 该会话未绑定（零行为变化）。子 runtime 经
	// BaseOptions 结构体拷贝天然继承（子 agent 与父会话同受环境策略约束）。
	SessionSandboxPolicy SessionSandboxPolicyResolver

	// SessionSkillGate 按会话返回 skill 放行清单（长线票子票 A agent 资源
	// skills 维度资源化）：宿主按会话绑定的 agent 资源 pin 版本返回清单，
	// 在 skill 工具执行（executeSkillWithGate，清单外拒绝走 ErrToolUseDenied
	// 落 tool result）与自动激活（executeSkills 的 Match 产物过滤）两层生效。
	// skill 工具本身保留在工具列表（工具面收窄走 ToolWhitelist），skill
	// 清单段保持全量（KV 前缀跨会话不分叉）。nil 函数或返回 nil = 该会话
	// 未绑定（零收窄，回归红线）。子 runtime 经 BaseOptions 结构体拷贝
	// 天然继承（子 agent 与父会话同受会话 skill 清单约束）。
	SessionSkillGate SessionSkillGateResolver
	MCPServers       []string

	// DisabledSkills 列出不注册的 skill 名（大小写不敏感）：New() 构建注册表时
	// 跳过，并随 buildSubOptions 继承给子 runtime，保证宿主的禁用决定对主/子
	// agent 一致生效。运行时可通过 Runtime.SetDisabledSkills 调整。
	DisabledSkills []string
	// DisabledMCP 列出不连接的 MCP server 配置名（settings.json mcp.servers 的键，
	// 大小写不敏感）：collectMCPServers 时跳过，并随 buildSubOptions 继承给子
	// runtime。运行时可通过 Runtime.SetDisabledMCP 调整。
	DisabledMCP []string

	// DisableVision 声明部署的模型不支持多模态输入：view_image 工具调用时
	// 返回固定拒绝文案（不报错中断回合）。缺省 false（支持视觉，零配置可用），
	// 并随 buildSubOptions 继承给子 runtime。宿主的 agent.vision 配置取反映射。
	DisableVision bool

	// DisableDeferredTools 整体关闭 deferred 工具机制（ToolSearch 模式）：
	// 即使工具实现了 ShouldDefer() 也全量下发，不附加 tool_search 工具、不
	// 构建激活状态、无激活注入——行为与机制引入前完全一致。缺省 false（启用
	// 机制；未标记 deferred 的工具不受影响）。随 buildSubOptions 继承给子
	// runtime，宿主用它一键回退到全量注入模式。
	DisableDeferredTools bool

	// PluginsDir 指向插件注册表根目录（installed_plugins.json 所在）：非空则
	// New() 时经 plugin.Discover 自动发现已安装且启用的插件，四类资源
	// （skills/agents/commands/MCP）并入运行时；空串=不自动发现。宿主典型值
	// ~/.agents/plugins。变更经宿主重启进程生效。
	PluginsDir string
	// Plugins 宿主手动注入的插件（自管加载时机），与 PluginsDir 的发现结果合并，
	// 插件名冲突时手动注入优先。注入后视为只读，由 SDK 在 New() 时消费。
	Plugins []plugin.Plugin
	// DisabledPlugins 列出整体不加载的插件名（大小写不敏感；禁用粒度是整个
	// 插件而非单资源），随 buildSubOptions 经 BaseOptions 继承给子 runtime。
	DisabledPlugins []string

	// CommandDirs 宿主显式注入的散置命令目录（每个目录下的 *.md 作为一个
	// /command，票 03 缺口 1）。优先级最高的层：CommandDirs > 项目级
	// <ProjectRoot>/.claude/commands > 用户级 ~/.claude/commands > 插件内
	// commands/（同名先到先得，对齐官方 slash-commands 覆盖口径）。目录缺失
	// 静默跳过。
	CommandDirs []string

	TypedHooks             []hooks.ShellHook
	HookMiddleware         []hooks.Middleware
	HookTimeout            time.Duration
	DisableSafetyHook      bool
	DisableSubagentSummary bool

	// SubagentCompletionHandler 在每次子 agent 完成时被调用（同步派发与后台任务都会触发），
	// 携带该子会话的隔离历史快照，供宿主在 SDK 之外落盘或观测。为 nil 时不回调。
	SubagentCompletionHandler func(SubagentCompletion)

	// SubagentHistoryLoader 在追问续跑的内存缓存未命中时被调用（典型：进程重启
	// 后凭宿主落盘的快照续跑——落盘经 SubagentCompletionHandler 由宿主完成，SDK
	// 不接触磁盘）。返回错误（含快照不存在）按"找不到子会话"拒绝追问；加载成功
	// 的历史回填内存缓存供后续追问复用。为 nil 时不回落，行为与未持久化一致。
	// 随 buildSubOptions 经 BaseOptions 继承给子 runtime。
	SubagentHistoryLoader func(mainSessionID, subSessionID string) (SubagentHistorySnapshot, error)

	// ScheduledFireHandler 在 cron 任务到期并成功注入会话后被调用，参数是推进后
	// 的任务快照（recurring 含新 NextRun；one-shot 含终态 LastRun）。注入只落
	// history 不驱动模型运行，宿主可借此发起唤醒回合让到期任务被真正执行。
	// 为 nil 时不回调。
	ScheduledFireHandler func(CronTask)

	Skills     []SkillRegistration
	Subagents  []SubagentRegistration
	AgentTypes []AgentType
	Sandbox    SandboxOptions
	// Memory 配置 auto memory 子系统；nil = 默认启用并派生默认目录（仅一期
	// 语义：常驻提示/召回/写守卫；后台抽取需宿主显式配置 Memory 才启用）。
	// 见 MemoryOptions 与 docs/spec/2026-10-31-auto-memory.md。
	Memory      *MemoryOptions
	AutoCompact CompactConfig
	// CompactArchiver 在压缩提交点（内存历史被替换之后）接收被替换的原始消息
	// 与边界元数据，供宿主在 SDK 之外落盘归档。SDK 不接触磁盘——存哪里、怎么
	// 存全部由宿主决定。注入即开启；回调返回错误仅记日志、压缩照常提交；为
	// nil 时不归档、行为与旧版一致。
	CompactArchiver  CompactArchiver
	OTEL             OTELConfig
	LogDir           string // directory for runtime logs; empty disables file logging (typical: <ProjectRoot>/.agents/logs)
	Verbose          bool   // when true, routine logs are also mirrored to stderr
	fsLayer          *config.FS
	settingsSnapshot *config.Settings
	skReg            *skills.Registry
	subMgr           *subagents.Manager
	// agentsMD 是 New() 时 AGENTS.md 的解析结果缓存（nil=尚未解析）：首次
	// 解析成功（含空串）后写回，子 Runtime spawn 经 buildSubOptions 继承后
	// 直接复用，不再逐次读盘 + @include 解析。*string 不可变、只读共享安全；
	// ReloadAgentsMD 成功后同步更新，保证后续 spawn 与父 Memory 段字节一致。
	agentsMD *string
	tracer   Tracer
	// permissionDeny 是 New() 时从 settings.Permissions.Deny 编译出的 deny
	// 规则（见 permission_deny.go），由 runtimeToolExecutor 在工具执行前拦截。
	permissionDeny []denyRule
	// permissionAllow 是 New() 时从 settings.Permissions.Allow 编译出的 allow
	// 规则（见 permission_allow.go，票 01 缺口补齐：此前 Allow 只加载不消费）。
	// 命中即免审批直通，由 runtimeToolExecutor 在 deny 之后、权限模式之前评估
	//（deny 恒赢）。仅 New() 内部设置，宿主不可见。
	permissionAllow []allowRule
	// guardPaths 是 New() 时构造的安全兜底检测器（票 04，pkg/guard）：critical
	// path rm/rmdir 与 protected paths 判定，任何权限模式（含 bypassPermissions）
	// 下命中即转审批，allow 规则与 hook 均不可豁免（safety check 先于 allow 求值，
	// 对齐官方 permission-modes.md）。仅 New() 内部设置，宿主不可见。
	guardPaths *guard.Guard
	// plugins 是 New() 时 resolvePlugins 的解析结果（手动注入 + 磁盘发现，
	// 已应用 DisabledPlugins），供 skills/agents/MCP/commands 四路合并消费。
	plugins []plugin.Plugin
	// subagentDisabled 是 SDK 内部字段：为 true 时该 runtime 内的 subagent tool
	// 退化为"调用即拒绝"的 no-op（Name/Description/Schema 不变以命中 prefix cache），
	// 用于在子 runtime 中硬阻断孙 agent 派生。仅 buildSubOptions 会设置它。
	subagentDisabled bool
	// subagentToolWhitelist 是子请求的工具白名单（票 01 剩余缺口）：agent 类型
	// 声明 AllowedTools 时由 buildSubOptions 设置，dispatch 写入子请求
	// Request.ToolWhitelist，收窄子会话请求面；nil = 全量继承（空清单回归红线）。
	subagentToolWhitelist []string
	// memoryExtractGuard 是抽取子代理专用的严格写守卫（spec §7.1）：write/edit
	// 只允许落记忆目录内的主题 .md。仅 memoryExtractor.buildSubOptions 会设置。
	memoryExtractGuard *memoryWriteGuard
	// memoryBucketDir 由 New() 在 registerTools 前构造：从 ctx 解析当前会话
	// 并返回其 auto 记忆桶绝对路径，供 memory_review 内置工具消费；Memory
	// 禁用或无派生目录时为 nil（工具不注册）。仅 New() 内部设置，宿主不可见。
	memoryBucketDir func(context.Context) (string, error)
	// mcpServers 是 New() 时 collectMCPServers 的合并结果（settings + 显式 +
	// 插件，已应用 disabled/managed 策略）：registerTools 需在 MCP 实际连接
	// 注册前感知 server 级 Deferred 标志，以决定是否附加 tool_search（票11）。
	// 仅 New() 内部设置，宿主不可见。
	mcpServers []mcpServer
	// webFetchNetPolicy 由 New() 在 registerTools 前从当前 sandbox Manager
	// 提取的网络策略：webfetch/websearch 工具 Execute 时按目标 host 校验
	// 域名放行面；Manager 为 nil 或未配网络策略时为 nil（工具侧放行，deny
	// 规则兜底）。仅 New() 内部设置，宿主不可见。
	webFetchNetPolicy sandbox.NetworkPolicy
	// sandboxFS 由 New() 在 registerTools 前从当前 sandbox Manager 提取的
	// FS 策略（票 06）：registerTools 把它注入受限 bash 的写守卫，bash 写
	// 边界与 Manager.CheckPath 同源；Manager 未配置 FS 策略时为 nil（不接
	// 线，旧行为）。仅 New() 内部设置，宿主不可见。
	sandboxFS sandbox.FileSystemPolicy
	// sandboxNetProxy 是受限会话的出网白名单代理（票 07）：settings 配置了
	// 域名白名单且沙箱启用时由 New() 启动，registerTools 把它的地址注入受
	// 限 bash 的 HTTP(S)_PROXY；nil = 未接线（沙箱关闭或无白名单）。仅
	// New() 内部设置，Runtime.Close 时停止。
	sandboxNetProxy *sandboxNetworkProxy
	// checkpointStore 是宿主指定的快照库目录（票 05）：非空时启用写类工具
	// 落盘前自动快照与 Runtime.Rewind/ListCheckpoints；空 = 禁用（行为与
	// 历史版本一致）。仅 New() 内部消费，宿主经 WithCheckpointStore 或导出
	// 字段 CheckpointStore 设置。
	checkpointStore string
	// CheckpointStore 是快照库目录的导出通道（票 14 遗留修复）：宿主用
	// 结构体字面量装配 New（im-robot 装配方式）时无法应用 func(*Options)
	// 选项函数，导出字段与 Options 其他宿主字段（HistoryLoader 等）同型。
	// 非空时启用；checkpointStore 非导出字段优先（WithCheckpointStore 语义
	// 不变），两者都空 = 禁用。
	CheckpointStore string
	// checkpointWorkdir 是快照相对路径解析基准（= sandbox root），New()
	// 内部设置。
	checkpointWorkdir string

	// SharedTaskStore 是可跨主/子 runtime 共享的任务清单（票 02 remaining-gaps）：
	// 非 nil 时 Runtime 注册官方同名 TaskCreate/TaskGet/TaskUpdate/TaskList
	// 四件套并绑定该 store——主 agent 与经 subagent 派发的子 agent 共用同一
	// 份清单（buildSubOptions 继承同一指针），实现协调者派发与子线程回写。
	// nil = 不注册四件套（既有 TodoWrite 型 task 工具行为不变）。
	SharedTaskStore *toolbuiltin.SharedTaskStore

	// ToolApprovalBridge 是工具调用审批回调（票 01 接口，票 02 实现通道）：
	// 权限模式判定"需要审批"时调用；返回 approved=true 放行，false 或错误
	// 按拒绝落 tool result（回合不崩）。nil = 无审批通道，需审批一律拒绝。
	ToolApprovalBridge func(sessionID, toolName string, params map[string]any) (approved bool, err error)

	// InteractiveToolApproval 开启 SDK 内建交互式审批通道（票 02）：开启后
	// 需审批的工具调用挂起回合，经 tool_approval_requested 事件送达宿主，
	// 由 DecideApproval 批准/拒绝后回合继续。与 ToolApprovalBridge 互补：
	//   - 均未启用：需审批一律拒绝（票 01 语义，向后兼容）；
	//   - 仅 Bridge：同步回调审批（无挂起事件）；
	//   - 仅 Interactive：挂起 + 事件 + DecideApproval（IM 审批卡/Admin API）；
	//   - 两者都启用：Bridge 优先（宿主自有同步通道时事件通道不生效）。
	InteractiveToolApproval bool

	// ToolApprovalTimeout 是内建审批通道的默认决议超时（>0 时生效）：超时
	// 未决议按默认拒绝处理（ErrApprovalTimeout），回合带拒绝原因继续不悬挂。
	// 0 = 使用 SDK 默认 5 分钟；负值 = 不限时，一直等待决议。
	ToolApprovalTimeout time.Duration

	// SessionAllowRules 是会话级 allow 规则（票 01，语法与官方
	// settings.Permissions.Allow 同构的 Tool(specifier)）：宿主按会话解析
	//（会话 meta、审批卡「始终放行」写入、线程继承快照），每回合装配。
	// 命中即免审批直通，与 settings Allow 并列评估；deny 恒赢（评估顺序
	// deny → allow → 沙箱 → mode）。nil = 未配置。
	SessionAllowRules []string

	// SessionPermMode 是会话权限档位回调（审批档位票 03 前置）：宿主按
	// sessionID 返回该会话的权限模式（官方四档枚举 camelCase 字面值），
	// effectivePermMode 非空优先、回落静态 permissionMode。单 runtime 多会话
	// 部署（im-robot）靠它表达「会话 meta 各自不同」；nil 函数或返回空串 =
	// 未配置（零行为变化）。sub-* 子会话的 ID 原样透传（宿主负责剥前缀回退
	// 解析父会话策略）。子 runtime 经 BaseOptions 结构体拷贝天然继承。
	SessionPermMode SessionPermModeResolver

	// SessionAllowRulesResolver 是会话级 allowRules 回调（审批档位票 03
	// 前置）：宿主按 sessionID 现解析返回规则清单（语法同
	// SessionAllowRules），executor 每回合按当前会话现编译评估——静态
	// SessionAllowRules 是 New 期一次性编译，无法表达多会话各自规则（如
	// 审批卡「始终放行」写入）。与静态字段并存时合并（静态在前、回调在后，
	// 编译层去重）；nil 函数或返回 nil = 未配置（零行为变化）。
	SessionAllowRulesResolver SessionAllowRulesResolver

	// SessionAllowOverrideResolver 是会话 allow 覆盖档位回调（残留收口票 06
	// / B-DEF-20）：宿主按 sessionID 返回 ""（并集现状）、"restrict"（生效
	// allow 面 = 会话规则 ∩ 静态面，含磁盘 settings 面）或 "replace"（生效
	// allow 面 = 仅会话规则，静态与磁盘面全部失效）。deny 面在任何档位下都
	// 不受影响（deny 独立评估、恒先于 allow）。线程继承快照约束（不得宽于
	// InheritedAllowRules 快照）由宿主合成会话规则时保证。nil 函数或返回
	// 其他值 = 并集现状（零行为变化，未知值告警回落）。
	SessionAllowOverrideResolver func(sessionID string) string

	// permissionMode 是 New() 时从 settings.Permissions.DefaultMode 提取的
	// 运行期权限模式（见 permission_mode.go），由 runtimeToolExecutor 在
	// deny 之后、PreToolUse 之前拦截。仅 New() 内部设置，宿主不可见。
	permissionMode string
}

func DefaultSubagentDefinitions() []subagents.Definition {
	return subagents.BuiltinDefinitions()
}

type Request struct {
	Prompt        string
	ContentBlocks []model.ContentBlock // Multimodal content; when non-empty, used alongside Prompt
	Mode          ModeContext
	SessionID     string
	RequestID     string    `json:"request_id,omitempty"` // Auto-generated UUID or user-provided
	Model         ModelTier // Optional: override model tier for this request
	// ModelName 按名字选用 NamedModels 中注册的模型（优先于 Model 档位）；
	// 空串或名字未注册时回落默认选模路径（tier → 子代理映射 → 默认模型）。
	// 宿主用它实现会话级模型选择：会话侧车存名字，每回合现读随请求下发。
	ModelName         string
	EnablePromptCache *bool // Optional: enable prompt caching (nil uses global default)
	// ReasoningEffort 是本回合的推理力度档位（low/medium/high；空 = 模型默认）。
	// 经 model.Request 透传为 OpenAI 兼容请求体的 reasoning_effort 采样参数——
	// 不进 messages/system/tools，切换档位不改变请求前缀，KV/prompt cache
	// 零失效（宿主实现会话级档位切换的机制基础）。子代理派发自动继承父回合
	// 档位（经回合 ctx 传递），无需逐次显式传入。
	ReasoningEffort string
	Traits          []string
	Tags            map[string]string
	Channels        []string
	Metadata        map[string]any
	// UserMetadata 随本回合的 user 消息写入会话历史 Metadata（与时间戳等
	// 框架键共存，键冲突时以宿主为准），随历史序列化自动落盘；不参与子任务
	// dispatch 元数据（那是 Metadata 的用途）。
	UserMetadata       map[string]any
	TeamMembers        []subagents.TeamMember
	TeamMaxAgents      int
	TeamMaxConcurrency int
	TargetSubagent     string
	ToolWhitelist      []string
	ForceSkills        []string
}

type Response struct {
	Mode            ModeContext
	RequestID       string `json:"request_id,omitempty"` // UUID for distributed tracing
	Result          *Result
	SkillResults    []SkillExecution
	Team            *subagents.TeamResult
	Subagent        *subagents.Result
	HookEvents      []hooks.Event
	ProjectConfig   *config.Settings
	Settings        *config.Settings
	SandboxSnapshot SandboxReport
	Tags            map[string]string
}

type Result struct {
	Output     string
	StopReason string
	Usage      model.Usage
	ToolCalls  []model.ToolCall
}

type SkillExecution struct {
	Definition skills.Definition
	Result     skills.Result
	Err        error
}

type SandboxReport struct {
	Roots          []string
	AllowedPaths   []string
	AllowedDomains []string
	ResourceLimits sandbox.ResourceLimits
}

// WithHistoryLoader sets a function that is called when a new session is created.
// The loader receives the session ID and should return previously persisted messages,
// or nil, nil if no history exists.
func WithHistoryLoader(loader func(string) ([]message.Message, error)) func(*Options) {
	return func(o *Options) { o.HistoryLoader = loader }
}

func WithMaxSessions(n int) func(*Options) {
	return func(o *Options) {
		if n > 0 {
			o.MaxSessions = n
		}
	}
}

func WithAutoCompact(config CompactConfig) func(*Options) {
	return func(o *Options) {
		o.AutoCompact = config
	}
}

// WithCompactArchiver 注入压缩归档回调。注入即开启（CompactConfig 无开关字段）；
// 传 nil 恢复默认（不归档，行为与未注入一致）。
func WithCompactArchiver(fn CompactArchiver) func(*Options) {
	return func(o *Options) {
		o.CompactArchiver = fn
	}
}

func WithLogDir(dir string) func(*Options) {
	return func(o *Options) {
		o.LogDir = dir
	}
}

// WithCheckpointStore 启用票 05 的文件快照/回滚：dir 为快照库存储目录
// （建议 <ProjectRoot>/.agents/checkpoints）。空串或不设置 = 禁用。
func WithCheckpointStore(dir string) func(*Options) {
	return func(o *Options) {
		o.checkpointStore = dir
	}
}

func WithVerbose(verbose bool) func(*Options) {
	return func(o *Options) {
		o.Verbose = verbose
	}
}

func WithOTEL(config OTELConfig) func(*Options) {
	return func(o *Options) {
		o.OTEL = config
	}
}

// WithMemoryOptions 配置 auto memory 子系统。Enabled 字段为三态（nil=启用），
// 需要禁用时用 WithMemoryDisabled 或显式 Enabled: boolPtr(false)。
func WithMemoryOptions(cfg MemoryOptions) func(*Options) {
	return func(o *Options) {
		clone := cfg
		o.Memory = &clone
	}
}

// WithMemoryDisabled 关闭 auto memory：整链路无痕（不注入常驻提示、不召回、
// 不拦写、不放宽沙箱）。
func WithMemoryDisabled() func(*Options) {
	return func(o *Options) {
		cfg := MemoryOptions{}
		if o.Memory != nil {
			cfg = *o.Memory
		}
		enabled := false
		cfg.Enabled = &enabled
		o.Memory = &cfg
	}
}

func (o Options) withDefaults() Options {
	if o.EntryPoint == "" {
		o.EntryPoint = defaultEntrypoint
	}
	if o.Mode.EntryPoint == "" {
		o.Mode.EntryPoint = o.EntryPoint
	}

	if o.ProjectRoot == "" || o.ProjectRoot == "." {
		if resolved, err := resolveProjectRoot(); err == nil {
			o.ProjectRoot = resolved
		} else {
			o.ProjectRoot = "."
		}
	}
	o.ProjectRoot = filepath.Clean(o.ProjectRoot)
	if trimmed := strings.TrimSpace(o.SettingsPath); trimmed != "" {
		if abs, err := filepathAbs(trimmed); err == nil {
			o.SettingsPath = abs
		} else {
			o.SettingsPath = trimmed
		}
	}

	if o.Sandbox.Root == "" {
		o.Sandbox.Root = o.ProjectRoot
	}

	if len(o.Sandbox.NetworkAllow) == 0 {
		o.Sandbox.NetworkAllow = defaultNetworkAllowList(o.EntryPoint)
	}

	if o.MaxSessions <= 0 {
		o.MaxSessions = defaultMaxSessions
	}
	if o.StopReinjectionLimit <= 0 {
		o.StopReinjectionLimit = defaultStopReinjectionLimit
	}
	o.StreamStall = o.StreamStall.withDefaults()
	if o.Memory == nil {
		// 宿主未配置 Memory：派生默认目录保持一期"默认启用"语义，但标记
		// autoDerived——后台抽取不在默认派生配置上运行（见 MemoryOptions）。
		o.Memory = (&MemoryOptions{}).withDefaults(o.ProjectRoot)
		o.Memory.autoDerived = true
	} else {
		o.Memory = o.Memory.withDefaults(o.ProjectRoot)
	}
	return o
}

// frozen returns a defensive copy of Options so callers can safely reuse/mutate
// the original Options struct without racing against a live Runtime.
func (o Options) frozen() Options {
	o.Mode = ModeContext{EntryPoint: o.Mode.EntryPoint}
	if o.SystemPromptBuilder != nil {
		o.SystemPromptBuilder = o.SystemPromptBuilder.Clone()
	}

	if len(o.Middleware) > 0 {
		o.Middleware = append([]middleware.Middleware(nil), o.Middleware...)
	}
	if len(o.Tools) > 0 {
		o.Tools = append([]tool.Tool(nil), o.Tools...)
	}
	if len(o.EnabledBuiltinTools) > 0 {
		o.EnabledBuiltinTools = append([]string(nil), o.EnabledBuiltinTools...)
	}
	if len(o.DisallowedTools) > 0 {
		o.DisallowedTools = append([]string(nil), o.DisallowedTools...)
	}
	if len(o.CustomTools) > 0 {
		o.CustomTools = append([]tool.Tool(nil), o.CustomTools...)
	}
	if len(o.MCPServers) > 0 {
		o.MCPServers = append([]string(nil), o.MCPServers...)
	}
	if len(o.DisabledSkills) > 0 {
		o.DisabledSkills = append([]string(nil), o.DisabledSkills...)
	}
	if len(o.DisabledMCP) > 0 {
		o.DisabledMCP = append([]string(nil), o.DisabledMCP...)
	}
	if len(o.DisabledPlugins) > 0 {
		o.DisabledPlugins = append([]string(nil), o.DisabledPlugins...)
	}
	if len(o.Plugins) > 0 {
		// 浅克隆防宿主后续 append/重排污染；条目内资源在 New() 合并时逐值复制。
		o.Plugins = append([]plugin.Plugin(nil), o.Plugins...)
	}
	if len(o.TypedHooks) > 0 {
		hooks := make([]hooks.ShellHook, len(o.TypedHooks))
		for i, hook := range o.TypedHooks {
			hooks[i] = hook
			if len(hook.Env) > 0 {
				hooks[i].Env = maps.Clone(hook.Env)
			}
		}
		o.TypedHooks = hooks
	}
	if len(o.HookMiddleware) > 0 {
		o.HookMiddleware = append([]hooks.Middleware(nil), o.HookMiddleware...)
	}
	if len(o.Skills) > 0 {
		skillsCopy := make([]SkillRegistration, len(o.Skills))
		for i, reg := range o.Skills {
			skillsCopy[i] = reg
			def := reg.Definition
			if len(def.Metadata) > 0 {
				def.Metadata = maps.Clone(def.Metadata)
			}
			if len(def.Matchers) > 0 {
				def.Matchers = append([]skills.Matcher(nil), def.Matchers...)
			}
			skillsCopy[i].Definition = def
		}
		o.Skills = skillsCopy
	}
	if len(o.Subagents) > 0 {
		subCopy := make([]SubagentRegistration, len(o.Subagents))
		for i, reg := range o.Subagents {
			subCopy[i] = reg
			def := reg.Definition
			def.BaseContext = def.BaseContext.Clone()
			if len(def.Matchers) > 0 {
				def.Matchers = append([]skills.Matcher(nil), def.Matchers...)
			}
			subCopy[i].Definition = def
		}
		o.Subagents = subCopy
	}
	if len(o.AgentTypes) > 0 {
		typesCopy := make([]AgentType, len(o.AgentTypes))
		for i, at := range o.AgentTypes {
			typesCopy[i] = at
			if len(at.AllowedTools) > 0 {
				typesCopy[i].AllowedTools = append([]string(nil), at.AllowedTools...)
			}
		}
		o.AgentTypes = typesCopy
	}

	o.Sandbox = freezeSandboxOptions(o.Sandbox)

	if o.Memory != nil {
		memory := *o.Memory
		memory.ExtraDirs = append([]string(nil), o.Memory.ExtraDirs...)
		o.Memory = &memory
	}

	if len(o.ModelPool) > 0 {
		o.ModelPool = maps.Clone(o.ModelPool)
	}
	if len(o.SubagentModelMapping) > 0 {
		o.SubagentModelMapping = maps.Clone(o.SubagentModelMapping)
	}
	if len(o.NamedModels) > 0 {
		o.NamedModels = maps.Clone(o.NamedModels)
	}

	return o
}

func freezeSandboxOptions(in SandboxOptions) SandboxOptions {
	out := in
	if len(in.AllowedPaths) > 0 {
		out.AllowedPaths = append([]string(nil), in.AllowedPaths...)
	}
	if len(in.NetworkAllow) > 0 {
		out.NetworkAllow = append([]string(nil), in.NetworkAllow...)
	}
	if in.ChildEnvAllowlist != nil {
		out.ChildEnvAllowlist = append([]string(nil), in.ChildEnvAllowlist...)
	}
	if in.BashAllowlist != nil {
		// BashAllowlist 保留空切片（= 全禁），只滤空白项。
		filtered := make([]string, 0, len(in.BashAllowlist))
		for _, p := range in.BashAllowlist {
			if p = strings.TrimSpace(p); p != "" {
				filtered = append(filtered, p)
			}
		}
		out.BashAllowlist = filtered
	}
	return out
}

// defaultNetworkAllowList 默认仅放行本机回环（票 30 #79 定案）：私网段
// （192.168.*、10.*、172.16.* 等）默认不放行，访问内网/外网均需显式配置
// Sandbox.NetworkAllow——默认面收窄后误放行内网服务的风险由配置显式化兜住。
// EntryPoint 参数保留以维持调用点形态（默认策略不再按入口区分）。
func defaultNetworkAllowList(_ EntryPoint) []string {
	return []string{
		"localhost",
		"127.0.0.1",
		"::1", // IPv6 localhost
	}
}

func (o Options) modeContext() ModeContext {
	mode := o.Mode
	if mode.EntryPoint == "" {
		mode.EntryPoint = o.EntryPoint
	}
	if mode.EntryPoint == "" {
		mode.EntryPoint = defaultEntrypoint
	}
	return mode
}

func (r Request) normalized(defaultMode ModeContext, fallbackSession string) Request {
	req := r
	if req.Mode.EntryPoint == "" {
		req.Mode.EntryPoint = defaultMode.EntryPoint
	}
	if req.SessionID == "" {
		req.SessionID = strings.TrimSpace(fallbackSession)
	}
	if req.Tags == nil {
		req.Tags = map[string]string{}
	}
	if req.Metadata == nil {
		req.Metadata = map[string]any{}
	}
	if len(req.ToolWhitelist) > 0 {
		req.ToolWhitelist = cloneStrings(req.ToolWhitelist)
	}
	if len(req.ContentBlocks) > 0 {
		req.ContentBlocks = append([]model.ContentBlock(nil), req.ContentBlocks...)
	}
	if len(req.TeamMembers) > 0 {
		req.TeamMembers = cloneTeamMembers(req.TeamMembers)
	}
	if len(req.Channels) > 0 {
		req.Channels = cloneStrings(req.Channels)
	}
	if len(req.Traits) > 0 {
		req.Traits = cloneStrings(req.Traits)
	}
	return req
}

func (r Request) activationContext(prompt string) skills.ActivationContext {
	ctx := skills.ActivationContext{Prompt: prompt}
	if len(r.Channels) > 0 {
		ctx.Channels = append([]string(nil), r.Channels...)
	}
	if len(r.Metadata) > 0 {
		if current := stringSlice(r.Metadata["api.current_paths"]); len(current) > 0 {
			ctx.CurrentPaths = current
		} else if current := stringSlice(r.Metadata["current_paths"]); len(current) > 0 {
			ctx.CurrentPaths = current
		}
	}
	if len(r.Traits) > 0 {
		ctx.Traits = append([]string(nil), r.Traits...)
	}
	if len(r.Tags) > 0 {
		ctx.Tags = maps.Clone(r.Tags)
	}
	if len(r.Metadata) > 0 {
		ctx.Metadata = maps.Clone(r.Metadata)
	}
	return ctx
}

func cloneStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := append([]string(nil), in...)
	slices.Sort(out)
	return slices.Compact(out)
}

func cloneTeamMembers(in []subagents.TeamMember) []subagents.TeamMember {
	if len(in) == 0 {
		return nil
	}
	out := make([]subagents.TeamMember, len(in))
	for i, member := range in {
		out[i] = subagents.TeamMember{
			Name:        strings.TrimSpace(member.Name),
			Instruction: strings.TrimSpace(member.Instruction),
		}
		if len(member.Metadata) > 0 {
			out[i].Metadata = maps.Clone(member.Metadata)
		}
		if len(member.ToolWhitelist) > 0 {
			out[i].ToolWhitelist = cloneStrings(member.ToolWhitelist)
		}
	}
	return out
}

// WithModelPool configures a pool of models indexed by tier.
func WithModelPool(pool map[ModelTier]model.Model) func(*Options) {
	return func(o *Options) {
		if pool != nil {
			o.ModelPool = pool
		}
	}
}

// WithSubagentModelMapping configures subagent-type-to-tier mappings for model selection.
// Keys should be lowercase subagent type names (e.g., "explore", "plan").
func WithSubagentModelMapping(mapping map[string]ModelTier) func(*Options) {
	return func(o *Options) {
		if mapping != nil {
			o.SubagentModelMapping = mapping
		}
	}
}

// WithNamedModels 注册按名字选用的模型池（Request.ModelName 消费）。
// 宿主为每个配置条目构建 model.Model 实例后传入；nil 不覆盖已有注册。
func WithNamedModels(models map[string]model.Model) func(*Options) {
	return func(o *Options) {
		if models != nil {
			o.NamedModels = models
		}
	}
}

// HookRecorder mirrors the historical api hook recorder contract.
type HookRecorder interface {
	Record(hooks.Event)
	Drain() []hooks.Event
}

// hookRecorder stores hook events for the response payload.
type hookRecorder struct {
	events []hooks.Event
}

func (r *hookRecorder) Record(evt hooks.Event) {
	if evt.Timestamp.IsZero() {
		evt.Timestamp = time.Now().UTC()
	}
	r.events = append(r.events, evt)
}

func (r *hookRecorder) Drain() []hooks.Event {
	defer func() { r.events = nil }()
	if len(r.events) == 0 {
		return nil
	}
	return append([]hooks.Event(nil), r.events...)
}

// defaultHookRecorder implements HookRecorder when callers do not provide one.
func defaultHookRecorder() *hookRecorder {
	return &hookRecorder{}
}

// runtimeHookAdapter wraps the hook executor and recorder.
type runtimeHookAdapter struct {
	executor *hooks.Executor
	recorder HookRecorder

	disableSafetyHook bool
	// memoryGuard 是 auto memory 的内部写守卫（Memory 禁用时为 nil）：
	// 在 SafetyCheck 之后、用户 hook 之前拦截记忆目录的写操作。
	memoryGuard *memoryWriteGuard
}

func (h *runtimeHookAdapter) PreToolUse(ctx context.Context, evt hooks.ToolUsePayload) (map[string]any, error) {
	params := evt.Params
	if h == nil {
		if err := hooks.SafetyCheck(evt.Name, params); err != nil {
			return nil, err
		}
		return params, nil
	}
	if !h.disableSafetyHook {
		// 票 05：PreSkillShellCommand 在 safety 评估前发（bash 命令面；旁路，
		// 失败仅记日志）。
		if cmd, _ := params["command"].(string); cmd != "" {
			if err := h.publish(hooks.Event{Type: hooks.PreSkillShellCommand, Payload: hooks.SkillShellCommandPayload{
				Command: cmd,
				Phase:   "pre_safety",
			}}); err != nil {
				fmt.Fprintf(os.Stderr, "agentsdk: PreSkillShellCommand hook failed: %v\n", err)
			}
		}
		if err := hooks.SafetyCheck(evt.Name, params); err != nil {
			return nil, err
		}
	}
	// 记忆写守卫：命中即 deny（错误经 ErrToolUseDenied 包装），不进用户 hook。
	// ctx 供主对话守卫解析当前会话 ID（origin_session_id 溯源补写）。
	if err := h.memoryGuard.preToolUse(ctx, evt.Name, params); err != nil {
		return nil, err
	}
	if h.executor == nil {
		return params, nil
	}
	results, err := h.executor.Execute(ctx, hooks.Event{Type: hooks.PreToolUse, Payload: evt})
	if err != nil {
		return nil, err
	}
	h.record(hooks.Event{Type: hooks.PreToolUse, Payload: evt})

	// Print hook stderr output for debugging
	for _, res := range results {
		if res.Stderr != "" {
			fmt.Fprint(os.Stderr, res.Stderr)
		}
	}

	for _, res := range results {
		if res.Output == nil {
			continue
		}
		// Check top-level decision
		if res.Output.Decision == "deny" {
			return nil, fmt.Errorf("%w: %s", ErrToolUseDenied, evt.Name)
		}
		// Check continue=false
		if res.Output.Continue != nil && !*res.Output.Continue {
			return nil, fmt.Errorf("%w: %s", ErrToolUseDenied, evt.Name)
		}
		// Check hookSpecificOutput for PreToolUse
		if hso := res.Output.HookSpecificOutput; hso != nil {
			if hso.UpdatedInput != nil {
				params = hso.UpdatedInput
			}
			switch hso.PermissionDecision {
			case "deny":
				return nil, fmt.Errorf("%w: %s", ErrToolUseDenied, evt.Name)
			case "ask":
				// 票 01 三缺之二：ask 决议走既有审批桥。无载具（直连 adapter）
				// 或无审批回调即拒——不静默放行、不直接 deny。
				carrier := hookCarrierFromContext(ctx)
				if carrier == nil || carrier.approval == nil {
					return nil, fmt.Errorf("%w: PreToolUse hook asked for approval of %s but no approval bridge is available", ErrToolUseDenied, evt.Name)
				}
				approved, err := carrier.approval(evt.Name, params)
				if err != nil {
					return nil, fmt.Errorf("%w: PreToolUse hook approval failed for %s: %v", ErrToolUseDenied, evt.Name, err)
				}
				if !approved {
					return nil, fmt.Errorf("%w: PreToolUse hook approval rejected for %s", ErrToolUseDenied, evt.Name)
				}
				carrier.ask = true
				carrier.askApproved = true
			case "allow":
				// 票 01 三缺之二：allow 决议 = 本次调用免审批直通，经载具
				// 传给 tool executor（豁免 mode 档位 needApproval；guardPaths
				// 强制审批与 plan 只读门不豁免——safety 先于 hook）。
				if carrier := hookCarrierFromContext(ctx); carrier != nil {
					carrier.allow = true
				}
			}
		}
	}
	return params, nil
}

func (h *runtimeHookAdapter) PostToolUse(ctx context.Context, evt hooks.ToolResultPayload) error {
	if h == nil || h.executor == nil {
		return nil
	}
	results, err := h.executor.Execute(ctx, hooks.Event{Type: hooks.PostToolUse, Payload: evt})
	if err != nil {
		return err
	}
	h.record(hooks.Event{Type: hooks.PostToolUse, Payload: evt})

	// Print hook stderr output for debugging
	for _, res := range results {
		if res.Stderr != "" {
			fmt.Fprint(os.Stderr, res.Stderr)
		}
	}

	// Check if any hook wants to stop
	for _, res := range results {
		if res.Output != nil && res.Output.Continue != nil && !*res.Output.Continue {
			return fmt.Errorf("hooks: PostToolUse hook requested stop: %s", res.Output.StopReason)
		}
		// 票 01 三缺之三：收集 additionalContext，经载具落为 tool result 末尾
		// 的 system-reminder（下一轮上下文可见）。
		if res.Output != nil {
			if hso := res.Output.HookSpecificOutput; hso != nil && hso.AdditionalContext != "" {
				if carrier := hookCarrierFromContext(ctx); carrier != nil {
					carrier.additionalContext = append(carrier.additionalContext, hso.AdditionalContext)
				}
			}
		}
	}
	return nil
}

func (h *runtimeHookAdapter) Stop(ctx context.Context, reason string) error {
	_, err := h.evaluateStop(ctx, reason)
	return err
}

func (h *runtimeHookAdapter) evaluateStop(ctx context.Context, reason string) (string, error) {
	if h == nil || h.executor == nil {
		return "", nil
	}
	payload := hooks.StopPayload{Reason: reason}
	results, err := h.executor.Execute(ctx, hooks.Event{Type: hooks.Stop, Payload: payload})
	if err != nil {
		return "", err
	}
	for _, res := range results {
		if res.Stderr != "" {
			fmt.Fprint(os.Stderr, res.Stderr)
		}
		if res.Output == nil {
			continue
		}
		if blockingReason, ok := stopBlockingReason(res.Output); ok {
			payload.BlockingError = blockingReason
			break
		}
	}
	h.record(hooks.Event{Type: hooks.Stop, Payload: payload})
	return payload.BlockingError, nil
}

func stopBlockingReason(out *hooks.HookOutput) (string, bool) {
	if out == nil {
		return "", false
	}
	if strings.EqualFold(strings.TrimSpace(out.Decision), "block") {
		if reason := strings.TrimSpace(out.Reason); reason != "" {
			return reason, true
		}
		if reason := strings.TrimSpace(out.StopReason); reason != "" {
			return reason, true
		}
		return "blocked by stop hook", true
	}
	if out.Continue != nil && !*out.Continue {
		if reason := strings.TrimSpace(out.StopReason); reason != "" {
			return reason, true
		}
		if reason := strings.TrimSpace(out.Reason); reason != "" {
			return reason, true
		}
		return "blocked by stop hook", true
	}
	return "", false
}

func (h *runtimeHookAdapter) SessionStart(ctx context.Context, evt hooks.SessionStartPayload) error {
	if h == nil || h.executor == nil {
		return nil
	}
	if err := h.executor.Publish(hooks.Event{Type: hooks.SessionStart, Payload: evt}); err != nil {
		return err
	}
	h.record(hooks.Event{Type: hooks.SessionStart, Payload: evt})
	return nil
}

func (h *runtimeHookAdapter) SessionEnd(ctx context.Context, evt hooks.SessionEndPayload) error {
	if h == nil || h.executor == nil {
		return nil
	}
	if err := h.executor.Publish(hooks.Event{Type: hooks.SessionEnd, Payload: evt}); err != nil {
		return err
	}
	h.record(hooks.Event{Type: hooks.SessionEnd, Payload: evt})
	return nil
}

func (h *runtimeHookAdapter) SubagentStart(ctx context.Context, evt hooks.SubagentStartPayload) error {
	if h == nil || h.executor == nil {
		return nil
	}
	if err := h.executor.Publish(hooks.Event{Type: hooks.SubagentStart, Payload: evt}); err != nil {
		return err
	}
	h.record(hooks.Event{Type: hooks.SubagentStart, Payload: evt})
	return nil
}

func (h *runtimeHookAdapter) SubagentStop(ctx context.Context, evt hooks.SubagentStopPayload) error {
	if h == nil || h.executor == nil {
		return nil
	}
	if err := h.executor.Publish(hooks.Event{Type: hooks.SubagentStop, Payload: evt}); err != nil {
		return err
	}
	h.record(hooks.Event{Type: hooks.SubagentStop, Payload: evt})
	return nil
}

func (h *runtimeHookAdapter) SubagentComplete(ctx context.Context, evt hooks.SubagentCompletePayload) error {
	if h == nil || h.executor == nil {
		return nil
	}
	if err := h.executor.Publish(hooks.Event{Type: hooks.SubagentComplete, Payload: evt}); err != nil {
		return err
	}
	h.record(hooks.Event{Type: hooks.SubagentComplete, Payload: evt})
	return nil
}

// 票 12 P2：hooks 高频事件族 adapter 方法（发布 + 录制，与既有事件同型）。

func (h *runtimeHookAdapter) PreCompact(ctx context.Context, evt hooks.PreCompactPayload) error {
	return h.publish(hooks.Event{Type: hooks.PreCompact, Payload: evt})
}

func (h *runtimeHookAdapter) PostCompact(ctx context.Context, evt hooks.PostCompactPayload) error {
	return h.publish(hooks.Event{Type: hooks.PostCompact, Payload: evt})
}

func (h *runtimeHookAdapter) PreModelSwitch(ctx context.Context, evt hooks.ModelSwitchPayload) error {
	return h.publish(hooks.Event{Type: hooks.PreModelSwitch, Payload: evt})
}

func (h *runtimeHookAdapter) PostModelSwitch(ctx context.Context, evt hooks.ModelSwitchPayload) error {
	return h.publish(hooks.Event{Type: hooks.PostModelSwitch, Payload: evt})
}

func (h *runtimeHookAdapter) FileChanged(ctx context.Context, evt hooks.FileChangedPayload) error {
	return h.publish(hooks.Event{Type: hooks.FileChanged, Payload: evt})
}

func (h *runtimeHookAdapter) Notification(ctx context.Context, evt hooks.NotificationPayload) error {
	return h.publish(hooks.Event{Type: hooks.Notification, Payload: evt})
}

func (h *runtimeHookAdapter) publish(evt hooks.Event) error {
	if h == nil {
		return nil
	}
	if h.executor != nil {
		if err := h.executor.Publish(evt); err != nil {
			return err
		}
	}
	// 录制不依赖 executor：无 hooks 配置的会话事件仍要进响应载荷（票 12）。
	h.record(evt)
	return nil
}

func (h *runtimeHookAdapter) record(evt hooks.Event) {
	if h == nil || h.recorder == nil {
		return
	}
	h.recorder.Record(evt)
}
