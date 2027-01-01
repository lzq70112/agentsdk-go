package api

import (
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lzq70112/agentsdk-go/pkg/config"
	"github.com/lzq70112/agentsdk-go/pkg/plugin"
	"github.com/lzq70112/agentsdk-go/pkg/runtime/skills"
	"github.com/lzq70112/agentsdk-go/pkg/runtime/subagents"
)

// pluginsOf 取 opts 内的插件清单（显式注入 + 解析态）：agent.go 装配路径已把
// resolvePlugins 结果写入 opts.plugins，直接复用；纯 Options 调用方（测试）
// 回落显式 Plugins。
func pluginsOf(opts Options) []plugin.Plugin {
	if len(opts.plugins) > 0 {
		return opts.plugins
	}
	return opts.Plugins
}

// ErrCommandNotFound 由 RenderCommand 在指令名未命中时返回（errors.Is 可判），
// 宿主据此把消息回落为普通对话。
var ErrCommandNotFound = errors.New("api: command not found")

// resolvePlugins merges manually injected plugins (Options.Plugins) with the
// ones auto-discovered from Options.PluginsDir, applying the DisabledPlugins
// list (plugin name, case-insensitive). Manual injection wins on plugin-name
// conflicts; the output is sorted by plugin name so downstream merges are
// deterministic.
func resolvePlugins(opts Options) ([]plugin.Plugin, []error) {
	disabled := disabledNameSet(opts.DisabledPlugins)
	var (
		out  []plugin.Plugin
		errs []error
		seen = map[string]struct{}{}
		add  = func(p plugin.Plugin, source string) {
			key := strings.ToLower(strings.TrimSpace(p.Manifest.Name))
			if key == "" {
				errs = append(errs, fmt.Errorf("api: plugin from %s has empty name", source))
				return
			}
			if _, off := disabled[key]; off {
				return
			}
			if _, dup := seen[key]; dup {
				return // 手动注入优先：同名发现插件丢弃
			}
			seen[key] = struct{}{}
			out = append(out, p)
		}
	)
	for _, p := range opts.Plugins {
		add(p, "options")
	}
	if dir := strings.TrimSpace(opts.PluginsDir); dir != "" {
		found, discErrs := plugin.Discover(dir)
		errs = append(errs, discErrs...)
		for _, p := range found {
			add(p, dir)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Manifest.Name < out[j].Manifest.Name })
	return out, errs
}

// pluginSkillRegistrations gathers skill registrations from resolved plugins,
// in plugin-name order for deterministic conflict resolution.
func pluginSkillRegistrations(plugins []plugin.Plugin) []skills.SkillRegistration {
	var out []skills.SkillRegistration
	for _, p := range plugins {
		out = append(out, p.Skills...)
	}
	return out
}

// pluginAgentRegistrations gathers subagent registrations from resolved plugins.
func pluginAgentRegistrations(plugins []plugin.Plugin) []subagents.SubagentRegistration {
	var out []subagents.SubagentRegistration
	for _, p := range plugins {
		out = append(out, p.Agents...)
	}
	return out
}

// pluginMCPServers merges plugin MCP configs by server name; on cross-plugin
// name conflicts the first plugin (name-sorted) wins.
func pluginMCPServers(plugins []plugin.Plugin) map[string]config.MCPServerConfig {
	if len(plugins) == 0 {
		return nil
	}
	out := make(map[string]config.MCPServerConfig)
	for _, p := range plugins {
		for name, cfg := range p.MCPServers {
			if _, ok := out[name]; !ok {
				out[name] = cfg
			}
		}
	}
	return out
}

// pluginCommands collects slash commands from resolved plugins sorted by
// command name; cross-plugin name conflicts resolve first-wins (plugin-name
// order), so Runtime.RenderCommand stays deterministic.
func pluginCommands(plugins []plugin.Plugin) []plugin.Command {
	var out []plugin.Command
	seen := map[string]struct{}{}
	for _, p := range plugins {
		for _, cmd := range p.Commands {
			key := strings.ToLower(cmd.Name)
			if _, dup := seen[key]; dup {
				continue // 同层跨插件同名先到先得（插件名字典序）
			}
			seen[key] = struct{}{}
			out = append(out, cmd)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// resolveStandaloneCommands loads project-level <root>/.claude/commands and
// user-level ~/.claude/commands standalone command definitions (ticket 03 gap
// 1). Missing directories are silently skipped (a warning is logged upstream);
// official precedence: project > user > plugin, enforced via plugin.MergeCommands.
func resolveStandaloneCommands(opts Options) []plugin.Command {
	var layers [][]plugin.Command
	for _, dir := range standaloneCommandDirs(opts) {
		cmds, err := plugin.LoadStandaloneCommands(dir)
		if err != nil {
			continue // 读取/解析失败静默跳过，不阻断启动（票 03 风险条款）
		}
		if len(cmds) > 0 {
			layers = append(layers, cmds)
		}
	}
	layers = append(layers, pluginCommands(pluginsOf(opts)))
	return plugin.MergeCommands(layers...)
}

// standaloneCommandDirs 按优先级序返回散置命令目录：项目级 .claude/commands
// 在前、用户级 ~/.claude/commands 在后；宿主显式注入的目录（Options.CommandDirs）
// 插在项目级之前（宿主知道自己要什么）。项目根为空时跳过项目级。
func standaloneCommandDirs(opts Options) []string {
	var dirs []string
	dirs = append(dirs, opts.CommandDirs...)
	if root := strings.TrimSpace(opts.ProjectRoot); root != "" {
		dirs = append(dirs, filepath.Join(root, ".claude", "commands"))
	}
	if home, ok := memoryHomeDir(); ok {
		dirs = append(dirs, filepath.Join(home, ".claude", "commands"))
	}
	return dirs
}

// Commands returns the slash commands contributed by all loaded plugins,
// sorted by command name. Empty when no plugin ships commands.
func (rt *Runtime) Commands() []plugin.Command {
	if rt == nil {
		return nil
	}
	return rt.commands
}

// RenderCommand renders a command template with user-supplied arguments
// ($ARGUMENTS / $1..$9 substitution, plus `!cmd` inline execution and `@file`
// references resolved against the runtime project root). ErrCommandNotFound
// when the name is not registered; errors.Is lets the host fall back to a
// normal turn. The returned CommandReport carries the matched command's
// allowed-tools/model frontmatter so the host can narrow the turn's tool
// surface and model without re-scanning the command table.
func (rt *Runtime) RenderCommand(name, args string) (string, error) {
	report, _, err := rt.RenderCommandReport(name, args)
	return report, err
}

// CommandReport 是 RenderCommandReport 的命令元数据投影：命中命令的
// allowed-tools 与 model frontmatter（空切片/空串 = 不收窄/不切模型）。
type CommandReport struct {
	AllowedTools []string
	Model        string
}

func (rt *Runtime) RenderCommandReport(name, args string) (string, CommandReport, error) {
	if rt == nil {
		return "", CommandReport{}, fmt.Errorf("api: runtime is nil")
	}
	key := strings.ToLower(strings.TrimSpace(name))
	for _, cmd := range rt.commands {
		if cmd.Name == key {
			root := strings.TrimSpace(rt.opts.ProjectRoot)
			out := cmd.RenderContext(args, root, "")
			return out, CommandReport{AllowedTools: cmd.AllowedTools, Model: cmd.Model}, nil
		}
	}
	return "", CommandReport{}, fmt.Errorf("%w: %s", ErrCommandNotFound, name)
}
