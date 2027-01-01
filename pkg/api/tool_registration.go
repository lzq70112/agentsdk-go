package api

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/config"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/runtime/skills"
	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
	toolbuiltin "github.com/lzq70112/agentsdk-go/pkg/tool/builtin"
)

// additionalDirsFileTools 是消费 additionalDirectories 边界的文件工具清单
//（票 02，官方 permissions.md Working Directories：Read/Write/Edit 及
// Glob/Grep；notebookedit/view_image 与 edit/read 同构一并覆盖）。
var additionalDirsFileTools = []string{"read", "write", "edit", "NotebookEdit", "glob", "grep", "view_image"}

// implPolicy 提取工具实例内置的 FS 策略（实现 SandboxPolicy() 访问器的
// 工具；未实现或无策略返回 nil）。
func implPolicy(impl tool.Tool) sandbox.FileSystemPolicy {
	type policyGetter interface{ SandboxPolicy() sandbox.FileSystemPolicy }
	if g, ok := impl.(policyGetter); ok {
		return g.SandboxPolicy()
	}
	return nil
}

func registerTools(registry *tool.Registry, opts Options, settings *config.Settings, skReg *skills.Registry) (*subagentTool, *toolbuiltin.BashTool, error) {
	entry := effectiveEntryPoint(opts)
	tools := opts.Tools
	var subagent *subagentTool
	var bash *toolbuiltin.BashTool

	if len(tools) == 0 {
		sandboxDisabled := settings != nil && settings.Sandbox != nil && settings.Sandbox.Enabled != nil && !*settings.Sandbox.Enabled
		if skReg == nil {
			skReg = skills.NewRegistry()
		}

		factories := builtinToolFactories(opts.ProjectRoot, sandboxDisabled, entry, settings, skReg, !opts.DisableVision)
		names := builtinOrder(entry)
		selectedNames := filterBuiltinNames(opts.EnabledBuiltinTools, names)
		for _, name := range selectedNames {
			if canonicalToolName(name) == subagentToolName {
				subagent = newSubagentTool(opts)
				// 查询/停止工具与 subagent 同源：共享任务注册表，且仅在启用
				// subagent 时出现。子 runtime 中注册保留（误调用由 Execute 返回
				// 明确拒绝），但经 HiddenFromDispatch 从下发列表隐藏。
				tools = append(tools, subagent,
					&subagentStatusTool{owner: subagent, disabled: opts.subagentDisabled},
					&subagentStopTool{owner: subagent, disabled: opts.subagentDisabled},
					&subagentOutputTool{owner: subagent, disabled: opts.subagentDisabled})
				continue
			}
			// bash 实例需在顶层可见：job 查询/停止工具共享其后台任务注册表，
			// 主 runtime 关闭时经它终止全部在跑 job。
			if canonicalToolName(name) == "bash" {
				if sandboxDisabled {
					bash = toolbuiltin.NewBashToolWithSandbox(opts.ProjectRoot, nil)
				} else {
					bash = toolbuiltin.NewBashToolWithRoot(opts.ProjectRoot)
				}
				bash.SetChildEnvAllowlist(opts.Sandbox.ChildEnvAllowlist)
				bash.SetCommandAllowlist(opts.Sandbox.BashAllowlist)
				// 沙箱 FS 边界 + 资源限流接线（票 06）：writeGuard 与并发命令
				// 上限只在受沙箱会话注入——sandboxDisabled 时不设，普通会话
				// 旧行为不受影响。writeGuard 用 opts.sandboxFS（New() 时与
				// Manager 同源构造的 FileSystemAllowList，含 AllowedPaths 与
				// memory 目录放行），非 nil 即接线。
				if !sandboxDisabled && opts.sandboxFS != nil {
					bash.SetWriteGuard(opts.sandboxFS)
				}
				if !sandboxDisabled && opts.Sandbox.ResourceLimit.MaxProcesses > 0 {
					bash.SetProcessLimit(opts.Sandbox.ResourceLimit.MaxProcesses)
				}
				// 出网白名单代理接线（票 07）：沙箱启用 + settings 配置了域
				// 名白名单时，bash 子进程环境注入指向宿主白名单代理的
				// HTTP(S)_PROXY——curl 等遵循代理变量的客户端出网即经白名
				// 单判定；沙箱关闭或无白名单不接线（旧行为）。
				if !sandboxDisabled && opts.sandboxNetProxy != nil && opts.sandboxNetProxy.addr != "" {
					bash.SetNetworkProxy("http://" + opts.sandboxNetProxy.addr)
				}
				if entry == EntryPointCLI {
					bash.AllowShellMetachars(true)
				}
				// 票 08 / GA-S4-15：powershell 与 bash 同一环境白名单与出网
				// 代理接线——凭据经 Get-ChildItem Env: 直读的通道与 bash
				// printenv 同罪；网络出口同一判定面。
				psTool := toolbuiltin.NewPowerShellToolWithRoot(opts.ProjectRoot)
				psTool.SetChildEnvAllowlist(opts.Sandbox.ChildEnvAllowlist)
				if !sandboxDisabled && opts.sandboxNetProxy != nil && opts.sandboxNetProxy.addr != "" {
					psTool.SetNetworkProxy("http://" + opts.sandboxNetProxy.addr)
				}
				if entry == EntryPointCLI {
					psTool.AllowShellMetachars(true)
				}
				tools = append(tools, bash,
					toolbuiltin.NewBashJobOutputTool(bash),
					toolbuiltin.NewBashJobStopTool(bash),
					toolbuiltin.NewMonitorTool(bash),
					psTool)
				continue
			}
			// memory_review/memory_save 依赖 Memory 配置（桶目录解析闭包由
			// New() 构造），未配置时不在 factories 里，这里跳过注册。
			if canonicalToolName(name) == toolbuiltin.MemoryReviewToolName {
				if opts.memoryBucketDir != nil {
					tools = append(tools, toolbuiltin.NewMemoryReviewTool(opts.memoryBucketDir))
				}
				continue
			}
			if canonicalToolName(name) == toolbuiltin.MemorySaveToolName {
				if opts.memoryBucketDir != nil {
					tools = append(tools, toolbuiltin.NewMemorySaveTool(opts.memoryBucketDir))
				}
				continue
			}
			// webfetch 域名权限：构造时注入当前 sandbox 的 NetworkPolicy
			// （未配网络策略时为 nil，工具侧放行，由 deny 规则兜底）。
			if canonicalToolName(name) == "webfetch" {
				tools = append(tools, toolbuiltin.NewWebFetchToolWithPolicy(opts.webFetchNetPolicy))
				continue
			}
			// websearch 同票03 接缝：出站请求固定发 Brave API，按目标 host
			// 校验网络策略，被 deny 的 host 不发起请求（工具侧返回明确错误）。
			if canonicalToolName(name) == "websearch" {
				tools = append(tools, toolbuiltin.NewWebSearchToolWithPolicy(opts.webFetchNetPolicy))
				continue
			}
			// plan 模式出入口（票 09）：启用 EnterPlanMode 时与 ExitPlanMode
			// 一并注册（进出是一对）；执行语义在权限链特判，不走工具 Execute。
			if canonicalToolName(name) == "enterplanmode" {
				tools = append(tools, newEnterPlanModeTool(), newExitPlanModeTool())
				continue
			}
			// worktree 出入口（票 08）：EnterWorktree/ExitWorktree 一对注册；
			// 执行语义在拦截链特判（建树回调在 Runtime Options，工具壳无从
			// 访问）。宿主未注入 WorktreeCreateFunc 时仍注册——EnterWorktree
			// 拒绝且可诊断，ExitWorktree 报「未进入」引导。
			if canonicalToolName(name) == "enterworktree" {
				tools = append(tools, toolbuiltin.NewEnterWorktreeTool(), toolbuiltin.NewExitWorktreeTool())
				continue
			}
			// Task 四件套（票 02 remaining-gaps）：宿主注入 SharedTaskStore 时
			// 注册官方同名工具组，主/子 runtime 经同一 store 共享清单；未注入
			// 时不注册（既有 task/TodoWrite 面不变）。
			if canonicalToolName(name) == "taskcreate" && opts.SharedTaskStore != nil {
				store := opts.SharedTaskStore
				tools = append(tools,
					toolbuiltin.NewTaskCreateTool(store),
					toolbuiltin.NewTaskGetTool(store),
					toolbuiltin.NewTaskUpdateTool(store),
					toolbuiltin.NewTaskListTool(store))
				continue
			}
			ctor := factories[name]
			if ctor == nil {
				continue
			}
			impl := ctor()
			if impl == nil {
				continue
			}
			// CLAUDE.md 家族子目录懒加载（票 08）：read 命中启动期未注入的
			// 子目录 CLAUDE.md 时尾部附带其内容（每文件预算 8KB 截断）。
			if read, ok := impl.(*toolbuiltin.ReadTool); ok {
				read.SetLazyClaudeMD(lazyClaudeMDResolver(opts.ProjectRoot))
			}
			tools = append(tools, impl)
		}

		if len(opts.CustomTools) > 0 {
			tools = append(tools, opts.CustomTools...)
		}
	}
	// 票 08：worktree 出入口的会话工作目录覆盖接线（bash 持久 cwd 基准与
	// 文件工具相对路径基准）。覆盖层实例在 New() 构建并挂 Runtime；注册期
	// 此处尚无实例，接线在 New() 内完成（applyWorktreeWorkdirOverride）。
	tools = withToolSearch(registry, tools, opts.DisableDeferredTools, opts.mcpServers)

	disallowed := toLowerSet(opts.DisallowedTools)
	if settings != nil && len(settings.DisallowedTools) > 0 {
		if disallowed == nil {
			disallowed = map[string]struct{}{}
		}
		for _, name := range settings.DisallowedTools {
			if key := canonicalToolName(name); key != "" {
				disallowed[key] = struct{}{}
			}
		}
		if len(disallowed) == 0 {
			disallowed = nil
		}
	}
	// bash 被禁用时其后台 job 查询/停止工具一并禁用（无启动来源）。
	if _, blocked := disallowed["bash"]; blocked {
		disallowed[canonicalToolName("job_output")] = struct{}{}
		disallowed[canonicalToolName("job_stop")] = struct{}{}
	}

	seen := make(map[string]struct{})
	for _, impl := range tools {
		if impl == nil {
			continue
		}
		name := strings.TrimSpace(impl.Name())
		if name == "" {
			continue
		}
		canon := canonicalToolName(name)
		if disallowed != nil {
			if _, blocked := disallowed[canon]; blocked {
				runtimeLogger.printf("tool %s skipped: disallowed", name)
				continue
			}
		}
		if _, ok := seen[canon]; ok {
			runtimeLogger.printf("tool %s skipped: duplicate name", name)
			continue
		}
		seen[canon] = struct{}{}
		if err := registry.Register(impl); err != nil {
			return nil, nil, fmt.Errorf("api: register tool %s: %w", impl.Name(), err)
		}
	}

	// 票 02（对齐官方 permissions.md Working Directories）：additionalDirectories
	// 扩展文件工具的读写边界——注入进每个文件工具内置 FS 策略的放行面（与
	// 沙箱 Manager 同源的 additionalSandboxPaths 清单）。在注册循环之后执行：
	// 工具实例此刻才构造完成。
	for _, dir := range additionalSandboxPaths(settings) {
		for _, name := range additionalDirsFileTools {
			impl, err := registry.Get(name)
			if err != nil || impl == nil {
				continue
			}
			toolbuiltin.AllowWorktreePath(implPolicy(impl), dir)
		}
	}

	return subagent, bash, nil
}

// withToolSearch 在存在 deferred 工具且机制未整体关闭时附加 tool_search
// 发现工具；宿主已自带同名工具时不重复附加。DisableDeferredTools=true 时
// deferred 机制整体关闭，deferred 标记视为普通工具全量下发。
//
// 存在性判定覆盖两类来源：tools 切片里的 DeferrableProvider 实现，以及
// mcpServers 配置的 server 级 Deferred 标志——MCP 工具此刻尚未注册（生产顺序
// registerTools → registerMCPServers），构造期扫描不到。发现面由
// NewToolSearchToolFromRegistry 在 Execute 时经注册表现读，后注册的 MCP
// deferred 工具可被搜到——否则只有 MCP 工具 deferred 时出现「被 deferred 过滤
// 但 ToolSearch 搜不到」的死工具（票10 审查前瞻风险，票11 修复）。
func withToolSearch(registry *tool.Registry, tools []tool.Tool, disableDeferred bool, mcpServers []mcpServer) []tool.Tool {
	hasDeferred := false
	for _, impl := range tools {
		if impl != nil && canonicalToolName(impl.Name()) == canonicalToolName(toolbuiltin.ToolSearchName) {
			return tools
		}
		if impl != nil && tool.ShouldDefer(impl) {
			hasDeferred = true
		}
	}
	for _, server := range mcpServers {
		if server.Deferred {
			hasDeferred = true
			break
		}
	}
	if !hasDeferred || disableDeferred {
		return tools
	}
	return append(tools, toolbuiltin.NewToolSearchToolFromRegistry(registry))
}

func builtinToolFactories(root string, sandboxDisabled bool, entry EntryPoint, settings *config.Settings, skReg *skills.Registry, visionEnabled bool) map[string]func() tool.Tool {
	factories := map[string]func() tool.Tool{}

	readCtor := func() tool.Tool {
		var read tool.Tool
		if sandboxDisabled {
			read = toolbuiltin.NewReadToolWithSandbox(root, nil)
		} else {
			read = toolbuiltin.NewReadToolWithRoot(root)
		}
		// 票 04：Read 图片直读跟随模型 vision 能力，与 view_image 同源接线。
		if setter, ok := read.(interface{ SetVisionEnabled(bool) }); ok {
			setter.SetVisionEnabled(visionEnabled)
		}
		return read
	}
	writeCtor := func() tool.Tool {
		if sandboxDisabled {
			return toolbuiltin.NewWriteToolWithSandbox(root, nil)
		}
		return toolbuiltin.NewWriteToolWithRoot(root)
	}
	editCtor := func() tool.Tool {
		if sandboxDisabled {
			return toolbuiltin.NewEditToolWithSandbox(root, nil)
		}
		return toolbuiltin.NewEditToolWithRoot(root)
	}
	// 票 07：NotebookEdit 与 edit 同构（沙箱 FS 边界 + FileState 守卫；快照
	// 链经 runtime 写类挂点自动覆盖）。
	notebookEditCtor := func() tool.Tool {
		if sandboxDisabled {
			return toolbuiltin.NewNotebookEditToolWithSandbox(root, nil)
		}
		return toolbuiltin.NewNotebookEditToolWithRoot(root)
	}

	// glob 对齐 Claude Code 文件发现语义：默认不尊重 gitignore（Data 带
	// ignore_files=bypassed）；grep 对齐 ripgrep：默认尊重。settings 显式
	// 配置 respectGitignore 时两者都跟随配置。
	globRespect, grepRespect := false, true
	if settings != nil && settings.RespectGitignore != nil {
		globRespect, grepRespect = *settings.RespectGitignore, *settings.RespectGitignore
	}
	grepCtor := func() tool.Tool {
		if sandboxDisabled {
			grep := toolbuiltin.NewGrepToolWithSandbox(root, nil)
			grep.SetRespectGitignore(grepRespect)
			return grep
		}
		grep := toolbuiltin.NewGrepToolWithRoot(root)
		grep.SetRespectGitignore(grepRespect)
		return grep
	}
	globCtor := func() tool.Tool {
		if sandboxDisabled {
			glob := toolbuiltin.NewGlobToolWithSandbox(root, nil)
			glob.SetRespectGitignore(globRespect)
			return glob
		}
		glob := toolbuiltin.NewGlobToolWithRoot(root)
		glob.SetRespectGitignore(globRespect)
		return glob
	}
	factories["read"] = readCtor
	factories["write"] = writeCtor
	factories["edit"] = editCtor
	factories["NotebookEdit"] = notebookEditCtor
	factories["grep"] = grepCtor
	factories["glob"] = globCtor
	factories["view_image"] = func() tool.Tool {
		return toolbuiltin.NewViewImageToolWithRoot(root, visionEnabled)
	}
	factories["skill"] = func() tool.Tool { return toolbuiltin.NewSkillTool(skReg, nil) }
	factories["task"] = func() tool.Tool { return toolbuiltin.NewTaskTool(&toolbuiltin.TaskStore{}) }
	factories[toolbuiltin.AskUserQuestionName] = func() tool.Tool { return toolbuiltin.NewAskUserQuestionTool() }

	return factories
}

func builtinOrder(entry EntryPoint) []string {
	_ = entry
	return []string{"bash", "read", "view_image", "write", "edit", "NotebookEdit", "glob", "grep", "webfetch", "websearch", "skill", "task", toolbuiltin.AskUserQuestionName, "EnterPlanMode", "EnterWorktree", "TaskCreate", "subagent", "monitor", "powershell", toolbuiltin.MemoryReviewToolName, toolbuiltin.MemorySaveToolName}
}

func filterBuiltinNames(enabled []string, order []string) []string {
	if enabled == nil {
		return append([]string(nil), order...)
	}
	if len(enabled) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(enabled))
	repl := strings.NewReplacer("-", "_", " ", "_")
	for _, name := range enabled {
		key := strings.ToLower(strings.TrimSpace(name))
		key = repl.Replace(key)
		if key != "" {
			set[key] = struct{}{}
		}
	}
	var filtered []string
	for _, name := range order {
		// 与 enabled 侧同规则归一后再比对：order 里含 "EnterPlanMode" 等
		// 大写原名，若不归一，yaml 配任意大小写都匹配不上而被静默过滤。
		key := strings.ToLower(strings.TrimSpace(name))
		key = repl.Replace(key)
		if _, ok := set[key]; ok {
			filtered = append(filtered, name)
		}
	}
	return filtered
}

func effectiveEntryPoint(opts Options) EntryPoint {
	entry := opts.EntryPoint
	if entry == "" {
		entry = opts.Mode.EntryPoint
	}
	if entry == "" {
		entry = defaultEntrypoint
	}
	return entry
}

// registerMCPServers 逐个注册 MCP server，返回实际连通的名单。单个 server
// 连接失败或被沙箱拒绝只告警跳过，不阻断 Runtime 创建——此前任一 MCP 失败
// 会让 New() 整体报错、宿主进程退出（stdio 型冷启动超时即炸），是单点故障。
// 连接失败的 server 也不进系统提示的 MCP 说明清单，避免模型调用不存在的
// 工具面；子代理后续 spawn 时会经池自然重试补连。
func registerMCPServers(ctx context.Context, registry *tool.Registry, manager *sandbox.Manager, servers []mcpServer) []mcpServer {
	connected := make([]mcpServer, 0, len(servers))
	for _, server := range servers {
		spec := server.Spec
		name := server.Name
		if name == "" {
			name = spec
		}
		if err := enforceSandboxHost(manager, spec); err != nil {
			runtimeLogger.warnf("[mcp] name=%s spec=%s denied by sandbox: %v", name, spec, err)
			continue
		}
		opts := tool.MCPServerOptions{
			Headers:           server.Headers,
			Env:               server.Env,
			EnabledTools:      server.EnabledTools,
			DisabledTools:     server.DisabledTools,
			Deferred:          server.Deferred,
			TrustReadOnlyHint: server.TrustReadOnlyHint,
		}
		if server.TimeoutSeconds > 0 {
			opts.Timeout = time.Duration(server.TimeoutSeconds) * time.Second
		}
		if server.ToolTimeoutSeconds > 0 {
			opts.ToolTimeout = time.Duration(server.ToolTimeoutSeconds) * time.Second
		}

		var err error
		if !hasMCPServerOptions(opts) {
			err = registry.RegisterMCPServer(ctx, spec, server.Name)
		} else {
			err = registry.RegisterMCPServerWithOptions(ctx, spec, server.Name, opts)
		}
		if err != nil {
			runtimeLogger.warnf("[mcp] name=%s spec=%s timeout=%s toolTimeout=%s headers=%d register failed: %v",
				name, spec, opts.Timeout, opts.ToolTimeout, len(opts.Headers), err)
			continue
		}
		runtimeLogger.printf("[mcp] name=%s spec=%s registered", name, spec)
		connected = append(connected, server)
	}
	return connected
}

func hasMCPServerOptions(opts tool.MCPServerOptions) bool {
	return len(opts.Headers) > 0 ||
		len(opts.Env) > 0 ||
		opts.Timeout > 0 ||
		len(opts.EnabledTools) > 0 ||
		len(opts.DisabledTools) > 0 ||
		opts.ToolTimeout > 0 ||
		// Deferred 单独存在也必须走 WithOptions 路径，否则标志在注册时丢失。
		opts.Deferred ||
		opts.TrustReadOnlyHint
}

func enforceSandboxHost(manager *sandbox.Manager, server string) error {
	if manager == nil || strings.TrimSpace(server) == "" {
		return nil
	}
	u, err := url.Parse(server)
	if err != nil || u == nil || strings.TrimSpace(u.Scheme) == "" {
		return nil
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	base, _, _ := strings.Cut(scheme, "+")
	switch base {
	case "http", "https", "sse":
		if err := manager.CheckNetwork(u.Host); err != nil {
			return fmt.Errorf("api: MCP host denied: %w", err)
		}
	}
	return nil
}

func resolveModel(ctx context.Context, opts Options) (model.Model, error) {
	if opts.Model != nil {
		return opts.Model, nil
	}
	if opts.ModelFactory != nil {
		mdl, err := opts.ModelFactory.Model(ctx)
		if err != nil {
			return nil, fmt.Errorf("api: model factory: %w", err)
		}
		return mdl, nil
	}
	return nil, ErrMissingModel
}

func defaultSessionID(entry EntryPoint) string {
	prefix := strings.TrimSpace(string(entry))
	if prefix == "" {
		prefix = string(defaultEntrypoint)
	}
	return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
}
