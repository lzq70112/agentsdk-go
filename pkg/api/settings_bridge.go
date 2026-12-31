package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/lzq70112/agentsdk-go/pkg/config"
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
// 行的规则（非 bash/webfetch 工具的 selector、语法畸形）显式告警。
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
