package api

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/config"
	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/runtime/skills"
	"github.com/lzq70112/agentsdk-go/pkg/runtime/subagents"
	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

func availableTools(registry *tool.Registry, whitelist map[string]struct{}) []model.ToolDefinition {
	return availableToolsForSession(registry, whitelist, nil)
}

func availableToolsForSession(registry *tool.Registry, whitelist map[string]struct{}, deferred *deferredToolState) []model.ToolDefinition {
	if registry == nil {
		return nil
	}
	return availableToolsFromList(registry.List(), whitelist, deferred)
}

func availableToolsFromList(tools []tool.Tool, whitelist map[string]struct{}, deferred *deferredToolState) []model.ToolDefinition {
	defs := make([]model.ToolDefinition, 0, len(tools))
	for _, impl := range tools {
		if impl == nil {
			continue
		}
		name := strings.TrimSpace(impl.Name())
		if name == "" {
			continue
		}
		canon := canonicalToolName(name)
		if len(whitelist) > 0 {
			if !whitelistAllows(whitelist, canon) {
				continue
			}
		}
		// DispatchHider：注册保留、下发隐藏的工具（如子 runtime 内的 subagent 系）
		// 不进下发列表；误调用仍会命中注册表并由 Execute 返回明确拒绝。
		if tool.HiddenFromDispatch(impl) {
			continue
		}
		// deferred 工具恒不进 tools 数组（KV cache 契约：tools 一旦确定逐回合
		// 字节稳定）：激活与否不改变下发面，激活的工具定义经会话消息流注入。
		// 执行不受影响——注册表保留，误调用仍可达 Execute。
		if deferred.isDeferred(name) {
			continue
		}
		defs = append(defs, model.ToolDefinition{
			Name:        name,
			Description: strings.TrimSpace(impl.Description()),
			Parameters:  schemaToMap(impl.Schema()),
		})
	}
	sort.Slice(defs, func(i, j int) bool { return defs[i].Name < defs[j].Name })
	return defs
}

func schemaToMap(schema *tool.JSONSchema) map[string]any {
	if schema == nil {
		return nil
	}
	payload := map[string]any{}
	if schema.Type != "" {
		payload["type"] = schema.Type
	}
	if len(schema.Properties) > 0 {
		payload["properties"] = schema.Properties
	}
	if len(schema.Required) > 0 {
		payload["required"] = append([]string(nil), schema.Required...)
	}
	return payload
}

func convertMessages(msgs []message.Message) []model.Message {
	if len(msgs) == 0 {
		return nil
	}
	out := make([]model.Message, 0, len(msgs))
	for _, msg := range msgs {
		out = append(out, model.Message{
			Role:             msg.Role,
			Content:          msg.Content,
			ContentBlocks:    convertContentBlocksToModel(msg.ContentBlocks),
			ToolCalls:        convertToolCalls(msg.ToolCalls),
			ReasoningContent: msg.ReasoningContent,
		})
	}
	return out
}

func convertContentBlocksToModel(blocks []message.ContentBlock) []model.ContentBlock {
	if len(blocks) == 0 {
		return nil
	}
	out := make([]model.ContentBlock, len(blocks))
	for i, b := range blocks {
		out[i] = model.ContentBlock{
			Type:      model.ContentBlockType(b.Type),
			Text:      b.Text,
			MediaType: b.MediaType,
			Data:      b.Data,
			URL:       b.URL,
		}
	}
	return out
}

func convertAPIContentBlocks(blocks []model.ContentBlock) []message.ContentBlock {
	if len(blocks) == 0 {
		return nil
	}
	out := make([]message.ContentBlock, len(blocks))
	for i, b := range blocks {
		out[i] = message.ContentBlock{
			Type:      message.ContentBlockType(b.Type),
			Text:      b.Text,
			MediaType: b.MediaType,
			Data:      b.Data,
			URL:       b.URL,
		}
	}
	return out
}

func convertToolCalls(calls []message.ToolCall) []model.ToolCall {
	if len(calls) == 0 {
		return nil
	}
	out := make([]model.ToolCall, len(calls))
	for i, call := range calls {
		out[i] = model.ToolCall{
			ID:        call.ID,
			Name:      call.Name,
			Arguments: cloneArguments(call.Arguments),
			Result:    call.Result,
		}
	}
	return out
}

func cloneArguments(args map[string]any) map[string]any {
	if len(args) == 0 {
		return nil
	}
	dup := make(map[string]any, len(args))
	for k, v := range args {
		dup[k] = v
	}
	return dup
}

func registerSkills(registrations []SkillRegistration) (*skills.Registry, error) {
	reg := skills.NewRegistry()
	for _, entry := range registrations {
		if entry.Handler == nil {
			return nil, errors.New("api: skill handler is nil")
		}
		if err := reg.Register(entry.Definition, entry.Handler); err != nil {
			return nil, err
		}
	}
	return reg, nil
}

func registerSubagents(registrations []SubagentRegistration) (*subagents.Manager, error) {
	if len(registrations) == 0 {
		return nil, nil
	}
	mgr := subagents.NewManager()
	for _, entry := range registrations {
		if entry.Handler == nil {
			return nil, errors.New("api: subagent handler is nil")
		}
		if err := mgr.Register(entry.Definition, entry.Handler); err != nil {
			return nil, err
		}
	}
	return mgr, nil
}

type loaderOptions struct {
	ProjectRoot string
	UserHome    string
	EnableUser  bool
	fs          *config.FS
}

func buildLoaderOptions(opts Options) loaderOptions {
	return loaderOptions{
		ProjectRoot: opts.ProjectRoot,
		UserHome:    "",
		EnableUser:  false,
		fs:          opts.fsLayer,
	}
}

func buildSkillsRegistry(opts Options) (*skills.Registry, []error) {
	loader := buildLoaderOptions(opts)
	fsRegs, errs := skills.LoadFromFS(skills.LoaderOptions{
		ProjectRoot: loader.ProjectRoot,
		UserHome:    loader.UserHome,
		EnableUser:  loader.EnableUser,
		FS:          config.NewFS(loader.ProjectRoot, nil),
		EmbedFS:     opts.EmbedFS,
	})

	// 插件 skills 作为独立来源传入 merge：优先级 项目 .agents/skills < 插件 <
	// 宿主显式 Options.Skills（plugin spec §5，宿主优先对齐 comate 语义）。
	merged := mergeSkillRegistrations(pluginSkillRegistrations(opts.plugins), fsRegs, opts.Skills, &errs)

	disabled := disabledNameSet(opts.DisabledSkills)
	reg := skills.NewRegistry()
	for _, entry := range merged {
		if _, skip := disabled[strings.ToLower(strings.TrimSpace(entry.Definition.Name))]; skip {
			continue
		}
		if err := reg.Register(entry.Definition, entry.Handler); err != nil {
			errs = append(errs, err)
		}
	}
	return reg, errs
}

// copySkillsRegistry 从源注册表构建一份快照拷贝（子 Runtime spawn 复用路径，
// 替代逐个重读 SKILL.md 的全量重建）：Definition 逐条克隆、Handler 按引用
// 共享——FS 加载的 handler 是 lazySkillHandler，自带互斥锁与 mtime 热重载，
// 且 ReloadSkill 走「构造新实例再替换注册」而非 mutate 旧实例，跨 Runtime
// 共享安全。拷贝读源经注册表自带 RWMutex，与源上的动态写点
// （ReloadSkill/UnregisterSkill/SetDisabledSkills）并发安全；拷贝完成后源
// 的后续变更不影响快照（快照语义）。禁用过滤不在此重复：源注册表已应用
// 父的禁用历史（New 时过滤 + SetDisabledSkills 即时移除），子继承清单与父
// 存活集合一致。error 列表理论上恒空（Definition 已在源注册表通过校验），
// 保留与 buildSkillsRegistry 一致的错误汇聚形态以防不变量被破坏。
func copySkillsRegistry(src *skills.Registry) (*skills.Registry, []error) {
	dst := skills.NewRegistry()
	if src == nil {
		return dst, nil
	}
	var errs []error
	for _, def := range src.List() {
		skill, ok := src.Get(def.Name)
		if !ok || skill.Handler() == nil {
			// List 与 Get 之间源被并发移除：快照尽力而为，跳过该条。
			continue
		}
		if err := dst.Register(def, skill.Handler()); err != nil {
			errs = append(errs, fmt.Errorf("api: copy skill %s: %w", def.Name, err))
		}
	}
	return dst, errs
}

// loadAgentsMDCached 返回 AGENTS.md 解析结果：已有缓存（子 Runtime 复用父
// Runtime 的解析，*string 不可变、只读共享安全）直接返回；否则读盘解析并
// 写回 opts.agentsMD 供后续 spawn 链复用。解析失败不缓存——后续 spawn 会
// 重读重试并各自 warn，与逐次加载的失败行为一致。
func loadAgentsMDCached(opts *Options, fsLayer *config.FS) (string, error) {
	if opts.agentsMD != nil {
		return *opts.agentsMD, nil
	}
	memory, err := config.LoadAgentsMD(opts.ProjectRoot, fsLayer)
	if err != nil {
		return "", err
	}
	// CLAUDE.md 家族（票 08）并入同一段落：managed/用户级/父目录/项目根/local
	// 拼接（@import 已展开），家族无文件时零附加。root=项目根（.claude/local
	// 层落点）、stop=项目根的上一级（祖先链上界）——官方语义父目录层即项目根
	// 之外的一层；家族解析失败仅 warn 不阻断 AGENTS.md 内容——家族缺失属常态，
	// 不应让既有指令加载失败。
	familyRoot := strings.TrimSpace(opts.ProjectRoot)
	familyStop := ""
	if familyRoot != "" {
		if abs, err := filepath.Abs(familyRoot); err == nil {
			familyStop = filepath.Dir(abs)
		} else {
			familyStop = filepath.Dir(filepath.Clean(familyRoot))
		}
	}
	if claude, cerr := config.LoadClaudeMdFamilyRooted(familyRoot, familyRoot, familyStop); cerr != nil {
		runtimeLogger.warnf("claude.md family loader warning: %v", cerr)
	} else if strings.TrimSpace(claude) != "" {
		memory = strings.TrimSpace(claude + "\n\n" + memory)
	}
	cached := memory
	opts.agentsMD = &cached
	return memory, nil
}

// disabledNameSet 归一化禁用名单为小写键集合，供构建期过滤使用；空名单返回 nil。
func disabledNameSet(names []string) map[string]struct{} {
	if len(names) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(names))
	for _, n := range names {
		if key := strings.ToLower(strings.TrimSpace(n)); key != "" {
			set[key] = struct{}{}
		}
	}
	return set
}

// normalizeDisabledNames 清理禁用名单：去空白、去空项、按小写去重。
func normalizeDisabledNames(names []string) []string {
	set := disabledNameSet(names)
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for key := range set {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

// skillSourceRank 注册来源优先级（plugin spec §5）：项目文件 < 插件 < 宿主显式。
func skillSourceRank(source string) int {
	switch source {
	case "plugin":
		return 1
	case "manual":
		return 2
	default:
		return 0
	}
}

func mergeSkillRegistrations(plugin, fsRegs []skills.SkillRegistration, manual []SkillRegistration, errs *[]error) []skills.SkillRegistration {
	merged := make([]skills.SkillRegistration, 0, len(plugin)+len(fsRegs)+len(manual))
	index := map[string]int{}
	sourceOf := map[string]string{}

	add := func(def skills.Definition, handler skills.Handler, source string) {
		key := strings.ToLower(strings.TrimSpace(def.Name))
		if key == "" {
			*errs = append(*errs, fmt.Errorf("api: skill name is empty (%s)", source))
			return
		}
		if handler == nil {
			*errs = append(*errs, fmt.Errorf("api: skill %s handler is nil", key))
			return
		}
		reg := skills.SkillRegistration{Definition: def, Handler: handler}
		if idx, ok := index[key]; ok {
			existRank, newRank := skillSourceRank(sourceOf[key]), skillSourceRank(source)
			if sourceOf[key] == "plugin" || source == "plugin" {
				// 插件相关冲突沿用 plugin spec §5 优先级静默裁决（plugins_test
				// 锁定语义）：宿主显式压过插件、插件压过项目文件。
				if newRank > existRank {
					merged[idx] = reg
					sourceOf[key] = source
				}
				return
			}
			// 票 T28/#77：同名覆盖统一为报错丢弃并提示来源（与 subagents
			// mergeSubagentRegistrations 一致），不再静默后到者胜。
			*errs = append(*errs, fmt.Errorf("api: skill %q duplicate: dropping %s registration (existing kept)", key, source))
			return
		}
		index[key] = len(merged)
		sourceOf[key] = source
		merged = append(merged, reg)
	}

	for _, reg := range fsRegs {
		add(reg.Definition, reg.Handler, "loader")
	}
	for _, reg := range plugin {
		add(reg.Definition, reg.Handler, "plugin")
	}
	for _, reg := range manual {
		add(reg.Definition, reg.Handler, "manual")
	}
	return merged
}

func buildSubagentsManager(opts Options) (*subagents.Manager, []error) {
	loader := buildLoaderOptions(opts)
	projectRegs, errs := subagents.LoadFromFS(subagents.LoaderOptions{
		ProjectRoot: loader.ProjectRoot,
		UserHome:    loader.UserHome,
		EnableUser:  false,
		FS:          loader.fs,
	})

	// 插件 agents 作为独立来源传入 merge：优先级 插件 < 宿主显式
	// Options.Subagents < 项目 .agents/agents（plugin spec §5，宿主优先
	// 对齐 comate 语义）。
	var pluginRegs []SubagentRegistration
	for _, reg := range pluginAgentRegistrations(opts.plugins) {
		pluginRegs = append(pluginRegs, SubagentRegistration{Definition: reg.Definition, Handler: reg.Handler})
	}
	merged := mergeSubagentRegistrations(pluginRegs, opts.Subagents, projectRegs, &errs)
	if len(merged) == 0 {
		return nil, errs
	}

	mgr := subagents.NewManager()
	for _, reg := range merged {
		if err := mgr.Register(reg.Definition, reg.Handler); err != nil {
			errs = append(errs, err)
		}
	}
	return mgr, errs
}

func mergeSubagentRegistrations(plugin, manual []SubagentRegistration, project []subagents.SubagentRegistration, errs *[]error) []subagents.SubagentRegistration {
	merged := make([]subagents.SubagentRegistration, 0, len(plugin)+len(manual)+len(project))
	index := map[string]int{}
	sourceOf := map[string]string{}

	add := func(def subagents.Definition, handler subagents.Handler, source string) {
		key := strings.ToLower(strings.TrimSpace(def.Name))
		if key == "" {
			*errs = append(*errs, fmt.Errorf("api: subagent name is empty (%s)", source))
			return
		}
		if handler == nil {
			*errs = append(*errs, fmt.Errorf("api: subagent %s handler is nil", key))
			return
		}
		entry := subagents.SubagentRegistration{Definition: def, Handler: handler}
		if _, ok := index[key]; ok {
			if sourceOf[key] == "plugin" || source == "plugin" {
				// 插件相关冲突沿用 plugin spec §5 优先级静默裁决（plugins_test
				// 锁定语义）：项目文件压过插件、宿主显式压过插件。
				if subagentSourceRank(sourceOf[key]) < subagentSourceRank(source) {
					merged[index[key]] = entry
					sourceOf[key] = source
				}
				return
			}
			// 票 T28/#77：同名覆盖报错丢弃并提示来源（与 skills
			// mergeSkillRegistrations 统一语义），不再静默后到者胜。
			*errs = append(*errs, fmt.Errorf("api: subagent %q duplicate: dropping %s registration (existing kept)", key, source))
			return
		}
		index[key] = len(merged)
		sourceOf[key] = source
		merged = append(merged, entry)
	}

	for _, reg := range plugin {
		add(reg.Definition, reg.Handler, "plugin")
	}
	for _, reg := range manual {
		add(reg.Definition, reg.Handler, "manual")
	}
	for _, reg := range project {
		add(reg.Definition, reg.Handler, "project")
	}
	return merged
}

// subagentSourceRank 注册来源优先级（plugin spec §5）：插件 < 宿主显式 < 项目文件。
func subagentSourceRank(source string) int {
	switch source {
	case "plugin":
		return 0
	case "manual":
		return 1
	default:
		return 2
	}
}

type historyStore struct {
	mu       sync.Mutex
	data     map[string]*message.History
	lastUsed map[string]time.Time
	maxSize  int
	onEvict  func(string)
	loader   func(string) ([]message.Message, error)
}

func newHistoryStore(maxSize int, loader func(string) ([]message.Message, error)) *historyStore {
	if maxSize <= 0 {
		maxSize = defaultMaxSessions
	}
	return &historyStore{
		data:     map[string]*message.History{},
		lastUsed: map[string]time.Time{},
		maxSize:  maxSize,
		loader:   loader,
	}
}

func (s *historyStore) Get(id string) (*message.History, error) {
	if strings.TrimSpace(id) == "" {
		id = defaultSessionID(defaultEntrypoint)
	}
	s.mu.Lock()
	if hist, ok := s.data[id]; ok {
		s.lastUsed[id] = time.Now()
		s.mu.Unlock()
		return hist, nil
	}
	loader := s.loader
	s.mu.Unlock()

	hist := message.NewHistory()
	if loader != nil {
		loaded, err := loader(id)
		if err != nil {
			return nil, fmt.Errorf("api: load history for session %q: %w", id, err)
		}
		if len(loaded) > 0 {
			hist.Replace(loaded)
		}
	}

	s.mu.Lock()
	now := time.Now()
	if existing, ok := s.data[id]; ok {
		s.lastUsed[id] = now
		s.mu.Unlock()
		return existing, nil
	}
	s.data[id] = hist
	s.lastUsed[id] = now
	onEvict := s.onEvict
	evicted := ""
	if len(s.data) > s.maxSize {
		evicted = s.evictOldestExcept(id)
	}
	s.mu.Unlock()
	if evicted != "" {
		cleanupToolOutputSessionDir(evicted) //nolint:errcheck
		if onEvict != nil {
			onEvict(evicted)
		}
	}
	return hist, nil
}

func (s *historyStore) Loaded(id string) (*message.History, bool) {
	if s == nil {
		return nil, false
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	hist, ok := s.data[id]
	if ok {
		s.lastUsed[id] = time.Now()
	}
	return hist, ok
}

func (s *historyStore) Snapshot(id string) ([]message.Message, bool) {
	if s == nil {
		return nil, false
	}
	if strings.TrimSpace(id) == "" {
		id = defaultSessionID(defaultEntrypoint)
	}
	s.mu.Lock()
	hist, ok := s.data[id]
	s.mu.Unlock()
	if !ok {
		return nil, false
	}
	return hist.All(), true
}

// evictOldest 淘汰最久未用条目；keep 非空时跳过该条目（刚写入/刚恢复的会话
// 不在同一锁窗口内被秒杀淘汰——内存治理 qa-2026-12-31 实测：恢复旧会话触发
// 容量淘汰，lastUsed 同刻度平局时刚恢复者反被逐出，缓存命中率归零且 loader
// 每次访问重复加载）。
func (s *historyStore) evictOldest() string {
	return s.evictOldestExcept("")
}

func (s *historyStore) evictOldestExcept(keep string) string {
	if len(s.data) <= s.maxSize {
		return ""
	}
	var oldestKey string
	var oldestTime time.Time
	first := true
	for id, ts := range s.lastUsed {
		if id == keep {
			continue
		}
		// 平局确定性（内存治理 qa-2026-12-31）：Windows 计时粒度内连续写入的
		// 会话 lastUsed 相等，纯 Before 严格比较时淘汰目标随 map 迭代序漂移
		//（实测 flaky：同刻度两会话超限，有时淘汰新写入者）。刻度相等时取
		// id 字典序较小者为"最旧"，淘汰目标确定；被淘汰会话经宿主
		// HistoryLoader 可从磁盘恢复，正确性不受影响。
		if first || ts.Before(oldestTime) || (ts.Equal(oldestTime) && id < oldestKey) {
			oldestKey = id
			oldestTime = ts
			first = false
		}
	}
	if oldestKey == "" {
		return ""
	}
	delete(s.data, oldestKey)
	delete(s.lastUsed, oldestKey)
	return oldestKey
}

func (s *historyStore) SessionIDs() []string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.data))
	for id := range s.data {
		ids = append(ids, id)
	}
	return ids
}

func (s *historyStore) Clear(id string) bool {
	if s == nil {
		return false
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.data[id]; !ok {
		return false
	}
	delete(s.data, id)
	delete(s.lastUsed, id)
	return true
}

// Fork 把源会话历史的前缀（keep<=0 表示全部）克隆为 newID 的新会话历史并放入
// 缓存。克隆保留消息 UID（Replace 不重分配），修剪账本才能按同一 UID 衔接。
// 源会话经 Get 惰性加载（已被 LRU 逐出/仅存在于宿主持久化的会话也能 fork）；
// 源不存在时返回 ok=false。与 Get 同样处理容量淘汰，保证注册后缓存不超限。
func (s *historyStore) Fork(source, newID string, keep int) (n int, ok bool, err error) {
	if s == nil || strings.TrimSpace(source) == "" || strings.TrimSpace(newID) == "" {
		return 0, false, nil
	}
	// Get 对未知会话会惰性创建空历史，无法区分"真的不存在"与"存在但为空"；
	// 先记录 fork 前是否已在缓存，未缓存且 loader 也拿不到内容 → 源会话不存在。
	s.mu.Lock()
	_, cachedBefore := s.data[source]
	s.mu.Unlock()
	if !cachedBefore && s.loader == nil {
		return 0, false, nil
	}
	src, getErr := s.Get(source)
	if getErr != nil {
		return 0, false, getErr
	}
	// 票 T31 #83：快照读取与注册在同一锁窗口完成——否则并发 Clear 可在
	// src.All() 与注册之间抽走缓存条目，fork 出空历史的新会话。同一窗口内
	// 快照锁定的消息必被注册（Clear 只能删缓存 map 条目，销不了已持有引用）。
	s.mu.Lock()
	msgs := src.All()
	if !cachedBefore && len(msgs) == 0 {
		delete(s.data, source) // Get 刚为未知会话创建的空历史，清掉避免污染缓存
		delete(s.lastUsed, source)
		s.mu.Unlock()
		return 0, false, nil
	}
	if keep > 0 && keep < len(msgs) {
		msgs = msgs[:keep]
	}
	hist := message.NewHistory()
	hist.Replace(msgs)

	now := time.Now()
	s.data[newID] = hist
	s.lastUsed[newID] = now
	onEvict := s.onEvict
	evicted := ""
	if len(s.data) > s.maxSize {
		evicted = s.evictOldest()
	}
	s.mu.Unlock()
	if evicted != "" {
		cleanupToolOutputSessionDir(evicted) //nolint:errcheck
		if onEvict != nil {
			onEvict(evicted)
		}
	}
	return len(msgs), true, nil
}

func bashOutputSessionDir(sessionID string) string {
	return filepath.Join(bashOutputBaseDir(), sanitizePathComponent(sessionID))
}

func cleanupBashOutputSessionDir(sessionID string) error {
	return os.RemoveAll(bashOutputSessionDir(sessionID))
}

func toolOutputSessionDir(sessionID string) string {
	return filepath.Join(toolOutputBaseDir(), sanitizePathComponent(sessionID))
}

func cleanupToolOutputSessionDir(sessionID string) error {
	return os.RemoveAll(toolOutputSessionDir(sessionID))
}

func sanitizePathComponent(value string) string {
	const fallback = "default"
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return fallback
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	for _, r := range trimmed {
		switch {
		case r >= 'a' && r <= 'z',
			r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9',
			r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	sanitized := strings.Trim(b.String(), "-")
	if sanitized == "" {
		return fallback
	}
	return sanitized
}

func snapshotSandbox(mgr *sandbox.Manager) SandboxReport {
	if mgr == nil {
		return SandboxReport{}
	}
	return SandboxReport{ResourceLimits: mgr.Limits()}
}
