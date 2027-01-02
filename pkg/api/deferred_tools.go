package api

import (
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// deferredActivationTag 是激活消息的文本标记：激活工具定义进会话消息流的
// 权威载体。重放推导依赖该标记而非 Metadata——正文随任何持久化层保留，
// Metadata 可能被宿主存储裁剪。
const deferredActivationTag = "<deferred-tools-activated>"

// deferredToolState 维护 deferred 工具的注册映射与各会话的激活集合。
//
// 激活集合单调只增（无撤销路径）。激活的权威状态在会话历史：每批激活以
// 合成 user 消息（deferredActivationMessage）追加 history 末尾，重启/续跑后
// restoreFromHistory 从历史重放重建内存集合，无需独立持久化通道。
//
// tools 数组与激活状态解耦：deferred 工具恒不进 tools 数组（KV cache 契约①
// 逐回合字节稳定），激活的工具定义只经消息流注入（契约②只追加 history 末尾）。
type deferredToolState struct {
	mu       sync.RWMutex
	tools    map[string]tool.Tool
	sessions map[string]map[string]struct{}
	// registry 惰性解析接缝（票14 absorb 用）：非 nil 时按名现读注册表。
	registry *tool.Registry
}

func (s *deferredToolState) lookup(name string) (tool.Tool, error) {
	if s == nil || s.registry == nil {
		return nil, errors.New("deferred state has no registry")
	}
	return s.registry.Get(name)
}

func newDeferredToolState(registry *tool.Registry) *deferredToolState {
	if registry == nil {
		return nil
	}
	tools := map[string]tool.Tool{}
	for _, impl := range registry.List() {
		if impl == nil || !tool.ShouldDefer(impl) {
			continue
		}
		key := canonicalToolName(impl.Name())
		if key == "" {
			continue
		}
		tools[key] = impl
	}
	if len(tools) == 0 {
		// 空映射也返回状态（带 registry 接缝，票14）：运行期动态注册的
		// deferred server 要能 absorb 进来，nil 状态会让 AddMCPServer 的
		// deferred 面联动静默跳过。
		return &deferredToolState{
			tools:    tools,
			sessions: map[string]map[string]struct{}{},
			registry: registry,
		}
	}
	return &deferredToolState{
		tools:    tools,
		sessions: map[string]map[string]struct{}{},
		registry: registry,
	}
}

// isDeferred 报告工具是否为 deferred（deferred 工具恒不进 tools 数组）。
// nil 状态表示 deferred 机制未启用——全部已注册工具按常规路径全量下发。
func (s *deferredToolState) isDeferred(name string) bool {
	if s == nil {
		return false
	}
	key := canonicalToolName(name)
	if key == "" {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.tools[key]
	return ok
}

// activate 把 names 并入会话激活集合并返回本次**新激活**的工具实现：已在
// 集合中的跳过，保证同一工具的激活消息不重复注入。集合只增不减。
func (s *deferredToolState) activate(sessionID string, names []string) []tool.Tool {
	if s == nil || sessionID == "" || len(names) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	active := s.sessions[sessionID]
	if active == nil {
		active = map[string]struct{}{}
		s.sessions[sessionID] = active
	}
	var activated []tool.Tool
	for _, name := range names {
		key := canonicalToolName(name)
		if key == "" {
			continue
		}
		impl, ok := s.tools[key]
		if !ok {
			continue
		}
		if _, done := active[key]; done {
			continue
		}
		active[key] = struct{}{}
		activated = append(activated, impl)
	}
	return activated
}

// absorb 把运行期动态注册的 deferred 工具并入注册映射（票14）：注册表里
// ShouldDefer 为真的工具按 canonical 名收录。此后 isDeferred 对它们返回真
// ——下发过滤、清单段（sortedNames 现读）与激活路径当回合生效。
func (s *deferredToolState) absorb(names []string) {
	if s == nil || len(names) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tools == nil {
		s.tools = map[string]tool.Tool{}
	}
	for _, name := range names {
		key := canonicalToolName(name)
		if key == "" {
			continue
		}
		if _, ok := s.tools[key]; ok {
			continue
		}
		if impl, err := s.lookup(name); err == nil && impl != nil && tool.ShouldDefer(impl) {
			s.tools[key] = impl
		}
	}
}

// evict 从注册映射与全部会话激活集合中移除 names（票14）：动态移除 server
// 后，残留的映射条目会让下发过滤与清单段继续引用已消失的工具，残留的激活
// 集合条目会让 rebuildFromHistory 反复激活不可执行的工具。幂等，未知名忽略。
func (s *deferredToolState) evict(names []string) {
	if s == nil || len(names) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, name := range names {
		key := canonicalToolName(name)
		if key == "" {
			continue
		}
		delete(s.tools, key)
		for _, active := range s.sessions {
			delete(active, key)
		}
	}
}

// sortedNames 返回全部 deferred 工具的 "name: description" 行（按 name 稳定
// 排序），供 system prompt 静态段使用：内容只由注册表决定，与激活状态无关，
// 激活前后字节不变。
func (s *deferredToolState) sortedNames() []string {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	names := make([]string, 0, len(s.tools))
	for _, impl := range s.tools {
		if impl == nil {
			continue
		}
		name := strings.TrimSpace(impl.Name())
		if name == "" {
			continue
		}
		desc := strings.Join(strings.Fields(strings.TrimSpace(impl.Description())), " ")
		if desc == "" {
			names = append(names, name)
			continue
		}
		names = append(names, name+": "+desc)
	}
	sort.Strings(names)
	return names
}

// rebuildFromHistory 以会话历史的投影重建激活集合：先清空该会话的内存集合
// 再重放激活消息。每轮 Run 首轮模型调用前调用——历史被改写移除激活消息后
// （CancelSession 回滚 / compaction 裁剪共用 history.Replace），内存集合必须
// 随之收缩，否则同进程内重复 ToolSearch 不会再注入定义，会话内不可再生。
// 投影重建幂等；重建后的增量激活仍为并集，直到下次改写后由下轮 Run 重放
// 收敛。激活的权威状态始终在 history 消息流。
func (s *deferredToolState) rebuildFromHistory(sessionID string, msgs []message.Message) {
	if s == nil || sessionID == "" {
		return
	}
	names := deferredNamesFromMessages(msgs)
	s.mu.Lock()
	delete(s.sessions, sessionID)
	s.mu.Unlock()
	s.activate(sessionID, names)
}

// deferredToolDefinition 是激活消息 payload 的单条工具定义：写侧
// （deferredActivationMessage）与读侧（deferredNamesFromMessages）共用同一
// 结构体，name/description/parameters 键经 json tag 编译期绑定，替代两侧
// 各写一份字面量键的 map。字段声明序即 JSON 输出序（description < name <
// parameters 字典序，与原 map 序列化一致）——激活消息进 history 的注入字节
// 必须逐字节不变（KV cache 契约②，守护测试 C1/C2 锁定）。
type deferredToolDefinition struct {
	Description string         `json:"description"`
	Name        string         `json:"name"`
	Parameters  map[string]any `json:"parameters"`
}

// deferredActivationMessage 构建激活注入消息：合成 user 消息追加 history 末尾
// （appendImageInjection 同款只追加注入模式），内容为本次新激活工具的完整定义
// JSON——tools 数组不变，模型经消息流获得定义，缓存前缀不受影响。
func deferredActivationMessage(activated []tool.Tool) message.Message {
	payload := make([]deferredToolDefinition, 0, len(activated))
	names := make([]string, 0, len(activated))
	for _, impl := range activated {
		if impl == nil {
			continue
		}
		names = append(names, strings.TrimSpace(impl.Name()))
		payload = append(payload, deferredToolDefinition{
			Name:        impl.Name(),
			Description: strings.TrimSpace(impl.Description()),
			Parameters:  schemaToMap(impl.Schema()),
		})
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		raw = []byte("[]")
	}
	content := "[system] The following deferred tools were activated via tool_search. " +
		"Their definitions are listed below and stay available for the rest of the session.\n" +
		deferredActivationTag + "\n" + string(raw) + "\n</deferred-tools-activated>"
	return message.Message{
		Role:    "user",
		Content: content,
		Metadata: map[string]any{
			metadataTimestamp: time.Now().UnixMilli(),
			"kind":            "deferred_tool_activation",
			"tools":           names,
		},
	}
}

// deferredNamesFromMessages 从历史消息提取已激活工具名：正文含激活标记的消息
// 解析标签内 JSON 数组取 name 字段。解析失败的消息跳过——推导尽力而为，漏推
// 导的后果只是同工具定义可能重复注入一次，无正确性风险。
func deferredNamesFromMessages(msgs []message.Message) []string {
	var names []string
	for _, msg := range msgs {
		idx := strings.Index(msg.Content, deferredActivationTag)
		if idx < 0 {
			continue
		}
		rest := msg.Content[idx+len(deferredActivationTag):]
		payload, ok := parseDeferredActivationPayload(rest)
		if !ok {
			continue
		}
		for _, entry := range payload {
			if strings.TrimSpace(entry.Name) != "" {
				names = append(names, entry.Name)
			}
		}
	}
	return names
}

// parseDeferredActivationPayload 解析激活标记之后的 JSON 数组：从首个 "["
// 起按括号配对（字符串字面量感知）取首个平衡数组——不再用 LastIndex("]")
// 取结尾，历史消息中标记后追加的任意 "]" 文本不再破坏解析（票 39）。
// 无配对 "]" 或 unmarshal 失败按解析失败跳过（推导尽力而为）。
func parseDeferredActivationPayload(rest string) ([]deferredToolDefinition, bool) {
	start := strings.Index(rest, "[")
	if start < 0 {
		return nil, false
	}
	body := rest[start:]
	depth := 0
	inStr := false
	esc := false
	for i, r := range body {
		if inStr {
			if esc {
				esc = false
			} else if r == '\\' {
				esc = true
			} else if r == '"' {
				inStr = false
			}
			continue
		}
		switch r {
		case '"':
			inStr = true
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				var payload []deferredToolDefinition
				if err := json.Unmarshal([]byte(body[:i+1]), &payload); err != nil {
					return nil, false
				}
				return payload, true
			}
		}
	}
	return nil, false
}
