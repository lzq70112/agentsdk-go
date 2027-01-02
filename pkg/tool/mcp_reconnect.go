package tool

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/mcp"
)

// 票 03（MCP 健壮性三缺）断线自动重连：池化会话死亡（对端进程被杀/网络断开）
// 后按指数退避自动重连，成功后重新初始化握手并刷新工具清单；重连期间工具
// 调用返回明确的 "server reconnecting" 错误；连续 MaxAttempts 次失败后标记
// server disabled 并告警（不无限重试，防重连风暴）。
//
// 默认启用（对齐官方 Claude Code 行为）；宿主可经 ReconnectConfig 显式关闭。

// ReconnectConfig 控制单个 MCP server 的断线重连行为。
type ReconnectConfig struct {
	// Enabled 缺省 true；显式 false 时会话死亡不做任何重连（回到旧行为）。
	Enabled bool
	// MaxAttempts 是一次死亡事件的总重连尝试上限，耗尽后 server 标记 disabled。
	MaxAttempts int
	// InitialBackoff 是首次重连前的等待时长，之后按 2^n 指数增长。
	InitialBackoff time.Duration
	// MaxBackoff 封顶单次等待时长。
	MaxBackoff time.Duration
}

// defaultReconnectMaxAttempts 是默认重连尝试上限（票面「如 5 次」）；文案
// 展示层对未配置（<=0）的归一基准也用它。
const defaultReconnectMaxAttempts = 5

// defaultReconnectConfig 返回默认重连配置：默认启用，5 次尝试（票面「上限
// 次数可配，如 5 次」），500ms 起步指数退避、30s 封顶。
func defaultReconnectConfig() *ReconnectConfig {
	return &ReconnectConfig{
		Enabled:        true,
		MaxAttempts:    defaultReconnectMaxAttempts,
		InitialBackoff: 500 * time.Millisecond,
		MaxBackoff:     30 * time.Second,
	}
}

// backoffDelay 计算第 attempt 次（0 起）重连前的等待时长；disabled 或超过
// MaxAttempts 时 ok=false（不再尝试）。
func backoffDelay(cfg *ReconnectConfig, attempt int) (time.Duration, bool) {
	if cfg == nil || !cfg.Enabled {
		return 0, false
	}
	if cfg.MaxAttempts <= 0 || attempt >= cfg.MaxAttempts {
		return 0, false
	}
	initial := cfg.InitialBackoff
	if initial <= 0 {
		initial = 500 * time.Millisecond
	}
	maxBackoff := cfg.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = 30 * time.Second
	}
	d := initial
	if attempt < 62 {
		d = time.Duration(float64(initial) * math.Pow(2, float64(attempt)))
	}
	if d > maxBackoff {
		d = maxBackoff
	}
	return d, true
}

// ErrMCPServerDisabled 是重连预算耗尽后 server 的终态错误：后续工具调用按
// server 已下线处理，不再触发重连（恢复由宿主重新 RegisterMCPServer 承担）。
var ErrMCPServerDisabled = errors.New("mcp server disabled after reconnect attempts exhausted")

// reconnectingToolCallError 构造重连期间工具调用的错误文案（票面要求明确
// 透出 "server reconnecting" 与 server 名、进度）。maxAttempts<=0（未显式
// 配置 = 用默认值）在文案展示层归一为默认 5，避免出现 "(attempt 1/0)"。
func reconnectingToolCallError(serverName string, attempt, maxAttempts int) error {
	if maxAttempts <= 0 {
		maxAttempts = defaultReconnectMaxAttempts
	}
	return fmt.Errorf("mcp server %s is reconnecting (attempt %d/%d); retry the tool call shortly",
		serverName, attempt+1, maxAttempts)
}

// mcpReconnectState 是单个 serverID 的重连记账。
type mcpReconnectState struct {
	mu       sync.Mutex
	restarts int // 已完成的重连次数
	disabled bool
	// pending 标记「会话已死、重连进行中」窗口：死亡事件触发时置位，重连
	// 成功或标记 disabled 后清除。remoteTool.Execute 据此透出明确的
	// "server reconnecting" 文案（池化/非池化会话统一走此标志，不再依赖
	// 池状态近似判断）。
	pending bool
	// cfg 非 nil 时覆盖全局 reconnectCfg（per-server 配置面，预留）。
	cfg *ReconnectConfig
}

// startReconnectLoop 驱动一次重连：按退避节奏调用 reconnectMCPServer 直到
// 成功或预算耗尽。registry 锁不得在此路径上被长持（连接建立可能秒级阻塞）。
func (r *Registry) startReconnectLoop(serverID, serverName string) {
	cfg := r.reconnectConfigFor(serverID)
	if cfg == nil || !cfg.Enabled {
		return
	}
	go func() {
		for attempt := 0; ; attempt++ {
			delay, ok := backoffDelay(cfg, attempt)
			if !ok {
				// 预算耗尽：标记 disabled 并告警（ToolEvent 通知经 host 侧
				// 日志/事件面透出，registry 无 ctx sink，此处 log 即事件）。
				r.markMCPServerDisabled(serverID, serverName)
				return
			}
			select {
			case <-time.After(delay):
			case <-r.closeCh:
				return
			}
			if err := r.reconnectMCPServer(serverID); err == nil {
				return
			} else {
				log.Printf("tool registry: reconnect MCP server %s (%s) attempt %d failed: %v",
					serverName, serverID, attempt+1, err)
			}
		}
	}()
}

// reconnectMCPServer 用既有注册配置重建该 server 的会话并刷新工具面。成功
// 返回 nil；server 未注册/已被移除时返回错误（不做任何事）。
func (r *Registry) reconnectMCPServer(serverID string) error {
	serverID = strings.TrimSpace(serverID)
	if serverID == "" {
		return fmt.Errorf("reconnect: serverID is empty")
	}
	r.mu.Lock()
	var info *mcpSessionInfo
	for _, it := range r.mcpSessions {
		if it != nil && it.serverID == serverID {
			info = it
			break
		}
	}
	if info == nil {
		r.mu.Unlock()
		return fmt.Errorf("reconnect: mcp server %q not found", serverID)
	}
	if st := info.reconnect; st != nil {
		st.mu.Lock()
		if st.disabled {
			st.mu.Unlock()
			r.mu.Unlock()
			return ErrMCPServerDisabled
		}
		st.mu.Unlock()
	}
	opts := cloneMCPServerOptions(info.opts)
	name := info.serverName
	r.mu.Unlock()

	// 票 15 #40：建连 ctx 从 closeCh 派生——Close 时取消在途 dial（旧版用
	// context.Background()，Close 后在途 dial 仍要挂满一个超时周期）。
	dialCtx, dialCancel := r.contextWithClose(context.Background())
	defer dialCancel()
	session, err := newMCPClientWithOptions(nonNilContext(dialCtx), serverID, opts, r.mcpToolsChangedHandler(serverID))
	if err != nil {
		return fmt.Errorf("reconnect %s: %w", serverID, err)
	}
	if session == nil {
		return fmt.Errorf("reconnect %s: session is nil", serverID)
	}

	listCtx, cancel := context.WithTimeout(nonNilContext(dialCtx), 10*time.Second)
	defer cancel()
	var tools []*mcp.Tool
	for t, iterErr := range session.Tools(listCtx, nil) {
		if iterErr != nil {
			_ = releaseMCPSession(poolKeyIfPooled(serverID, opts, session), session)
			return fmt.Errorf("reconnect %s: list tools: %w", serverID, iterErr)
		}
		tools = append(tools, t)
	}
	if len(tools) == 0 {
		_ = releaseMCPSession(poolKeyIfPooled(serverID, opts, session), session)
		return fmt.Errorf("reconnect %s: mcp server returned no tools", serverID)
	}
	wrappers, names, err := buildRemoteToolWrappers(session, name, tools, opts)
	if err != nil {
		_ = releaseMCPSession(poolKeyIfPooled(serverID, opts, session), session)
		return fmt.Errorf("reconnect %s: %w", serverID, err)
	}

	r.mu.Lock()
	cur := r.findMCPSessionLocked(serverID, "")
	if cur == nil || cur.session != info.session {
		// 期间被 RemoveMCPServer 或别的 goroutine 重建：丢弃多余连接。
		r.mu.Unlock()
		_ = releaseMCPSession(poolKeyIfPooled(serverID, opts, session), session)
		return nil
	}
	_ = closeMCPSessionInfo(cur)
	cur.session = session
	cur.sessionID = session.ID()
	cur.poolKey = poolKeyIfPooled(serverID, opts, session)
	for toolName := range cur.toolNames {
		delete(r.tools, toolName)
	}
	cur.toolNames = map[string]struct{}{}
	for i, n := range names {
		r.tools[n] = wrappers[i]
		cur.toolNames[n] = struct{}{}
	}
	for n := range cur.capToolNames {
		delete(r.tools, n)
	}
	cur.capToolNames = map[string]struct{}{}
	if st := cur.reconnect; st != nil {
		st.mu.Lock()
		st.restarts++
		st.disabled = false
		st.mu.Unlock()
	}
	r.mu.Unlock()

	// 能力面重挂（失败仅告警，与注册路径同语义）。
	if err := r.registerMCPCapabilityToolsFor(serverID, name, session, opts); err != nil {
		log.Printf("tool registry: reconnect MCP capability tools (server=%s): %v", serverID, err)
	}
	r.mu.Lock()
	if cur := r.findMCPSessionLocked(serverID, ""); cur != nil && cur.reconnect != nil {
		cur.reconnect.mu.Lock()
		cur.reconnect.pending = false
		cur.reconnect.mu.Unlock()
	}
	r.mu.Unlock()
	return nil
}

// contextWithClose 派生一个在 Registry.Close 时取消的 ctx（票 15 #40）：
// Close 已发生时立即取消，否则挂子 ctx 于 closeCh。
func (r *Registry) contextWithClose(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	r.mu.RLock()
	closed := r.closeCh == nil
	r.mu.RUnlock()
	if closed {
		cancel()
		return ctx, cancel
	}
	go func() {
		select {
		case <-r.closeCh:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

// markMCPServerDisabled 记账终态并告警。
func (r *Registry) markMCPServerDisabled(serverID, serverName string) {
	r.mu.Lock()
	if info := r.findMCPSessionLocked(serverID, ""); info != nil && info.reconnect != nil {
		info.reconnect.mu.Lock()
		info.reconnect.disabled = true
		// pending 一并清除：disabled 是终态，Execute 先查 pending 后查
		// disabled，残留 pending 会让终态 server 永远报 "reconnecting"。
		info.reconnect.pending = false
		info.reconnect.mu.Unlock()
	}
	r.mu.Unlock()
	log.Printf("tool registry: mcp server %s (%s) disabled after reconnect attempts exhausted", serverName, serverID)
}

// setReconnectConfig 覆盖全局重连配置（宿主/测试注入）；nil = 用默认。
func (r *Registry) setReconnectConfig(cfg *ReconnectConfig) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reconnectCfg = cfg
}

// reconnectConfigFor 返回该 server 生效的重连配置：server 级覆盖 > 全局。
func (r *Registry) reconnectConfigFor(serverID string) *ReconnectConfig {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if info := r.findMCPSessionLocked(serverID, ""); info != nil && info.reconnect != nil && info.reconnect.cfg != nil {
		return info.reconnect.cfg
	}
	return r.reconnectCfg
}

// ReconnectState 返回该会话的重连记账（票04 测试/诊断面：api 层 disabled
// 重建路径与测试需要在无真实断线时检查/注入终态）；无记账返回 nil。
func (info *mcpSessionInfo) ReconnectState() *mcpReconnectState {
	if info == nil {
		return nil
	}
	return info.reconnect
}

// MarkDisabledForTest 直接置 disabled 终态（测试专用，语义等同
// markMCPServerDisabled 的记账部分，不发告警日志）。
func (st *mcpReconnectState) MarkDisabledForTest() {
	st.mu.Lock()
	st.disabled = true
	st.pending = false
	st.mu.Unlock()
}

// IsMCPServerDisabled 报告 server 是否已因重连预算耗尽被标记 disabled。
func (r *Registry) IsMCPServerDisabled(serverID string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	info := r.findMCPSessionLocked(strings.TrimSpace(serverID), "")
	if info == nil || info.reconnect == nil {
		return false
	}
	info.reconnect.mu.Lock()
	defer info.reconnect.mu.Unlock()
	return info.reconnect.disabled
}

// FindMCPServerInfo 返回 serverID 对应会话的快照（管理/测试面）；未注册返回 nil。
func (r *Registry) FindMCPServerInfo(serverID string) *mcpSessionInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()
	info := r.findMCPSessionLocked(strings.TrimSpace(serverID), "")
	if info == nil {
		return nil
	}
	cp := *info
	return &cp
}

// watchRegisteredSessionDeath 监视已注册会话的意外终结：死亡后触发重连循环
// （池驱逐由 watchPooledSession 负责，这里补 registry 侧的恢复动作）。测试
// 注入的 stub 会话同样走本路径（Wait 在连接关闭时返回）。
func (r *Registry) watchRegisteredSessionDeath(serverID, serverName string, session *mcp.ClientSession) {
	go func() {
		_ = session.Wait()
		// 会话已死：只有在 registry 里仍是这条会话时才触发（否则已被移除/重建）。
		r.mu.RLock()
		info := r.findMCPSessionLocked(serverID, "")
		ours := info != nil && info.session == session
		if ours && info.reconnect != nil {
			info.reconnect.mu.Lock()
			info.reconnect.pending = true
			info.reconnect.mu.Unlock()
		}
		r.mu.RUnlock()
		if ours {
			r.startReconnectLoop(serverID, serverName)
		}
	}()
}

// mcpReconnectPending 报告该 server 当前是否处于「会话已死、重连进行中」的
// 窗口（pending 标志驱动，池化/非池化会话统一）。
func (r *Registry) mcpReconnectPending(serverID string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	info := r.findMCPSessionLocked(strings.TrimSpace(serverID), "")
	if info == nil || info.reconnect == nil {
		return false
	}
	info.reconnect.mu.Lock()
	defer info.reconnect.mu.Unlock()
	return info.reconnect.pending
}
