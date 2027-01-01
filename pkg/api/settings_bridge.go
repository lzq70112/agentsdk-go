package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/lzq70112/agentsdk-go/pkg/config"
	"github.com/lzq70112/agentsdk-go/pkg/model"
)

// loadSettings resolves settings.json using the new layered SettingsLoader and
// applies an optional explicit settings path on top. Runtime overrides from
// api.Options always win.
func loadSettings(opts Options) (*config.Settings, error) {
	loader := opts.SettingsLoader
	if loader == nil {
		loader = &config.SettingsLoader{ProjectRoot: opts.ProjectRoot}
	} else {
		clone := *loader // avoid mutating caller-provided loader
		loader = &clone
	}
	loader.FS = opts.fsLayer
	// layer 解析日志跟随 Runtime 的 Verbose 开关：每次 New（含子代理 spawn）
	// 都会加载 settings，not found 属常态，非 Verbose 运行不刷 stderr。
	loader.Verbose = opts.Verbose

	if opts.SettingsOverrides != nil {
		loader.RuntimeOverrides = config.MergeSettings(loader.RuntimeOverrides, opts.SettingsOverrides)
	}

	settings, err := loader.Load()
	if err != nil {
		return nil, fmt.Errorf("api: load settings: %w", err)
	}
	if settings == nil {
		return nil, errors.New("api: settings loader returned nil")
	}

	if path := strings.TrimSpace(opts.SettingsPath); path != "" {
		overlay, err := loadSettingsFile(path)
		if err != nil {
			return nil, err
		}
		if overlay != nil {
			if merged := config.MergeSettings(settings, overlay); merged != nil {
				settings = merged
			}
		}
	}

	if opts.SettingsOverrides != nil {
		if merged := config.MergeSettings(settings, opts.SettingsOverrides); merged != nil {
			settings = merged
		}
	}

	if settings.Env == nil {
		settings.Env = map[string]string{}
	}
	return settings, nil
}

// loadSettingsFile decodes a single settings.json file. Missing files are
// treated as errors because an explicit path signals caller intent.
func loadSettingsFile(path string) (*config.Settings, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("api: read settings file %s: %w", path, err)
	}
	var settings config.Settings
	if err := json.Unmarshal(data, &settings); err != nil {
		return nil, fmt.Errorf("api: decode settings %s: %w", path, err)
	}
	return &settings, nil
}

// applyPermissionDenyFromSettings 把 settings.Permissions.Deny 编译进运行时
// 可执行形式。无法执行的规则（非 bash 工具的 selector、语法畸形）显式告警，
// 避免"配置了 deny 但实际没拦"的假防护。
func applyPermissionDenyFromSettings(opts Options, settings *config.Settings) Options {
	if settings == nil || settings.Permissions == nil || len(settings.Permissions.Deny) == 0 {
		return opts
	}
	compiled, unenforceable := compileDenyRules(settings.Permissions.Deny)
	for _, rule := range unenforceable {
		runtimeLogger.warnf("permissions.deny rule %q is not enforced: only bare tool names and Bash command selectors take effect", rule)
	}
	opts.permissionDeny = compiled
	return opts
}

// applyPermissionAllowFromSettings 把 settings.Permissions.Allow 编译进运行时
// 可执行形式（票 01 缺口补齐：此前运行期只编译 Deny，Allow 零消费）。无法执
// 行的规则（非 bash/webfetch 工具的 selector、语法畸形）显式告警。New 期编译
// 的静态面只承载非 re-loadable 源（内存 SettingsOverrides 等）；磁盘面由
// settingsAllowReloader 每回合现读现编译（票 06，见 agent.go New 的接管逻辑）。
func applyPermissionAllowFromSettings(opts Options, settings *config.Settings) Options {
	if settings == nil || settings.Permissions == nil || len(settings.Permissions.Allow) == 0 {
		return opts
	}
	compiled, unenforceable := compileAllowRules(settings.Permissions.Allow)
	for _, rule := range unenforceable {
		runtimeLogger.warnf("permissions.allow rule %q is not enforced: only bare tool names and Bash/WebFetch/file-path selectors take effect", rule)
	}
	opts.permissionAllow = compiled
	return opts
}

// settingsAllowReloader 是票 06 的回合期 allow 现编译器：New 期构造，持有// re-loadable 的 settings 来源（显式 SettingsPath 文件 + SettingsLoader 分层
// loader）。executor 每回合经 currentAllowRules 现读现编译，使 promote /
// settings.json 删规则不重启、下一回合即生效（对齐官方「规则改动即时生效」）。
// SettingsOverrides 与 EmbedFS 内嵌层是内存/只读态，不参与现读（它们本就只
// 有 New 期能确定，静态基线已覆盖）。
type settingsAllowReloader struct {
	settingsPath string
	loader       *config.SettingsLoader
}

// newSettingsAllowReloader 从 Options 提取 re-loadable 来源。分层 loader 与
// loadSettings 同构造（宿主未注入时用默认 ProjectRoot loader）——普通项目部
// 署都有 .agents/settings.json 可读面；ProjectRoot 为空且无显式 SettingsPath
// （纯内存配置的调用方）返回 nil，executor 回落纯静态 allowRules（零行为变化）。
func newSettingsAllowReloader(opts Options) *settingsAllowReloader {
	r := &settingsAllowReloader{settingsPath: strings.TrimSpace(opts.SettingsPath)}
	if strings.TrimSpace(opts.ProjectRoot) != "" || opts.SettingsLoader != nil {
		loader := opts.SettingsLoader
		if loader == nil {
			loader = &config.SettingsLoader{ProjectRoot: opts.ProjectRoot}
		} else {
			clone := *loader // loader 可能被宿主复用，不共享指针
			loader = &clone
		}
		loader.FS = opts.fsLayer
		loader.Verbose = opts.Verbose
		r.loader = loader
	}
	if r.settingsPath == "" && r.loader == nil {
		return nil
	}
	return r
}

// coversRule 报告规则原文是否来自 re-loadable 磁盘源（票 06）：命中时该规
// 则由 reloader 回合期现编译接管，New 期不再静态编译（否则磁盘删规则后静
// 态基线仍放行、收不了权）。内存态（SettingsOverrides）规则不命中、保留静
// 态编译。票 06 / GB-206：磁盘加载失败（文件被删、JSON 坏、IO 错）时也报
// 接管——失败面由 currentAllowRules 产空编译面（从严收权），若此处回 false
// 规则会被 New 期静态编译固化，删规则/文件损坏后静态基线继续放行，复现已
// 修的收权失效洞（stale 放行比漏放行更危险）。
func (r *settingsAllowReloader) coversRule(rule string) bool {
	disk, loadFailed := r.loadDiskAllowStatus()
	if loadFailed {
		return true
	}
	for _, diskRule := range disk {
		if diskRule == rule {
			return true
		}
	}
	return false
}

// currentAllowRules 重新加载磁盘 settings 并现编译 Permissions.Allow。加载
// 失败（文件被删、JSON 坏）只告警并返回空编译面——磁盘不可读时按「无 allow
// 规则」从严处理（转审批），不做旧快照兜底（stale 放行比漏放行更危险）。
func (r *settingsAllowReloader) currentAllowRules() (compiled []allowRule, unenforceable []string) {
	allow := r.loadDiskAllow()
	if len(allow) == 0 {
		return nil, nil
	}
	compiled, unenforceable = compileAllowRules(allow)
	for _, rule := range unenforceable {
		runtimeLogger.warnf("permissions.allow rule %q is not enforced: only bare tool names and Bash/WebFetch/file-path selectors take effect", rule)
	}
	return compiled, unenforceable
}

// loadDiskAllowStatus 汇总 re-loadable 源的 allow 清单：显式 SettingsPath 文
// 件覆盖分层 loader 结果（与 loadSettings 的 overlay 顺序一致），每回合现读。
// 第二返回值报加载是否失败（票 06 / GB-206）：失败时 allow 为 nil，调用方
// （coversRule）不得把失败当「磁盘无此规则」回填静态基线。
func (r *settingsAllowReloader) loadDiskAllowStatus() (allow []string, failed bool) {
	if r.loader != nil {
		settings, err := r.loader.Load()
		if err != nil {
			runtimeLogger.warnf("permissions.allow turn reload failed: %v (falling back to no disk allow rules)", err)
			return nil, true
		}
		if settings != nil && settings.Permissions != nil {
			allow = settings.Permissions.Allow
		}
	}
	if r.settingsPath != "" {
		overlay, err := loadSettingsFile(r.settingsPath)
		if err != nil {
			runtimeLogger.warnf("permissions.allow turn reload failed for settings path %s: %v", r.settingsPath, err)
			return nil, true
		}
		if overlay != nil && overlay.Permissions != nil {
			allow = overlay.Permissions.Allow
		}
	}
	return allow, false
}

// loadDiskAllow 保持旧签名（currentAllowRules 消费）：失败按空清单处理并已
// 告警。
func (r *settingsAllowReloader) loadDiskAllow() []string {
	allow, _ := r.loadDiskAllowStatus()
	return allow
}

// applyPermissionModeFromSettings 把 settings.Permissions.DefaultMode 提取为
// 运行期权限模式（票 01）：空串 = 用户未配置，不拦截（向后兼容，见
// settings_types.go 的 GetDefaultSettings 注释）。
func applyPermissionModeFromSettings(opts Options, settings *config.Settings) Options {
	if settings == nil || settings.Permissions == nil {
		return opts
	}
	if mode := strings.TrimSpace(settings.Permissions.DefaultMode); mode != "" {
		opts.permissionMode = mode
	}
	return opts
}

// projectConfigFromSettings preserves the legacy Config() surface by
// returning a defensive snapshot of the merged settings. It ensures callers
// never observe a nil config even if settings loading failed earlier.
func projectConfigFromSettings(settings *config.Settings) *config.Settings {
	snapshot := config.MergeSettings(nil, settings)
	if snapshot == nil {
		snapshot = &config.Settings{}
	}
	if snapshot.Env == nil {
		snapshot.Env = map[string]string{}
	}
	if snapshot.Permissions == nil {
		snapshot.Permissions = &config.PermissionsConfig{}
	}
	return snapshot
}

// applyBehaviorKeysFromSettings 消费方案 B 迁移新键（票 T2）：settings.json
// 行为键驱动 Runtime Options。宿主显式设置的 Options 值优先（apply* 系列既有
// 契约：settings 只在宿主未设时填充）。
//
// builtinToolsMode/builtinToolsWhitelist 三态语义（spec D4，替代旧
// agent.enabled_tools 三态）解析为等效 EnabledBuiltinTools 面：
//   - all（或缺省）→ 不动 opts（nil = 全量，与现状等价）
//   - none → 非 nil 空切片（filterBuiltinNames 裁剪全部内建工具）
//   - whitelist → 清单（归一化由 filterBuiltinNames 承担，原文透传）
//
// 旧入口 Options.EnabledBuiltinTools 直传仍有效（兼容期）：宿主显式传了
// 该字段（含显式空切片）时 settings 三态不覆盖。
//
// MaxSessions：settings 显式配置（>0）且宿主未设（<=0）时应用；缺省回落
// withDefaults 兜底（与现状逐字段一致）。
func applyBehaviorKeysFromSettings(opts Options, settings *config.Settings) Options {
	if settings == nil {
		return opts
	}
	if opts.EnabledBuiltinTools == nil {
		switch settings.BuiltinToolsMode {
		case config.BuiltinToolsModeNone:
			opts.EnabledBuiltinTools = []string{}
		case config.BuiltinToolsModeWhitelist:
			if len(settings.BuiltinToolsWhitelist) > 0 {
				opts.EnabledBuiltinTools = append([]string(nil), settings.BuiltinToolsWhitelist...)
			}
		default:
			// all / 缺省：保持 nil 全量，零行为变化。
		}
	}
	if opts.MaxSessions <= 0 && settings.MaxSessions != nil && *settings.MaxSessions > 0 {
		opts.MaxSessions = *settings.MaxSessions
	}
	return opts
}

// applyReasoningEffortFromSettings 消费顶级 reasoningEffort（spec D1，唯一
// live 新键）：settings 配置进 provider 档位链——对 OpenAI 兼容 provider 经
// SetReasoningEffort 应用（与主仓 runtime-params 热更链路同源，锁内写并失效
// 缓存）；其他 provider 无档位概念，静默忽略。宿主经 Request.ReasoningEffort
// 的回合级覆盖不受影响（不同层次）。
func applyReasoningEffortFromSettings(opts Options, settings *config.Settings) Options {
	if settings == nil {
		return opts
	}
	effort := strings.TrimSpace(settings.ReasoningEffort)
	if effort == "" {
		return opts
	}
	if p, ok := opts.ModelFactory.(*model.OpenAIProvider); ok {
		p.SetReasoningEffort(effort)
	}
	return opts
}
