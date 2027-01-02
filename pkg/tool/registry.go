package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/mcp"
)

// Registry keeps the mapping between tool names and implementations.
type Registry struct {
	mu          sync.RWMutex
	tools       map[string]Tool
	mcpSessions []*mcpSessionInfo
	validator   Validator
	// reconnectCfg 是 MCP 断线重连的全局配置（票 03）：nil = defaultReconnectConfig。
	reconnectCfg *ReconnectConfig
	// closeCh 在 Registry.Close 时关闭，终止在途重连循环。
	closeCh chan struct{}
	// closeOnce 保证 closeCh 只被关闭一次。
	closeOnce sync.Once
}

type mcpListChangedHandler = func(context.Context, *mcp.ClientSession)

// defaultMCPServerConnectTimeout 是未显式配置 Timeout 时的初始化握手超时。
// 语义参考 gocode handshakeTimeout（mcpclient.go:294）：npx 冷启动（首次
// 下载依赖）可能远超 10s，30s 是官方同类客户端的保守缺省。
const defaultMCPServerConnectTimeout = 30 * time.Second

// 默认实现走进程级会话池：同一 (spec, options) 全进程只建一条连接，主
// Runtime 与子 Runtime 的 spawn 共享（见 mcp_pool.go）。测试经替换本变量
// 注入 stub——stub 会话不入池，池化语义对其透明（release 兜底直关）。
var newMCPClient = func(ctx context.Context, spec string, handler mcpListChangedHandler) (*mcp.ClientSession, error) {
	session, _, err := acquireMCPSession(ctx, spec, MCPServerOptions{}, handler)
	return session, err
}

var buildMCPTransport = mcp.BuildSessionTransport //nolint:staticcheck // TODO: migrate to ConnectSession

type MCPServerOptions struct {
	Headers       map[string]string
	Env           map[string]string
	Timeout       time.Duration
	EnabledTools  []string
	DisabledTools []string
	ToolTimeout   time.Duration
	// Deferred 标记该 server 的全部工具经 ToolSearch 按需暴露（注册进注册表
	// 但不进下发 tools 数组）；零值 false=现状全量下发。只影响 wrapper 的
	// ShouldDefer 报告，不影响连接（不参与会话池签名——同 spec 不同标志共享
	// 同一条连接是安全的）。
	Deferred bool
	// TrustReadOnlyHint 是票 11 的信任面覆写：server 自报的
	// ToolAnnotations.ReadOnlyHint 默认不信任（零值 false，工具一律按非只读
	// 处理——写型谎报在 default 档转审批而非免审批直通，与票 01 deny 从严
	// 口径统一）。宿主显式 true 时才透传自报值。
	TrustReadOnlyHint bool
}

// MCPServerInfo describes a registered MCP server for management/inspection.
type MCPServerInfo struct {
	Name      string
	ServerID  string
	Type      string // "stdio" | "sse" | "http" | "unknown" (derived from spec)
	ToolCount int
}

var newMCPClientWithOptions = func(ctx context.Context, spec string, opts MCPServerOptions, handler mcpListChangedHandler) (*mcp.ClientSession, error) {
	session, _, err := acquireMCPSession(ctx, spec, opts, handler)
	return session, err
}

// NewRegistry creates a registry backed by the default validator.
func NewRegistry() *Registry {
	return &Registry{
		tools:     make(map[string]Tool),
		validator: DefaultValidator{},
		closeCh:   make(chan struct{}),
	}
}

// Register inserts a tool when its name is not in use.
func (r *Registry) Register(tool Tool) error {
	if tool == nil {
		return fmt.Errorf("tool is nil")
	}
	name := tool.Name()
	if name == "" {
		return fmt.Errorf("tool name is empty")
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if _, exists := r.tools[name]; exists {
		return fmt.Errorf("tool %s already registered", name)
	}

	r.tools[name] = tool
	return nil
}

// Get fetches a tool by name.
func (r *Registry) Get(name string) (Tool, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	tool, exists := r.tools[name]
	if !exists {
		return nil, fmt.Errorf("tool %s not found", name)
	}
	return tool, nil
}

// List produces a snapshot of all registered tools.
func (r *Registry) List() []Tool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	tools := make([]Tool, 0, len(r.tools))
	for _, tool := range r.tools {
		tools = append(tools, tool)
	}
	return tools
}

// SetValidator swaps the validator instance used before execution.
func (r *Registry) SetValidator(v Validator) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.validator = v
}

// Execute runs a registered tool after optional schema validation.

func (r *Registry) Execute(ctx context.Context, name string, params map[string]interface{}) (_ *ToolResult, err error) {
	tool, err := r.Get(name)
	if err != nil {
		return nil, err
	}

	if schema := tool.Schema(); schema != nil {
		r.mu.RLock()
		validator := r.validator
		r.mu.RUnlock()

		if validator != nil {
			if err := validator.Validate(params, schema); err != nil {
				return nil, fmt.Errorf("tool %s validation failed: %w", name, err)
			}
		}
	}

	result, execErr := tool.Execute(ctx, params)
	return result, execErr
}

// RegisterMCPServer discovers tools exposed by an MCP server and registers them.
// serverPath accepts either an http(s) URL (SSE transport) or a stdio command.
func (r *Registry) RegisterMCPServer(ctx context.Context, serverPath, serverName string) error {
	ctx = nonNilContext(ctx)
	if strings.TrimSpace(serverPath) == "" {
		return fmt.Errorf("server path is empty")
	}
	serverName = strings.TrimSpace(serverName)
	connectCtx, cancel := context.WithTimeout(ctx, defaultMCPServerConnectTimeout)
	defer cancel()

	session, err := newMCPClient(connectCtx, serverPath, r.mcpToolsChangedHandler(serverPath))
	if err != nil {
		if ctxErr := connectCtx.Err(); ctxErr != nil {
			return fmt.Errorf("connect MCP client: %w", ctxErr)
		}
		return fmt.Errorf("connect MCP client: %w", err)
	}
	if session == nil {
		return fmt.Errorf("connect MCP client: session is nil")
	}
	success := false
	defer func() {
		if !success {
			// 会话来自池（或测试 stub）：池化会话按引用归还，stub 走兜底直关。
			_ = releaseMCPSession(mcpPoolKey(serverPath, MCPServerOptions{}), session)
		}
	}()

	if err := connectCtx.Err(); err != nil {
		return fmt.Errorf("initialize MCP client: connect context: %w", err)
	}
	if session.InitializeResult() == nil {
		return fmt.Errorf("initialize MCP client: mcp session missing initialize result")
	}

	listCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	var tools []*mcp.Tool
	for tool, iterErr := range session.Tools(listCtx, nil) {
		if iterErr != nil {
			return fmt.Errorf("list MCP tools: %w", iterErr)
		}
		tools = append(tools, tool)
	}
	if len(tools) == 0 {
		return fmt.Errorf("MCP server returned no tools")
	}

	wrappers, names, err := buildRemoteToolWrappers(session, serverName, tools, MCPServerOptions{})
	if err != nil {
		return err
	}
	if err := r.registerMCPSession(serverPath, serverName, session, wrappers, names, MCPServerOptions{}); err != nil {
		return err
	}
	if err := r.registerMCPCapabilityToolsFor(serverPath, serverName, session, MCPServerOptions{}); err != nil {
		return err
	}

	success = true
	return nil
}

func (r *Registry) RegisterMCPServerWithOptions(ctx context.Context, serverPath, serverName string, opts MCPServerOptions) error {
	ctx = nonNilContext(ctx)
	if strings.TrimSpace(serverPath) == "" {
		return fmt.Errorf("server path is empty")
	}
	serverName = strings.TrimSpace(serverName)

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultMCPServerConnectTimeout
	}

	connectCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	session, err := newMCPClientWithOptions(connectCtx, serverPath, opts, r.mcpToolsChangedHandler(serverPath))
	if err != nil {
		if ctxErr := connectCtx.Err(); ctxErr != nil {
			return fmt.Errorf("connect MCP client: %w", ctxErr)
		}
		// 票 03 OAuth 第一落点：认证失败（401/403）时错误透出 server 名，
		// 让宿主/用户能定位是哪个 server 的 token 配置失效。
		return wrapMCPAuthError(serverName, fmt.Errorf("connect MCP client: %w", err))
	}
	if session == nil {
		return fmt.Errorf("connect MCP client: session is nil")
	}
	success := false
	defer func() {
		if !success {
			// 会话来自池（或测试 stub）：池化会话按引用归还，stub 走兜底直关。
			_ = releaseMCPSession(mcpPoolKey(serverPath, opts), session)
		}
	}()

	if err := connectCtx.Err(); err != nil {
		return fmt.Errorf("initialize MCP client: connect context: %w", err)
	}
	if session.InitializeResult() == nil {
		return fmt.Errorf("initialize MCP client: mcp session missing initialize result")
	}

	listCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var tools []*mcp.Tool
	for tool, iterErr := range session.Tools(listCtx, nil) {
		if iterErr != nil {
			return fmt.Errorf("list MCP tools: %w", iterErr)
		}
		tools = append(tools, tool)
	}
	if len(tools) == 0 {
		return fmt.Errorf("MCP server returned no tools")
	}

	wrappers, names, err := buildRemoteToolWrappers(session, serverName, tools, opts)
	if err != nil {
		return err
	}
	if err := r.registerMCPSession(serverPath, serverName, session, wrappers, names, opts); err != nil {
		return err
	}
	if err := r.registerMCPCapabilityToolsFor(serverPath, serverName, session, opts); err != nil {
		return err
	}

	success = true
	return nil
}

// registerMCPCapabilityToolsFor 在常规工具注册完成后按能力协商注册
// prompts/resources 工具面；失败仅告警（能力面缺失不应让 server 注册失败，
// 对齐 registerMCPServers 的单点降级语义），常规工具面不受影响。
func (r *Registry) registerMCPCapabilityToolsFor(serverID, serverName string, session *mcp.ClientSession, opts MCPServerOptions) error {
	capWrappers, capNames, err := registerMCPCapabilityTools(session, serverName, opts)
	if err != nil {
		log.Printf("tool registry: register MCP capability tools (server=%s): %v", serverName, err)
		return nil
	}
	if len(capWrappers) == 0 {
		return nil
	}
	r.mu.Lock()
	// 票 11：原「for 内仅 continue」的死循环残留已删——撞名跳过由下方统一
	// 处理（r.tools[name] 已存在时不覆盖）。
	var info *mcpSessionInfo
	for _, it := range r.mcpSessions {
		if it != nil && it.serverID == strings.TrimSpace(serverID) && it.session == session {
			info = it
			break
		}
	}
	if info != nil {
		if info.capToolNames == nil {
			info.capToolNames = map[string]struct{}{}
		}
		for i, name := range capNames {
			if _, exists := r.tools[name]; exists && r.tools[name] != nil {
				continue
			}
			r.tools[name] = capWrappers[i]
			info.capToolNames[name] = struct{}{}
		}
	}
	r.mu.Unlock()
	return nil
}

// Close terminates all tracked MCP sessions.
// Errors are logged and ignored to avoid masking shutdown flows.
func (r *Registry) Close() {
	r.closeOnce.Do(func() { close(r.closeCh) })
	r.mu.Lock()
	sessions := r.mcpSessions
	r.mcpSessions = nil
	r.mu.Unlock()

	for _, info := range sessions {
		if err := closeMCPSessionInfo(info); err != nil {
			log.Printf("tool registry: close MCP session: %v", err)
		}
	}
}

// ListMCPServers returns a snapshot of all registered MCP servers.
func (r *Registry) ListMCPServers() []MCPServerInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()
	result := make([]MCPServerInfo, 0, len(r.mcpSessions))
	for _, info := range r.mcpSessions {
		if info == nil {
			continue
		}
		result = append(result, MCPServerInfo{
			Name:      info.serverName,
			ServerID:  info.serverID,
			Type:      mcpServerTypeFromSpec(info.serverID),
			ToolCount: len(info.toolNames),
		})
	}
	return result
}

// MCPPromptCommandEntry 描述一个已注册的 MCP prompt 能力面工具（宿主命令化
// 的数据源，票 13）。
type MCPPromptCommandEntry struct {
	Server      string
	Prompt      string
	Description string
	Arguments   []string
	ToolName    string
}

// MCPPromptCommands 返回当前注册表里全部 prompt__* 能力面工具的清单快照
// （server 名排序）。能力面工具的名字固定为 prompt__<server>__<name>（或无
// server 名前缀时 prompt__<name>），据此从工具名反解与 Description/Schema
// 补全条目。会话侧 schema 参数名从工具 Schema().Properties 提取。
func (r *Registry) MCPPromptCommands() []MCPPromptCommandEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	entries := make([]MCPPromptCommandEntry, 0, len(r.mcpSessions))
	for _, info := range r.mcpSessions {
		if info == nil || info.session == nil || len(info.capToolNames) == 0 {
			continue
		}
		for name := range info.capToolNames {
			if !strings.HasPrefix(name, "prompt__") {
				continue
			}
			t := r.tools[name]
			if t == nil {
				continue
			}
			rest := strings.TrimPrefix(name, "prompt__")
			server := info.serverName
			prompt := rest
			if prefix := server + "__"; prefix != "" && strings.HasPrefix(rest, prefix) {
				prompt = strings.TrimPrefix(rest, prefix)
			}
			var args []string
			if s := t.Schema(); s != nil {
				for k := range s.Properties {
					args = append(args, k)
				}
			}
			sort.Strings(args)
			entries = append(entries, MCPPromptCommandEntry{
				Server:      server,
				Prompt:      prompt,
				Description: t.Description(),
				Arguments:   args,
				ToolName:    name,
			})
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Server != entries[j].Server {
			return entries[i].Server < entries[j].Server
		}
		return entries[i].Prompt < entries[j].Prompt
	})
	return entries
}

// MCPServerToolNames returns the registered tool names (regular + capability)
// belonging to the MCP server identified by serverID. Used by the api layer to
// converge session-level state (deferred activation sets) when a server is
// dynamically removed at runtime. Unknown serverID returns nil.
func (r *Registry) MCPServerToolNames(serverID string) []string {
	serverID = strings.TrimSpace(serverID)
	if serverID == "" || r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, info := range r.mcpSessions {
		if info == nil || info.serverID != serverID {
			continue
		}
		names := make([]string, 0, len(info.toolNames)+len(info.capToolNames))
		for name := range info.toolNames {
			names = append(names, name)
		}
		for name := range info.capToolNames {
			names = append(names, name)
		}
		sort.Strings(names)
		return names
	}
	return nil
}

// RemoveMCPServer disconnects and removes an MCP server by its serverID
// (the spec/path used during registration). All tools belonging to this
// server are also removed from the registry. The session is closed outside
// the registry lock so a slow close cannot block other operations.
func (r *Registry) RemoveMCPServer(serverID string) error {
	serverID = strings.TrimSpace(serverID)
	if serverID == "" {
		return fmt.Errorf("serverID is empty")
	}

	r.mu.Lock()
	idx := -1
	for i, info := range r.mcpSessions {
		if info != nil && info.serverID == serverID {
			idx = i
			break
		}
	}
	if idx == -1 {
		r.mu.Unlock()
		return fmt.Errorf("MCP server %q not found", serverID)
	}
	info := r.mcpSessions[idx]
	for toolName := range info.toolNames {
		delete(r.tools, toolName)
	}
	// 票 11：能力面工具（prompt__*/list_resources 等）一并删除——它们指向
	// 已关闭会话，残留即对模型可见的死调用面。
	for toolName := range info.capToolNames {
		delete(r.tools, toolName)
	}
	r.mcpSessions = append(r.mcpSessions[:idx], r.mcpSessions[idx+1:]...)
	r.mu.Unlock()

	if info.session != nil {
		_ = closeMCPSessionInfo(info)
	}
	return nil
}

// mcpServerTypeFromSpec classifies a server spec the same way the SDK's
// transport layer (mcp.buildSessionTransport) does, so the admin display never
// misrepresents how a server is actually wired.
func mcpServerTypeFromSpec(spec string) string {
	s := strings.TrimSpace(spec)
	if s == "" {
		return "unknown"
	}
	lowered := strings.ToLower(s)
	switch {
	case strings.HasPrefix(lowered, "stdio://"):
		return "stdio"
	case strings.HasPrefix(lowered, "sse://"):
		return "sse"
	}
	// HTTP-family specs carry the transport kind in the scheme hint, e.g.
	// "http+stream://..." → http, "http+sse://..." → sse.
	if u, err := url.Parse(lowered); err == nil && u.Scheme != "" {
		base, hint, hasHint := strings.Cut(u.Scheme, "+")
		if hasHint && (base == "http" || base == "https") {
			if i := strings.IndexByte(hint, '+'); i >= 0 {
				hint = hint[:i]
			}
			switch hint {
			case "sse":
				return "sse"
			case "stream", "streamable", "http", "json":
				return "http"
			default:
				// mcp.go's parseHTTPFamilySpec rejects unknown hints; such a
				// spec cannot become a registered server. Report "unknown"
				// rather than fall through to a misleading classification.
				return "unknown"
			}
		}
	}
	// Plain http(s) URLs (no hint) wire up as SSE in the SDK.
	if strings.HasPrefix(lowered, "http://") || strings.HasPrefix(lowered, "https://") {
		return "sse"
	}
	// Fallback: anything else is treated as a bare stdio command.
	return "stdio"
}

func connectMCPClientWithOptions(ctx context.Context, spec string, opts MCPServerOptions, handler mcpListChangedHandler) (*mcp.ClientSession, error) {
	transport, err := buildMCPTransport(ctx, spec)
	if err != nil {
		return nil, err
	}
	if err := applyMCPTransportOptions(transport, opts); err != nil {
		return nil, err
	}

	var clientOpts *mcp.ClientOptions
	if handler != nil {
		clientOpts = &mcp.ClientOptions{
			ToolListChangedHandler:     toolListChangedHandler(handler),
			PromptListChangedHandler:   promptListChangedHandler(handler),
			ResourceListChangedHandler: resourceListChangedHandler(handler),
		}
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "agentsdk-go", Version: "dev"}, clientOpts)

	dialCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			cancel()
		case <-done:
		}
	}()

	session, err := client.Connect(dialCtx, transport, nil)
	close(done)
	if err != nil {
		cancel()
		return nil, err
	}
	return session, nil
}

func toolListChangedHandler(handler mcpListChangedHandler) func(context.Context, *mcp.ToolListChangedRequest) {
	return func(ctx context.Context, req *mcp.ToolListChangedRequest) {
		if handler == nil || req == nil || req.Session == nil {
			return
		}
		handler(ctx, req.Session)
	}
}

// promptListChangedHandler / resourceListChangedHandler 把 prompts|resources 的
// list_changed 通知归一到同一个刷新入口：通知到达后按 serverID 重列 prompts
// 与 resources 并替换对应工具面。req.Session 缺失时退化为按 serverID 匹配。
func promptListChangedHandler(handler mcpListChangedHandler) func(context.Context, *mcp.PromptListChangedRequest) {
	return func(ctx context.Context, req *mcp.PromptListChangedRequest) {
		if handler == nil || req == nil || req.Session == nil {
			return
		}
		handler(ctx, req.Session)
	}
}

func resourceListChangedHandler(handler mcpListChangedHandler) func(context.Context, *mcp.ResourceListChangedRequest) {
	return func(ctx context.Context, req *mcp.ResourceListChangedRequest) {
		if handler == nil || req == nil || req.Session == nil {
			return
		}
		handler(ctx, req.Session)
	}
}

type mcpSessionInfo struct {
	serverID   string
	serverName string
	sessionID  string
	session    *mcp.ClientSession
	toolNames  map[string]struct{}
	// capToolNames 是能力面工具（prompt__* / list_resources / read_resource）
	// 的名字集合：list_changed 刷新时按它替换，不与常规工具混排。
	capToolNames map[string]struct{}
	opts         MCPServerOptions
	// poolKey 非空表示会话来自进程级会话池，关闭时按引用归还而非直关
	// （测试注入的 stub 等非池化会话保持空串 → 直关语义）。
	poolKey string
	// reconnect 是票 03 的重连记账：会话死亡后 startReconnectLoop 据此重试/
	// 标记 disabled；cfg 非 nil 时覆盖全局配置。
	reconnect *mcpReconnectState
}

// capToolName 计算能力面工具的注册名（server 前缀语义与常规工具一致）。
func (info *mcpSessionInfo) capToolName(base string) string {
	if info.serverName == "" {
		return base
	}
	return fmt.Sprintf("%s__%s", info.serverName, base)
}

// closeMCPSessionInfo 释放一条已登记的 MCP 会话：池化会话走引用计数归还，
// 非池化会话直关。
func closeMCPSessionInfo(info *mcpSessionInfo) error {
	if info == nil || info.session == nil {
		return nil
	}
	if info.poolKey != "" {
		return releaseMCPSession(info.poolKey, info.session)
	}
	return info.session.Close()
}

func (r *Registry) registerMCPSession(serverID, serverName string, session *mcp.ClientSession, wrappers []Tool, names []string, opts MCPServerOptions) error {
	if session == nil {
		return fmt.Errorf("mcp session is nil")
	}
	if len(wrappers) != len(names) {
		return fmt.Errorf("mcp tools mismatch")
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	for _, name := range names {
		if _, exists := r.tools[name]; exists {
			return fmt.Errorf("tool %s already registered", name)
		}
	}
	for _, tool := range wrappers {
		// 票 03：给远程工具挂 registry 反查句柄——重连窗口/终态在 Execute
		// 前快速失败并透出明确文案。
		if rt, ok := tool.(*remoteTool); ok {
			rt.reg = r
			rt.serverID = strings.TrimSpace(serverID)
		}
	}
	for i, tool := range wrappers {
		r.tools[names[i]] = tool
	}
	info := &mcpSessionInfo{
		serverID:   strings.TrimSpace(serverID),
		serverName: strings.TrimSpace(serverName),
		sessionID:  session.ID(),
		session:    session,
		toolNames:  toNameSet(names),
		opts:       cloneMCPServerOptions(opts),
		poolKey:    poolKeyIfPooled(serverID, opts, session),
		reconnect:  &mcpReconnectState{
			// cfg 留 nil：reconnectConfigFor 落到全局 reconnectCfg（测试/宿主
			// 可经 setReconnectConfig 覆盖）。
		},
	}
	r.mcpSessions = append(r.mcpSessions, info)
	// 票 03：注册即挂会话死亡监视——对端被杀/断线时自动按退避重连。
	r.watchRegisteredSessionDeath(info.serverID, info.serverName, session)
	return nil
}

// registerMCPCapabilityTools 按 server 能力协商结果注册 prompts/resources
// 工具面（票11）：
//   - prompts 能力声明且 server 确有 prompts → 每个注册 prompt__<name> 工具
//     （官方语义：MCP prompts 可作为命令消费，此处以工具形态暴露）+ 一只
//     list_prompts 发现工具（仅当存在未注册成独立工具的动态入口需要时；无
//     prompts 时两者皆不注册）。
//   - resources 能力声明且 server 确有资源 → 注册 list_resources /
//     read_resource 两只发现与读取工具（资源 URI 动态，无法逐一预注册）。
//   - 能力未声明时什么都不注册（优雅降级，现状行为不回退）。
//
// 返回新增工具名集合，供 mcpSessionInfo.toolNames 一并跟踪、刷新时替换。
func registerMCPCapabilityTools(session *mcp.ClientSession, serverName string, opts MCPServerOptions) ([]Tool, []string, error) {
	caps := session.InitializeResult().Capabilities
	var (
		wrappers []Tool
		names    []string
	)
	prefix := serverName
	prefixed := func(base string) string {
		if prefix == "" {
			return base
		}
		return fmt.Sprintf("%s__%s", prefix, base)
	}

	if caps.Prompts != nil {
		var prompts []*mcp.Prompt
		for p, iterErr := range session.Prompts(context.Background(), nil) {
			if iterErr != nil {
				return nil, nil, fmt.Errorf("list MCP prompts: %w", iterErr)
			}
			prompts = append(prompts, p)
		}
		for _, p := range prompts {
			if p == nil || strings.TrimSpace(p.Name) == "" {
				continue
			}
			wrappers = append(wrappers, newMCPPromptTool(session, prefixed("prompt__"+p.Name), p))
			names = append(names, prefixed("prompt__"+p.Name))
		}
	}

	if caps.Resources != nil {
		var resources []*mcp.Resource
		for res, iterErr := range session.Resources(context.Background(), nil) {
			if iterErr != nil {
				return nil, nil, fmt.Errorf("list MCP resources: %w", iterErr)
			}
			resources = append(resources, res)
		}
		if len(resources) > 0 {
			wrappers = append(wrappers, newMCPListResourcesTool(session, prefixed("list_resources"), resources))
			names = append(names, prefixed("list_resources"))
			wrappers = append(wrappers, newMCPReadResourceTool(session, prefixed("read_resource"), opts.ToolTimeout))
			names = append(names, prefixed("read_resource"))
		}
		// resource templates（票 04）：声明 resources 能力即注册 templates 面
		//（templates 经延迟加载，无 templates 时 list 返回空清单，不再探测）。
		wrappers = append(wrappers, newMCPListResourceTemplatesTool(session, prefixed("list_resource_templates")))
		names = append(names, prefixed("list_resource_templates"))
		wrappers = append(wrappers, newMCPReadResourceTemplateTool(session, prefixed("read_resource_template"), opts.ToolTimeout))
		names = append(names, prefixed("read_resource_template"))
	}
	return wrappers, names, nil
}

// refreshMCPCapabilityTools 是 list_changed 通知驱动的能力面刷新：按当前
// prompts/resources 清单重建工具面并替换注册表条目。列表为空时移除对应工具
// （增删均生效）。
func (r *Registry) refreshMCPCapabilityTools(ctx context.Context, info *mcpSessionInfo) error {
	if info == nil || info.session == nil {
		return fmt.Errorf("mcp session is nil")
	}
	caps := info.session.InitializeResult().Capabilities
	want := map[string]struct{}{}

	if caps.Prompts != nil {
		for p, iterErr := range info.session.Prompts(ctx, nil) {
			if iterErr != nil {
				return fmt.Errorf("list MCP prompts: %w", iterErr)
			}
			if p == nil || strings.TrimSpace(p.Name) == "" {
				continue
			}
			want[info.capToolName("prompt__"+p.Name)] = struct{}{}
		}
	}
	if caps.Resources != nil {
		var count int
		for _, iterErr := range info.session.Resources(ctx, nil) {
			if iterErr != nil {
				return fmt.Errorf("list MCP resources: %w", iterErr)
			}
			count++
		}
		if count > 0 {
			want[info.capToolName("list_resources")] = struct{}{}
			want[info.capToolName("read_resource")] = struct{}{}
		}
		// resource templates（票 04）：resources 能力声明即注册 templates 面。
		want[info.capToolName("list_resource_templates")] = struct{}{}
		want[info.capToolName("read_resource_template")] = struct{}{}
	}

	// 旧能力面工具：本次清单中已消失的先删除。
	stale := map[string]struct{}{}
	for name := range info.capToolNames {
		if _, ok := want[name]; !ok {
			stale[name] = struct{}{}
		}
	}

	// 新能力面工具：逐个构建 wrapper。
	built := map[string]Tool{}
	if caps.Prompts != nil {
		for p, iterErr := range info.session.Prompts(ctx, nil) {
			if iterErr != nil {
				return fmt.Errorf("list MCP prompts: %w", iterErr)
			}
			if p == nil || strings.TrimSpace(p.Name) == "" {
				continue
			}
			name := info.capToolName("prompt__" + p.Name)
			if _, ok := stale[name]; ok {
				continue
			}
			built[name] = newMCPPromptTool(info.session, name, p)
		}
	}
	if caps.Resources != nil {
		var count int
		for _, iterErr := range info.session.Resources(ctx, nil) {
			if iterErr != nil {
				return fmt.Errorf("list MCP resources: %w", iterErr)
			}
			count++
		}
		if count > 0 {
			name := info.capToolName("list_resources")
			if _, ok := stale[name]; !ok {
				built[name] = newMCPListResourcesTool(info.session, name, nil)
			}
			name = info.capToolName("read_resource")
			if _, ok := stale[name]; !ok {
				built[name] = newMCPReadResourceTool(info.session, name, info.opts.ToolTimeout)
			}
		}
		name := info.capToolName("list_resource_templates")
		if _, ok := stale[name]; !ok {
			built[name] = newMCPListResourceTemplatesTool(info.session, name)
		}
		name = info.capToolName("read_resource_template")
		if _, ok := stale[name]; !ok {
			built[name] = newMCPReadResourceTemplateTool(info.session, name, info.opts.ToolTimeout)
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	for name := range stale {
		delete(r.tools, name)
	}
	for name, tool := range built {
		if _, exists := r.tools[name]; exists {
			// 常规工具重名（如 server 恰有同名工具）：跳过能力工具，避免冲突。
			continue
		}
		r.tools[name] = tool
	}
	info.capToolNames = want
	return nil
}

func buildRemoteToolWrappers(session *mcp.ClientSession, serverName string, tools []*mcp.Tool, opts MCPServerOptions) ([]Tool, []string, error) {
	wrappers := make([]Tool, 0, len(tools))
	names := make([]string, 0, len(tools))
	seen := map[string]struct{}{}
	filter := newMCPToolFilter(opts.EnabledTools, opts.DisabledTools)
	for _, desc := range tools {
		if desc == nil || strings.TrimSpace(desc.Name) == "" {
			return nil, nil, fmt.Errorf("encountered MCP tool with empty name")
		}
		toolName := desc.Name
		if serverName != "" {
			toolName = fmt.Sprintf("%s__%s", serverName, desc.Name)
		}
		if !filter.allows(desc.Name, toolName) {
			continue
		}
		if _, ok := seen[toolName]; ok {
			return nil, nil, fmt.Errorf("tool %s already registered", toolName)
		}
		seen[toolName] = struct{}{}
		schema, err := convertMCPSchema(desc.InputSchema)
		if err != nil {
			return nil, nil, fmt.Errorf("parse schema for %s: %w", desc.Name, err)
		}
		wrappers = append(wrappers, &remoteTool{
			name:        toolName,
			remoteName:  desc.Name,
			description: desc.Description,
			schema:      schema,
			session:     session,
			timeout:     opts.ToolTimeout,
			deferred:    opts.Deferred,
			readOnly:    opts.TrustReadOnlyHint && toolAnnotationsReadOnly(desc.Annotations),
		})
		names = append(names, toolName)
	}
	if len(wrappers) == 0 {
		return nil, nil, fmt.Errorf("MCP server returned no tools after applying filters")
	}
	return wrappers, names, nil
}

func (r *Registry) mcpToolsChangedHandler(serverID string) mcpListChangedHandler {
	if r == nil {
		return nil
	}
	serverID = strings.TrimSpace(serverID)
	return func(ctx context.Context, session *mcp.ClientSession) {
		sessionID := ""
		if session != nil {
			sessionID = session.ID()
		}
		go func() {
			refreshCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := r.refreshMCPTools(refreshCtx, serverID, sessionID); err != nil {
				log.Printf("tool registry: refresh MCP tools: %v", err)
			}
		}()
	}
}

func (r *Registry) refreshMCPTools(ctx context.Context, serverID, sessionID string) error {
	if r == nil {
		return fmt.Errorf("registry is nil")
	}
	serverID = strings.TrimSpace(serverID)
	sessionID = strings.TrimSpace(sessionID)

	var (
		serverName string
		session    *mcp.ClientSession
		opts       MCPServerOptions
	)
	r.mu.RLock()
	for _, info := range r.mcpSessions {
		if info == nil {
			continue
		}
		if sessionID != "" && info.sessionID == sessionID {
			serverName = info.serverName
			session = info.session
			opts = cloneMCPServerOptions(info.opts)
			break
		}
		if session == nil && serverID != "" && info.serverID == serverID {
			serverName = info.serverName
			session = info.session
			opts = cloneMCPServerOptions(info.opts)
		}
	}
	r.mu.RUnlock()
	if session == nil {
		return fmt.Errorf("mcp session not found")
	}

	listCtx, cancel := context.WithTimeout(nonNilContext(ctx), 10*time.Second)
	defer cancel()

	var tools []*mcp.Tool
	for tool, iterErr := range session.Tools(listCtx, nil) {
		if iterErr != nil {
			return fmt.Errorf("list MCP tools: %w", iterErr)
		}
		tools = append(tools, tool)
	}
	if len(tools) == 0 {
		return fmt.Errorf("MCP server returned no tools")
	}

	wrappers, names, err := buildRemoteToolWrappers(session, serverName, tools, opts)
	if err != nil {
		return err
	}

	r.mu.Lock()

	info := r.findMCPSessionLocked(serverID, sessionID)
	if info == nil {
		r.mu.Unlock()
		return fmt.Errorf("mcp session not tracked")
	}
	for _, name := range names {
		if _, exists := r.tools[name]; exists {
			if info.toolNames == nil {
				r.mu.Unlock()
				return fmt.Errorf("tool %s already registered", name)
			}
			if _, ok := info.toolNames[name]; !ok {
				r.mu.Unlock()
				return fmt.Errorf("tool %s already registered", name)
			}
		}
	}
	for name := range info.toolNames {
		delete(r.tools, name)
	}
	for i, tool := range wrappers {
		r.tools[names[i]] = tool
	}
	info.toolNames = toNameSet(names)
	if info.sessionID == "" {
		info.sessionID = session.ID()
	}
	if info.serverID == "" {
		info.serverID = serverID
	}
	if info.serverName == "" {
		info.serverName = serverName
	}
	r.mu.Unlock()

	// 能力面（prompts/resources）随同一次通知刷新：tools/list_changed 常与
	// prompts|resources 变更伴发，且 prompts 的 list_changed 也归一到本入口。
	// 刷新失败仅告警——能力面是增量增强，不应让常规工具刷新报错。
	if err := r.refreshMCPCapabilityTools(ctx, info); err != nil {
		log.Printf("tool registry: refresh MCP capability tools (server=%s): %v", serverID, err)
	}
	return nil
}

func (r *Registry) findMCPSessionLocked(serverID, sessionID string) *mcpSessionInfo {
	serverID = strings.TrimSpace(serverID)
	sessionID = strings.TrimSpace(sessionID)
	for _, info := range r.mcpSessions {
		if info == nil {
			continue
		}
		if sessionID != "" && info.sessionID == sessionID {
			return info
		}
		if info.sessionID == "" && info.session != nil && sessionID != "" && info.session.ID() == sessionID {
			return info
		}
		if serverID != "" && info.serverID == serverID {
			return info
		}
	}
	return nil
}

func toNameSet(names []string) map[string]struct{} {
	if len(names) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(names))
	for _, name := range names {
		if strings.TrimSpace(name) == "" {
			continue
		}
		out[name] = struct{}{}
	}
	return out
}

type mcpToolFilter struct {
	enabled  map[string]struct{}
	disabled map[string]struct{}
}

func newMCPToolFilter(enabled, disabled []string) mcpToolFilter {
	return mcpToolFilter{
		enabled:  normalizeMCPToolNameSet(enabled),
		disabled: normalizeMCPToolNameSet(disabled),
	}
}

func normalizeMCPToolNameSet(names []string) map[string]struct{} {
	if len(names) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(names))
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		out[name] = struct{}{}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (f mcpToolFilter) allows(remoteName, localName string) bool {
	if len(f.enabled) > 0 && !f.matches(f.enabled, remoteName, localName) {
		return false
	}
	if len(f.disabled) > 0 && f.matches(f.disabled, remoteName, localName) {
		return false
	}
	return true
}

func (f mcpToolFilter) matches(set map[string]struct{}, names ...string) bool {
	if len(set) == 0 {
		return false
	}
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if _, ok := set[name]; ok {
			return true
		}
		// 票 16 #42：官方 enabled/disabled 面支持 `mcp__server`（或裸 server
		// 名）前缀语义——条目命中工具名的 server 段即整 server 匹配，禁用
		// 整 server 无须逐工具列名。精确匹配优先级不变（先查精确再查前缀）。
		for entry := range set {
			if entry == "" || entry == name {
				continue
			}
			if isMCPServerPrefixEntry(entry, name) {
				return true
			}
		}
	}
	return false
}

// isMCPServerPrefixEntry 判定过滤器条目 entry 是否是工具名 name 的 server 级
// 前缀：支持 `mcp__server` 与裸 `server` 两种写法（官方 `mcp__server__*` 通配
// 的等价形态——工具名本身即 `server__tool` / `mcp__server__tool`）。
func isMCPServerPrefixEntry(entry, name string) bool {
	entry = strings.TrimSuffix(entry, "__*")
	if entry == "" || entry == name {
		return false
	}
	if strings.HasPrefix(name, "mcp__") {
		// 全局登记形态 `mcp__server__tool`：条目同样带 `mcp__` 前缀时原样
		// 比对；条目裸写时补齐前缀差再比对。
		if strings.HasPrefix(entry, "mcp__") {
			return strings.HasPrefix(name, entry+"__")
		}
		return strings.HasPrefix(name, "mcp__"+entry+"__")
	}
	// 本地 `server__tool` 形态：条目裸写（srv）或带 mcp__ 前缀（mcp__srv）
	// 均剥齐后按 server 段比对。
	return strings.HasPrefix(name, strings.TrimPrefix(entry, "mcp__")+"__")
}

func cloneMCPServerOptions(src MCPServerOptions) MCPServerOptions {
	out := src
	out.Headers = cloneStringMap(src.Headers)
	out.Env = cloneStringMap(src.Env)
	out.EnabledTools = append([]string(nil), src.EnabledTools...)
	out.DisabledTools = append([]string(nil), src.DisabledTools...)
	return out
}

func cloneStringMap(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]string, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func applyMCPTransportOptions(transport mcp.Transport, opts MCPServerOptions) error {
	if transport == nil {
		return errors.New("mcp transport is nil")
	}
	if len(opts.Headers) == 0 && len(opts.Env) == 0 {
		return nil
	}

	switch impl := transport.(type) {
	case *mcp.CommandTransport:
		// 票 25 / GAP #71：stdio 传输没有 HTTP 层，headers 无处注入——静默
		// 忽略会让用户误以为鉴权已生效，改为显式报错提示迁移到 SSE/HTTP。
		if len(opts.Headers) > 0 {
			return errors.New("mcp stdio transport does not support headers; use SSE/HTTP transport for header injection")
		}
		if len(opts.Env) == 0 {
			return nil
		}
		if impl == nil || impl.Command == nil {
			return errors.New("mcp stdio transport missing command")
		}
		impl.Command.Env = mergeEnv(impl.Command.Env, opts.Env)
	case *mcp.SSEClientTransport:
		if len(opts.Headers) == 0 {
			return nil
		}
		impl.HTTPClient = withInjectedHeaders(impl.HTTPClient, opts.Headers)
	case *mcp.StreamableClientTransport:
		if len(opts.Headers) == 0 {
			return nil
		}
		impl.HTTPClient = withInjectedHeaders(impl.HTTPClient, opts.Headers)
	}
	return nil
}

func withInjectedHeaders(client *http.Client, headers map[string]string) *http.Client {
	if len(headers) == 0 {
		return client
	}
	if client == nil {
		client = &http.Client{}
	}

	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	client.Transport = &headerRoundTripper{
		base:    base,
		headers: normalizeHeaders(headers),
	}
	return client
}

func normalizeHeaders(headers map[string]string) http.Header {
	if len(headers) == 0 {
		return nil
	}
	keys := make([]string, 0, len(headers))
	for k := range headers {
		if strings.TrimSpace(k) == "" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)

	out := make(http.Header, len(keys))
	for _, raw := range keys {
		key := http.CanonicalHeaderKey(strings.TrimSpace(raw))
		out.Set(key, strings.TrimSpace(headers[raw]))
	}
	return out
}

type headerRoundTripper struct {
	base    http.RoundTripper
	headers http.Header
}

func (h *headerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	base := h.base
	if base == nil {
		base = http.DefaultTransport
	}
	if req == nil {
		return nil, errors.New("request is nil")
	}
	if len(h.headers) == 0 {
		return base.RoundTrip(req)
	}

	clone := req.Clone(req.Context())
	clone.Header = clone.Header.Clone()
	for k, vals := range h.headers {
		clone.Header.Del(k)
		for _, v := range vals {
			if strings.TrimSpace(v) == "" {
				continue
			}
			clone.Header.Add(k, v)
		}
	}
	return base.RoundTrip(clone)
}

func mergeEnv(base []string, extra map[string]string) []string {
	if len(extra) == 0 {
		return base
	}
	if base == nil {
		base = os.Environ()
	}

	keys := make([]string, 0, len(extra))
	trimmed := make(map[string]string, len(extra))
	for k, v := range extra {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		trimmed[key] = v
		keys = append(keys, key)
	}
	sort.Strings(keys)

	out := make([]string, 0, len(base)+len(keys))
	seen := map[string]struct{}{}
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if !ok || k == "" {
			continue
		}
		if _, ok := trimmed[k]; ok {
			continue
		}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, entry)
	}
	for _, key := range keys {
		out = append(out, fmt.Sprintf("%s=%s", key, trimmed[key]))
	}
	return out
}

func convertMCPSchema(raw any) (*JSONSchema, error) {
	if raw == nil {
		return nil, nil
	}
	var (
		data []byte
		err  error
	)
	switch v := raw.(type) {
	case json.RawMessage:
		if len(v) == 0 {
			return nil, nil
		}
		data = v
	case []byte:
		if len(v) == 0 {
			return nil, nil
		}
		data = v
	default:
		data, err = json.Marshal(raw)
		if err != nil {
			return nil, err
		}
	}
	var schema JSONSchema
	unmarshalErr := json.Unmarshal(data, &schema)
	if unmarshalErr == nil && schema.Type != "" {
		logUnknownSchemaKeys(data)
		return &schema, nil
	}
	var generic map[string]interface{}
	if err := json.Unmarshal(data, &generic); err != nil {
		return nil, err
	}
	// 只搬运本仓库 JSONSchema 子集认识的键；未识别键（anyOf/$ref 等）静默
	// 丢弃会造成 LLM 端能力契约与校验端不一致，记日志留痕（GA-S4-01）。
	// additionalProperties 自票 16 #44 起进校验子集，不再属于丢弃键。
	for _, k := range []string{"type", "properties", "required", "additionalProperties"} {
		delete(generic, k)
	}
	for k := range generic {
		log.Printf("tool registry: convertMCPSchema dropped unrecognized schema key %q", k)
	}
	if t, ok := generic["type"].(string); ok {
		schema.Type = t
	}
	if props, ok := generic["properties"].(map[string]interface{}); ok {
		schema.Properties = props
	}
	if req, ok := generic["required"].([]interface{}); ok {
		for _, value := range req {
			if name, ok := value.(string); ok {
				schema.Required = append(schema.Required, name)
			}
		}
	}
	if ap, ok := generic["additionalProperties"].(bool); ok {
		schema.AdditionalProperties = &ap
	}
	return &schema, nil
}

// logUnknownSchemaKeys 检查 schema 原文是否携带本仓库 JSONSchema 子集不认识
// 的顶层键，有则记日志（GA-S4-01）。与 convertMCPSchema 的 generic 分支共用
// 同一套「未识别键丢弃」留痕，保证 early-return 路径同样可见。
func logUnknownSchemaKeys(data []byte) {
	var generic map[string]interface{}
	if err := json.Unmarshal(data, &generic); err != nil {
		return
	}
	for _, k := range []string{"type", "properties", "required"} {
		delete(generic, k)
	}
	for k := range generic {
		log.Printf("tool registry: convertMCPSchema dropped unrecognized schema key %q", k)
	}
}

func nonNilContext(ctx context.Context) context.Context {
	if ctx != nil {
		return ctx
	}
	return context.Background()
}

type remoteTool struct {
	name        string
	remoteName  string
	description string
	schema      *JSONSchema
	session     *mcp.ClientSession
	timeout     time.Duration
	// deferred 来自所属 server 的 MCPServerOptions.Deferred（票11）：true 时
	// 工具经 ToolSearch 按需暴露，不进下发 tools 数组。
	deferred bool
	// readOnly 来自 server 自报的 ToolAnnotations.ReadOnlyHint（票 04）；
	// 票 11 起默认不信任（见 MCPServerOptions.TrustReadOnlyHint），仅宿主
	// 显式信任的 server 才透传自报值。
	readOnly bool
	// reg/serverID 是票 03 重连面：会话死亡进入重连窗口期间，工具调用在
	// 触达远端前返回明确的 "server reconnecting" 文案（而非底层 io.EOF 级
	// 噪音错误）；disabled 后给出终态指引。
	reg      *Registry
	serverID string
}

func (r *remoteTool) Name() string        { return r.name }
func (r *remoteTool) Description() string { return r.description }
func (r *remoteTool) Schema() *JSONSchema { return r.schema }

// Metadata 实现 MetadataProvider（票 04）：IsReadOnly 透传 server 自报的
// readOnlyHint；destructiveHint/openWorldHint 等其余注解不消费（见票面报告
// 落表），IsConcurrencySafe 沿默认 false 不放宽并发调度。
func (r *remoteTool) Metadata() Metadata { return Metadata{IsReadOnly: r.readOnly} }

// toolAnnotationsReadOnly 提取 ToolAnnotations 的只读提示（nil 安全）。
func toolAnnotationsReadOnly(ann *mcp.ToolAnnotations) bool {
	return ann != nil && ann.ReadOnlyHint
}

// ShouldDefer 实现 DeferrableProvider：deferred 标记的 MCP 工具不进下发
// tools 数组（执行仍走注册表，激活定义经会话消息流注入——KV cache 契约）。
func (r *remoteTool) ShouldDefer() bool { return r.deferred }

func (r *remoteTool) Execute(ctx context.Context, params map[string]interface{}) (*ToolResult, error) {
	if r.session == nil {
		return nil, fmt.Errorf("mcp session is nil")
	}
	// 票 03：会话死亡重连窗口内的调用快速失败并透出明确文案，避免底层连接
	// 错误噪音；disabled 终态给出恢复指引。registry/serverID 缺省（构造于
	// 旧测试路径）时保持旧行为。
	if r.reg != nil && r.reg.mcpReconnectPending(r.serverID) {
		return nil, reconnectingToolCallError(r.name, 0, 0)
	}
	if r.reg != nil && r.reg.IsMCPServerDisabled(r.serverID) {
		return nil, fmt.Errorf("mcp tool %s unavailable: %w; re-register the server to recover", r.name, ErrMCPServerDisabled)
	}
	if params == nil {
		params = map[string]interface{}{}
	}
	callCtx := nonNilContext(ctx)
	if r.timeout > 0 {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(callCtx, r.timeout)
		defer cancel()
	}
	remoteName := r.remoteName
	if remoteName == "" {
		remoteName = r.name
	}
	res, err := r.session.CallTool(callCtx, &mcp.CallToolParams{
		Name:      remoteName,
		Arguments: params,
	})
	if err != nil {
		if r.timeout > 0 && errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("mcp tool %s timeout after %s: %w", remoteName, r.timeout, err)
		}
		return nil, err
	}
	if res == nil {
		return nil, fmt.Errorf("MCP call returned nil result")
	}
	output := firstTextContent(res.Content)
	if output == "" {
		if payload, err := json.Marshal(res.Content); err == nil {
			output = string(payload)
		}
	}
	// 票 13 GA-S3-02：isError=true 是 MCP 的业务失败语义（非 transport 错误），
	// 包装成 Success:true 会让模型把失败当成功继续推进。修后透传失败语义，
	// 错误文本仍留在 Output 供模型诊断。
	if res.IsError {
		err := fmt.Errorf("mcp tool %s returned an error result: %s", remoteName, output)
		return &ToolResult{
			Success: false,
			Output:  output,
			Error:   err,
			Data:    res.Content,
		}, nil
	}
	return &ToolResult{
		Success: true,
		Output:  output,
		Data:    res.Content,
	}, nil
}

// firstTextContent 提取响应中全部 text 段。票 25 / GAP #71：多段 Content
// （分片长输出）必须拼接全部段（换行连接），只取首段会静默丢数据；非文本
// 段跳过且不产空行。
func firstTextContent(content []mcp.Content) string {
	var parts []string
	for _, part := range content {
		if txt, ok := part.(*mcp.TextContent); ok {
			parts = append(parts, txt.Text)
		}
	}
	return strings.Join(parts, "\n")
}
