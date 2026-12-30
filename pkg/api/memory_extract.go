package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "embed"

	"github.com/lzq70112/agentsdk-go/pkg/message"
)

// memoryExtractPromptTemplate 是抽取子代理的提示词（comate
// prompts/memory/extract.md 逐字移植，仅 Available tools 行按 spec §8-3
// 删去只读 Bash 措辞）。
//
//go:embed prompts/extract.md
var memoryExtractPromptTemplate string

// memoryTypeGuidePrompt 是记忆类型指南（comate prompts/memory/type_guide.md
// 逐字移植），渲染进 extract 提示词的 {{MEMORY_TYPE_GUIDE}}。
//
//go:embed prompts/type_guide.md
var memoryTypeGuidePrompt string

// 抽取子系统常量。
const (
	// memoryExtractMaxIterations 是抽取子代理的回合预算兜底。原值 5（comate
	// max_turns=5）：抽取常需多轮 write 落盘多条记忆，5 轮打满即整批丢失
	// （失败后游标照推不重试），放宽到 12。预算跟随宿主配置
	//（Options.MaxIterations），仅宿主未配置（0）时回落本值。
	memoryExtractMaxIterations = 12
	// memoryStateFileName 是游标状态文件的旧名（共享桶上线前游标随桶唯一）：
	// 仅作读回退——升级后游标恒写新名（带会话后缀，共享桶下多会话互不推进
	// 对方游标），旧文件被闲置，升级零重抽。
	memoryStateFileName = ".memory_state.json"
	// memoryStateFilePrefix 是会话专属游标文件名前缀：完整名为
	// .memory_state_<sanitize(sessionID)>.json。
	memoryStateFilePrefix = ".memory_state_"
	// memoryExtractTools 是抽取子代理的工具白名单：只读四件套 + write，无
	// bash、无 edit（spec §8-3 安全偏离）。不含 edit：记忆文件更新统一走
	// "一次整读 → write 整文件覆盖"（extract.md 有指引），edit 的部分读前置
	// 守卫会把轮次预算耗在重读重试上（实机踩坑：edit 连拒 3 次打满 12 轮，
	// 整批记忆随游标推进丢失）。
	memoryExtractTools = "read,write,glob,grep"
)

// memoryStateFile 是 .memory_state.json 的落盘形态：游标记录已抽取处理过的
// 会话历史条数（SDK 消息无稳定 ID，用条数游标；压缩导致历史变短时游标收敛）。
// LastExtractAt 是上次成功抽取的时刻（票 12 频率上限的冷却起算点；零值 =
// 从未抽取过，不受冷却门约束）。
type memoryStateFile struct {
	LastCursorMessageID int       `json:"last_cursor_message_id"`
	LastExtractAt       time.Time `json:"last_extract_at,omitempty"`
}

// memoryExtractToolWhitelist 返回抽取子代理的工具白名单切片。
func memoryExtractToolWhitelist() []string {
	return strings.Split(memoryExtractTools, ",")
}

// memoryExtractor 在回合正常结束后用后台子代理抽取记忆（spec §7.1）：
// 全局并发 1，抽取进行中又有会话回合结束则把该会话登记进待抽取集合，当前
// 一轮完成后逐个补跑（每个登记过的会话必得一轮）；抽取失败只 warn，绝不
// 影响主回合。
type memoryExtractor struct {
	rt *Runtime

	// once 是单轮抽取的执行函数（默认 extractOnce），可替换以便测试注入
	// 确定的时序（gate/pending/Close 用例）。
	once func(sessionID string) bool

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu      sync.Mutex
	running bool
	// pending 是抽取进行中登记的待抽取会话集合（mu 保护）：登记发生在该会话
	// 自身回合结束时刻，run 消化集合保证每个登记过的会话都以自己的 sessionID
	// 获得一次抽取（旧实现单 bool 丢 sessionID，共享桶下会互相顶掉抽取窗口），
	// 集合清空即停。
	pending map[string]struct{}
}

// memoryStateFileNameFor 返回会话专属游标文件名。
func memoryStateFileNameFor(sessionID string) string {
	return memoryStateFilePrefix + sanitizePathComponent(sessionID) + ".json"
}

// statePathFor 返回游标文件路径：游标文件带会话后缀（BucketKey 共享桶下多会
// 话同桶，游标必须按会话隔离，否则互相推进对方的游标），与桶隔离正交；
// 非 PerSession 时桶即 autoDir，会话后缀保留（多会话仍各自游标，与历史差异
// 仅文件名）。
func (e *memoryExtractor) statePathFor(sessionID string) string {
	return filepath.Join(e.rt.memory.store.sessionBucketDir(sessionID), memoryStateFileNameFor(sessionID))
}

// legacyStatePathFor 返回旧版游标文件路径（升级前落盘），仅读回退。
func (e *memoryExtractor) legacyStatePathFor(sessionID string) string {
	return filepath.Join(e.rt.memory.store.sessionBucketDir(sessionID), memoryStateFileName)
}

// initExtractor 在 New() 完成 runtime 装配后初始化抽取器与整理器（Memory
// 禁用时不建）。
func (m *memoryRuntime) initExtractor(rt *Runtime) {
	if m == nil {
		return
	}
	m.extractor = &memoryExtractor{
		rt: rt,
	}
	m.extractor.once = m.extractor.extractOnce
	m.extractor.ctx, m.extractor.cancel = context.WithCancel(context.Background())
	m.initDreamer(rt)
}

// loadCursor 读取游标；文件不存在或损坏按 0 处理（全量抽取一次，与恢复会话
// 的增量语义一致）。
func (e *memoryExtractor) loadCursor(sessionID string) int {
	statePath := e.statePathFor(sessionID)
	data, err := os.ReadFile(statePath)
	if errors.Is(err, os.ErrNotExist) {
		// 新名不存在读旧名回退（升级零重抽）；旧名也没有则按 0 处理。
		data, err = os.ReadFile(e.legacyStatePathFor(sessionID))
	}
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			runtimeLogger.warnf("[api:memory-extract] load state failed: %v", err)
		}
		return 0
	}
	var state memoryStateFile
	if err := json.Unmarshal(data, &state); err != nil {
		runtimeLogger.warnf("[api:memory-extract] state file corrupted, reset cursor: %v", err)
		return 0
	}
	if state.LastCursorMessageID < 0 {
		return 0
	}
	return state.LastCursorMessageID
}

// loadLastExtractAt 读上次成功抽取时刻（文件缺失/损坏按零值=从未抽取）。
func (e *memoryExtractor) loadLastExtractAt(sessionID string) time.Time {
	statePath := e.statePathFor(sessionID)
	data, err := os.ReadFile(statePath)
	if errors.Is(err, os.ErrNotExist) {
		data, err = os.ReadFile(e.legacyStatePathFor(sessionID))
	}
	if err != nil {
		return time.Time{}
	}
	var state memoryStateFile
	if err := json.Unmarshal(data, &state); err != nil {
		return time.Time{}
	}
	return state.LastExtractAt
}

// saveCursor 原子落盘游标（tmp+rename，对齐 cron_store 模式）。
func (e *memoryExtractor) saveCursor(sessionID string, count int) {
	if err := e.saveCursorErr(sessionID, count); err != nil {
		runtimeLogger.warnf("[api:memory-extract] save state failed: %v", err)
	}
}

func (e *memoryExtractor) saveCursorErr(sessionID string, count int) error {
	return e.saveCursorErrWithTime(sessionID, count, time.Time{})
}

// saveCursorErrWithTime 落盘游标并记录抽取时刻（票 12 冷却门状态源；t 零值
// 表示本次不是成功抽取，保留文件里已有的时刻——游标推进与冷却起算解耦）。
func (e *memoryExtractor) saveCursorErrWithTime(sessionID string, count int, t time.Time) error {
	statePath := e.statePathFor(sessionID)
	if t.IsZero() {
		t = e.loadLastExtractAt(sessionID)
	}
	data, err := json.MarshalIndent(memoryStateFile{LastCursorMessageID: count, LastExtractAt: t}, "", "  ")
	if err != nil {
		return fmt.Errorf("api: memory state marshal: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(statePath), 0o755); err != nil {
		return fmt.Errorf("api: memory state dir: %w", err)
	}
	tmp := statePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("api: memory state write: %w", err)
	}
	if err := os.Rename(tmp, statePath); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("api: memory state rename: %w", err)
	}
	return nil
}

// start 登记一次抽取请求：空闲则起后台 goroutine；进行中则把 sessionID 登记
// 进待抽取集合，当前一轮完成后逐个补跑。
func (e *memoryExtractor) start(sessionID string) {
	if e == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.running {
		if e.pending == nil {
			e.pending = make(map[string]struct{})
		}
		e.pending[sessionID] = struct{}{}
		return
	}
	e.running = true
	e.wg.Add(1)
	go e.run(sessionID)
}

// run 串行消费抽取请求：每轮结束后消化待抽取集合——集合中每个登记过的会话
// 无条件各获一轮（登记发生在其自身回合结束时刻，与上一轮有无新内容无关），
// 集合清空即停。
func (e *memoryExtractor) run(sessionID string) {
	defer e.wg.Done()
	current := sessionID
	for {
		e.once(current)
		e.mu.Lock()
		next, again := e.takePendingLocked()
		if !again {
			e.running = false
		}
		e.mu.Unlock()
		if !again {
			return
		}
		if err := e.ctx.Err(); err != nil {
			return
		}
		current = next
	}
}

// takePendingLocked 弹出待抽取集合中的一个会话（mu 持有下调用），集合空返回
// false。同一会话重复登记去重为一轮——登记语义是「该会话有一批未抽取的新消
// 息」，一轮抽取消化其全部增量。
func (e *memoryExtractor) takePendingLocked() (string, bool) {
	for id := range e.pending {
		delete(e.pending, id)
		return id, true
	}
	return "", false
}

// extractOnce 执行一轮抽取：计算新增消息 → 起子代理跑 extract 提示词 →
// 推进游标。返回 true 表示本轮已处理（含防双写跳过），false 表示无新内容。
func (e *memoryExtractor) extractOnce(sessionID string) bool {
	rt := e.rt
	if rt == nil || rt.memory == nil {
		return false
	}
	// 防双写（comate memory_extract.py 同款）：本会话自游标以来主对话已有成功
	// 的记忆目录写入 → 本轮跳过（标志消费清零，游标推进，避免重复考虑同一批
	// 消息）。标志按会话隔离，只消费本会话的置位——其他会话的写记忆不压制本
	// 轮抽取（共享桶下跨会话内容重复由 buildMemoryManifest 内容级去重兜底）。
	if rt.memory.consumeMemoryWriteObserved(sessionID) {
		runtimeLogger.printf("[api:memory-extract] session=%s skip: main conversation wrote memory this cycle", sessionID)
		if history, ok := rt.SessionHistory(sessionID); ok {
			e.saveCursor(sessionID, len(history))
		}
		return true
	}
	history, ok := rt.SessionHistory(sessionID)
	if !ok || len(history) == 0 {
		return false
	}
	histLen := len(history)
	cursor := e.loadCursor(sessionID)
	if cursor > histLen {
		// 压缩等导致历史变短：游标收敛到当前长度（摘要视作已处理）。
		cursor = histLen
		e.saveCursor(sessionID, cursor)
	}
	newCount := histLen - cursor
	if newCount <= 0 {
		return false
	}

	// 票 12 频率上限（双门槛）：① 冷却门——上次成功抽取距今不足冷却时长则
	// 跳过本轮，游标保留（消息与下一批合并抽取，不丢）；② 噪声门——新增消
	// 息不足最小门槛同样跳过。首次抽取（last_extract_at 零值）不受冷却约束。
	if cooldown := rt.memory.cfg.extractCooldown(); cooldown > 0 {
		if last := e.loadLastExtractAt(sessionID); !last.IsZero() && time.Since(last) < cooldown {
			runtimeLogger.printf("[api:memory-extract] session=%s skip: cooldown %s/%s", sessionID, time.Since(last).Round(time.Second), cooldown)
			return false
		}
	}
	if minNew := rt.memory.cfg.extractMinNewMessages(); minNew > 0 && newCount < minNew {
		runtimeLogger.printf("[api:memory-extract] session=%s skip: new messages %d below threshold %d", sessionID, newCount, minNew)
		return false
	}

	// 抽取目标桶：PerSession 时为会话子桶（写前确保存在——extract 提示词
	// 承诺"目录已存在，直接写入"），否则为桶根（现状行为）。
	bucket := rt.memory.store.sessionBucketDir(sessionID)
	if rt.memory.cfg.PerSession {
		if err := os.MkdirAll(bucket, 0o755); err != nil {
			runtimeLogger.warnf("[api:memory-extract] mkdir session bucket %s failed: %v", bucket, err)
			return true
		}
	}
	manifest := buildMemoryManifest(rt.memory.store.scan(sessionID))
	prompt := renderMemoryExtractPrompt(extractPromptParams{
		MemoryDir:        bucket,
		NewMessageCount:  newCount,
		TypeGuide:        memoryTypeGuidePrompt,
		ExistingMemories: manifest,
	})

	// 只喂游标之后的新消息：fork 全量历史会令子代理输入随会话线性膨胀
	// （实测 231 条消息 ≈6.2 万 tokens/轮），旧消息还会诱导模型反复调工具
	// 打满迭代上限，整批记忆随游标推进而丢失。
	subOpts := e.buildSubOptions(sessionID, history[cursor:histLen], prompt)
	subSessionID := newSubSessionID(sessionID)

	subRuntime, err := New(e.ctx, subOpts)
	if err != nil {
		runtimeLogger.warnf("[api:memory-extract] create sub runtime failed session=%s: %v", sessionID, err)
		e.saveCursor(sessionID, histLen)
		return true
	}
	defer subRuntime.Close()

	if _, err := subRuntime.Run(e.ctx, Request{
		SessionID:     subSessionID,
		Prompt:        prompt,
		ToolWhitelist: memoryExtractToolWhitelist(),
	}); err != nil {
		// 抽取失败只 warn（游标照常推进，不重试，绝不影响主回合）。
		runtimeLogger.warnf("[api:memory-extract] subagent run failed session=%s: %v", sessionID, err)
	}
	// 成功抽取记录时刻（冷却起算点，票 12）。
	e.saveCursorErrWithTime(sessionID, histLen, time.Now())
	return true
}

// extractPromptParams 是 extract.md 的占位符取值。
type extractPromptParams struct {
	MemoryDir        string
	NewMessageCount  int
	TypeGuide        string
	ExistingMemories string
}

// renderMemoryExtractPrompt 渲染抽取提示词：comate prompts/memory/extract.md
// 逐字移植（仅 Available tools 行按 spec §8-3 删去只读 Bash 措辞），四占位符替换。
func renderMemoryExtractPrompt(p extractPromptParams) string {
	out := memoryExtractPromptTemplate
	out = strings.ReplaceAll(out, "{{MEMORY_DIR_PATH}}", filepath.ToSlash(p.MemoryDir))
	out = strings.ReplaceAll(out, "{{NEW_MESSAGE_COUNT}}", fmt.Sprintf("%d", p.NewMessageCount))
	out = strings.ReplaceAll(out, "{{MEMORY_TYPE_GUIDE}}", p.TypeGuide)
	out = strings.ReplaceAll(out, "{{EXISTING_MEMORIES}}", p.ExistingMemories)
	return out
}

// buildSubOptions 为抽取子代理构造自建 Options（仿 dispatch 但不走 subagent
// tool）：继承父配置的工程设置，Memory 整链路禁用（防递归），工具收敛为白名单，
// System 换成渲染后的 extract 提示词，历史只含调用方切好的游标后新消息。
func (e *memoryExtractor) buildSubOptions(sessionID string, history []message.Message, extractPrompt string) Options {
	sub := e.rt.opts
	// AGENTS.md 解析缓存取父 runtime 活值（经 rt.mu 读）：上面的整体值拷贝
	// 不持锁，ReloadAgentsMD 可并发更新 rt.opts.agentsMD，活值覆盖消除该字
	// 段的读写竞争；语义不变（子仍拿派发时刻的快照）。
	sub.agentsMD = e.rt.agentsMDCached()
	// 防递归：Memory 整链路关闭（无常驻提示/无召回/无守卫/无沙箱放行），
	// 子回合也就不会再触发抽取。
	sub.Memory = &MemoryOptions{Enabled: boolValuePtr(false)}
	sub.EnabledBuiltinTools = memoryExtractToolWhitelist()
	// 工具彻底收敛（同 dream）：EnabledBuiltinTools 白名单只作用 SDK 内置工具，
	// 宿主 CustomTools/MCP/插件工具整体继承会让子代理背着全套无关工具跑，放大
	// 单迭代输入并分散模型注意力。抽取只需 read/write/glob/grep 四件套。
	sub.CustomTools = nil
	sub.MCPServers = nil
	sub.DisabledMCP = nil
	sub.PluginsDir = ""
	sub.Plugins = nil
	// 迭代预算跟随宿主配置（同 dream）：>0 原样继承，0 回落兜底——runtime 对
	// MaxIterations<=0 视为不限次，后台子代理不能不限。
	if sub.MaxIterations <= 0 {
		sub.MaxIterations = memoryExtractMaxIterations
	}
	sub.SystemPrompt = extractPrompt
	sub.HistoryLoader = func(string) ([]message.Message, error) {
		return message.CloneMessages(history), nil
	}
	sub.subagentDisabled = true
	// 丢弃父 runtime 的 SystemPromptBuilder（其中含 memory-usage 等运行期段落，
	// 与"Memory 整链路禁用"矛盾）：子 runtime 从 SystemPrompt（extract 提示词）
	// 重建全新 builder，Memory 禁用时 memory-usage 段自然不注入。会话环境附加
	// 段同理掐断——extract 提示词是自足的，宿主按主会话生成的环境段是噪音。
	sub.SystemPromptBuilder = nil
	sub.SessionSystemPromptExtra = nil
	// 归档回调同掐断：抽取子会话独立存储，压缩归档只属于主会话，否则落孤儿归档。
	sub.CompactArchiver = nil
	// 子 runtime 的 Memory 已禁用（memoryGuard 为 nil），改挂抽取专用的严格
	// 写守卫：write/edit 只允许落本会话记忆桶内的主题 .md（PerSession 时为
	// 会话子桶，否则为桶根）。
	bucket := e.rt.memory.store.sessionBucketDir(sessionID)
	sub.memoryExtractGuard = &memoryWriteGuard{
		autoDir:         bucket,
		sandboxRoot:     e.rt.sbRoot,
		strict:          true,
		originSessionID: sessionID,
		// 票 12 置信门槛：抽取写入须带 frontmatter confidence 且达门槛
		//（门槛 off 时守卫侧自动放行）。
		minConfidence: e.rt.memory.cfg.extractMinConfidence(),
	}
	// Memory 禁用时 buildSandboxManager 不放行记忆目录，显式加入允许路径，
	// 抽取写入才能落盘。
	sub.Sandbox.AllowedPaths = append(append([]string(nil), sub.Sandbox.AllowedPaths...), bucket)
	return sub
}

// maybeStartMemoryExtraction 在回合正常完成（completed）后触发后台抽取。
// 跳过条件：Memory 未启用 / 子代理上下文 / scheduled/cron 唤醒回合 /
// 无真实用户消息（prompt 为空）。判定依据见实现报告。
func (rt *Runtime) maybeStartMemoryExtraction(sessionID, prompt string) {
	if rt == nil || rt.memory == nil || rt.memory.extractor == nil {
		return
	}
	if rt.memory.cfg.autoDerived {
		// 宿主未配置 Memory（withDefaults 从 nil 派生的默认目录）：只保留一期
		// 召回语义，不静默发起抽取子代理（模型调用 + 记忆目录写盘副作用）。
		// 宿主显式配置 Memory（含 WithMemoryOptions）即启用完整抽取链路。
		return
	}
	if rt.opts.subagentDisabled {
		return // 子 agent 永不抽取（spec §7.1 防递归）
	}
	p := strings.TrimSpace(prompt)
	if p == "" {
		return // 无真实用户消息的回合不抽取
	}
	if strings.HasPrefix(p, scheduledFirePrefix) {
		return // scheduled/cron 唤醒回合跳过
	}
	rt.memory.extractor.start(sessionID)
	// 后台整理（dreaming）与抽取共享本触发门；细化条件（冷却/节流/桶变化/
	// 锁）在 dreamOnce 内部判定，此处仅同门槛放行。
	rt.maybeStartMemoryDream(sessionID)
}

// noteSuccessfulMemoryWrite 由工具执行器在 write/edit 成功执行后调用：目标落
// 在记忆目录内则按当前会话置位防双写标志（该会话回合结束抽取时消费）。
// PerSession 模式下
// 只有落进当前会话桶的写入才算数——主对话写错位置（如桶根，PerSession 召回
// 扫不到）时不能压制抽取，由抽取子代理把内容正确落进会话桶兜底。
func (m *memoryRuntime) noteSuccessfulMemoryWrite(toolName string, params map[string]any, sessionID string) {
	if m == nil || m.guard == nil {
		return
	}
	switch canonicalToolName(toolName) {
	case "write", "edit":
	default:
		return
	}
	target, err := m.guard.resolveTarget(params)
	if err != nil {
		return
	}
	dir := m.guard.autoDir
	if m.cfg.PerSession && strings.TrimSpace(sessionID) != "" {
		dir = m.store.sessionBucketDir(sessionID)
	}
	if withinDir(dir, target) {
		m.markMemoryWriteObserved(sessionID)
	}
}

// shutdown 停掉 memory 子系统的全部后台工作（召回预取 + 抽取 + 整理）并等待
// 退出，由 Runtime.Close 调用。
func (m *memoryRuntime) shutdown() {
	if m == nil {
		return
	}
	if m.cancel != nil {
		m.cancel()
	}
	m.wg.Wait()
	if e := m.extractor; e != nil {
		// 抽取子代理可能阻塞在模型调用上：cancel 其 ctx 使其退出后再等待，
		// 保证 Close 返回时无在途抽取 goroutine。
		if e.cancel != nil {
			e.cancel()
		}
		e.wg.Wait()
	}
	if d := m.dreamer; d != nil {
		// 整理子代理同抽取：cancel 其 ctx 再等待——Close 返回后不得再有后台
		// goroutine 持续写记忆目录（否则宿主清理目录会与之竞争）。
		if d.cancel != nil {
			d.cancel()
		}
		d.wg.Wait()
	}
}
