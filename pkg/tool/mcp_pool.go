package tool

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/lzq70112/agentsdk-go/pkg/mcp"
)

// mcpSessionPool 是进程级 MCP 客户端会话池：同一 (spec, options) 签名的底层
// 连接全进程只建一次，主 Runtime 与每次 spawn 的子 Runtime 共享同一条会话，
// 引用计数归零才真正断连。
//
// 背景：此前每个 Runtime 各自连接全部 MCP server——子代理每 spawn 一次就把
// settings/技能/MCP 握手整套重付一遍（stdio 型 npx 冷启动秒级，HTTP 型也有
// 握手成本），密集派发时线性放大。池化后主 Runtime 的常驻连接是天然锚点
// （refcnt 恒 ≥1），子 spawn 短暂 +1 归还，acquire 永远命中，连接成本 ≈ 0。
//
// 并发语义：mcp.ClientSession 支持多 goroutine 并发 CallTool（内部请求串行化
// + 响应按 request id 配对），多个 Registry 的工具 wrapper 共享同一条会话是
// 安全的。tools/list_changed 通知只送达首个建立连接的 Registry（handler 在
// connect 时绑定），复用方的工具清单为注册时的快照——子 Runtime 生命周期短，
// 可接受；工具清单刷新仍由常驻的主 Runtime 承担。
type mcpSessionPool struct {
	mu      sync.Mutex
	entries map[string]*pooledMCPEntry
}

type pooledMCPEntry struct {
	session *mcp.ClientSession
	refcnt  int
}

var globalMCPSessionPool = &mcpSessionPool{entries: map[string]*pooledMCPEntry{}}

// mcpPoolKey 计算会话的池签名：spec + options 规范化串。map 遍历序随机，必须
// 排序后格式化，否则同配置可能算出不同 key 导致连接无法复用。
func mcpPoolKey(spec string, opts MCPServerOptions) string {
	formatMap := func(m map[string]string) string {
		if len(m) == 0 {
			return "-"
		}
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, k+"="+m[k])
		}
		return strings.Join(parts, ",")
	}
	// 票 15 #41：工具集与 Headers/Env 同口径排序——map 遍历无序，数组工具集
	// 顺序无关，排序后入签名，同集合不同顺序不再拆双连接。
	formatList := func(list []string) string {
		if len(list) == 0 {
			return "-"
		}
		sorted := append([]string(nil), list...)
		sort.Strings(sorted)
		return strings.Join(sorted, ",")
	}
	return fmt.Sprintf("%s|h:%s|e:%s|t:%s|tt:%s|en:%s|dis:%s",
		spec, formatMap(opts.Headers), formatMap(opts.Env),
		opts.Timeout, opts.ToolTimeout, formatList(opts.EnabledTools), formatList(opts.DisabledTools))
}

// acquireMCPSession 从池获取（或新建）一条 MCP 会话，返回会话与其池 key。
// 命中时 refcnt+1 并忽略传入的 handler（见类型注释）；未命中时建立连接并入池。
// 连接失败不入池——下次调用自然重试，无需额外的失败缓存。
func acquireMCPSession(ctx context.Context, spec string, opts MCPServerOptions, handler mcpListChangedHandler) (*mcp.ClientSession, string, error) {
	key := mcpPoolKey(spec, opts)
	globalMCPSessionPool.mu.Lock()
	if e, ok := globalMCPSessionPool.entries[key]; ok && e.session != nil {
		e.refcnt++
		s := e.session
		globalMCPSessionPool.mu.Unlock()
		return s, key, nil
	}
	globalMCPSessionPool.mu.Unlock()

	session, err := connectMCPClientWithOptions(ctx, spec, opts, handler)
	if err != nil {
		return nil, "", err
	}

	globalMCPSessionPool.mu.Lock()
	if e, ok := globalMCPSessionPool.entries[key]; ok && e.session != nil {
		// 双检：并发 acquirer 在本连接建立期间已入池——多余的连接立即关闭。
		e.refcnt++
		globalMCPSessionPool.mu.Unlock()
		_ = session.Close()
		return e.session, key, nil
	}
	globalMCPSessionPool.entries[key] = &pooledMCPEntry{session: session, refcnt: 1}
	globalMCPSessionPool.mu.Unlock()
	watchPooledSession(key, session)
	return session, key, nil
}

// watchPooledSession 监视池化会话的意外终结（对端进程被外部杀死/连接断开时
// Wait 返回）：死会话驱逐出池，让下一次 acquire 重建新连接——「失败不入池
// 自然重试」由此覆盖到「池内会话死亡」这一分支，否则主 Runtime 锚定 refcnt≥1
// 会让死会话永留池，后续 acquire 无限重试、永不重连。正常归还路径先删 entry
// 再 Close，驱逐时 key 已不在池（或 entry 已换新），自动退化为无操作；被驱逐
// 的死会话资源由持有方 release 的兜底直关路径回收（Close 幂等）。
func watchPooledSession(key string, session *mcp.ClientSession) {
	go func() {
		_ = session.Wait()
		globalMCPSessionPool.mu.Lock()
		if e, ok := globalMCPSessionPool.entries[key]; ok && e.session == session {
			delete(globalMCPSessionPool.entries, key)
		}
		globalMCPSessionPool.mu.Unlock()
	}()
}

// releaseMCPSession 归还一次引用：计数归零才真正断连并移出池。key 不在池或
// session 不匹配（测试注入的 stub 会话、池被并发重构的边界）时兜底直关，
// 保证调用方语义不变。
func releaseMCPSession(key string, session *mcp.ClientSession) error {
	if session == nil {
		return nil
	}
	globalMCPSessionPool.mu.Lock()
	e, ok := globalMCPSessionPool.entries[key]
	if !ok || e.session != session {
		globalMCPSessionPool.mu.Unlock()
		return session.Close()
	}
	e.refcnt--
	if e.refcnt > 0 {
		globalMCPSessionPool.mu.Unlock()
		return nil
	}
	delete(globalMCPSessionPool.entries, key)
	// 锁外关闭：Close 可能阻塞（stdio 子进程退出），持锁关闭会卡死并发 acquire。
	globalMCPSessionPool.mu.Unlock()
	return e.session.Close()
}

// poolKeyIfPooled 反查会话是否来自池（同一 key 下登记的就是这个 session 实例）。
// 是则返回其池 key（Registry.Close/RemoveMCPServer 据此走 release 而非直关），
// 否则返回空串（测试 stub 等未池化会话保持直关语义）。
func poolKeyIfPooled(spec string, opts MCPServerOptions, session *mcp.ClientSession) string {
	if session == nil {
		return ""
	}
	key := mcpPoolKey(spec, opts)
	globalMCPSessionPool.mu.Lock()
	defer globalMCPSessionPool.mu.Unlock()
	if e, ok := globalMCPSessionPool.entries[key]; ok && e.session == session {
		return key
	}
	return ""
}
