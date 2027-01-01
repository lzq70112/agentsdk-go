package api

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/lzq70112/agentsdk-go/pkg/message"
)

// 召回注入的 metadata 记账键（预算与去重靠扫描历史注入项累计，键名对齐 comate）。
const (
	memoryOriginRelevantMemory = "relevant_memory"

	// memoryOriginSessionDir 是 PerSession 会话桶路径提示消息的标记值：历史
	// 去重靠扫描该标记，每会话只注入一条。
	memoryOriginSessionDir = "memory_session_dir"

	memoryMetadataOrigin     = "origin"
	memoryMetadataPaths      = "memory_paths"
	memoryMetadataTotalBytes = "memory_total_bytes"

	// memoryMetadataSessionDirPath 是会话目录提示消息里记录的当时会话桶路径
	//（ToSlash 归一）。去重按路径比对：memory_dir 迁移/配置变更后历史里的旧
	// 提示路径与当前解析桶不一致，据此补注入新提示（实机事故：迁移后长会话
	// 照旧路径写记忆，召回永远扫不到）。
	memoryMetadataSessionDirPath = "session_dir_path"
)

// memorySelector 从候选中挑出本回合要注入的记忆。一期是确定性 keyword 选择器，
// 二期将替换为 LLM 选择器（接口不变，见 spec §6.4/§7.2）。
type memorySelector interface {
	Select(query string, candidates []memoryHeader) []memoryHeader
}

// keywordSelector 按回合文本与 description 的分词重叠打分：CJK 2-gram +
// 英文小写词；取分 >0 的前 5 条，分数并列按 mtime 新者优先。
type keywordSelector struct{}

func (keywordSelector) Select(query string, candidates []memoryHeader) []memoryHeader {
	queryTokens := memoryQueryTokens(query)
	if len(queryTokens) == 0 {
		return nil
	}
	type scored struct {
		header memoryHeader
		score  int
	}
	var hits []scored
	for _, c := range candidates {
		if s := memoryOverlapScore(queryTokens, c.Description); s > 0 {
			hits = append(hits, scored{header: c, score: s})
		}
	}
	if len(hits) == 0 {
		return nil
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		if !hits[i].header.ModTime.Equal(hits[j].header.ModTime) {
			return hits[i].header.ModTime.After(hits[j].header.ModTime)
		}
		return hits[i].header.Filename < hits[j].header.Filename
	})
	if len(hits) > memoryMaxSelected {
		hits = hits[:memoryMaxSelected]
	}
	out := make([]memoryHeader, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.header)
	}
	return out
}

// memoryQueryTokens 分词：连续 CJK 字符切成相邻 2-gram，其余连续字母数字
// 归一为小写词。
func memoryQueryTokens(text string) map[string]struct{} {
	tokens := map[string]struct{}{}
	var cjkRun []rune
	var wordRun []rune
	flushWord := func() {
		if len(wordRun) > 0 {
			tokens[string(wordRun)] = struct{}{}
			wordRun = wordRun[:0]
		}
	}
	flushCJK := func() {
		for i := 0; i+1 < len(cjkRun); i++ {
			tokens[string(cjkRun[i:i+2])] = struct{}{}
		}
		cjkRun = cjkRun[:0]
	}
	for _, r := range strings.ToLower(text) {
		switch {
		case unicode.Is(unicode.Han, r):
			flushWord()
			cjkRun = append(cjkRun, r)
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			flushCJK()
			wordRun = append(wordRun, r)
		default:
			flushWord()
			flushCJK()
		}
	}
	flushWord()
	flushCJK()
	return tokens
}

func memoryOverlapScore(queryTokens map[string]struct{}, description string) int {
	score := 0
	for token := range memoryQueryTokens(description) {
		if _, ok := queryTokens[token]; ok {
			score++
		}
	}
	return score
}

// memoryRuntime 是主 runtime 持有的记忆子系统装配（Memory 禁用时为 nil）。
type memoryRuntime struct {
	cfg       MemoryOptions
	store     *memoryStore
	selector  memorySelector
	guard     *memoryWriteGuard
	extractor *memoryExtractor
	dreamer   *memoryDreamer

	// writeObservedMu/writeObserved 是防双写标志的按会话存储：某会话主对话自
	// 游标以来有成功的记忆目录写入（工具执行器按会话置位，该会话回合结束抽取
	// 时消费清零）。共享桶下多会话同桶，标志必须按会话隔离——runtime 级单标志
	// 会让 A 会话的写记忆错误压制 B 会话的抽取（B 该批消息整批丢失）；跨会话
	// 的内容重复由抽取子代理的既有记忆清单（buildMemoryManifest）兜底。
	writeObservedMu sync.Mutex
	writeObserved   map[string]struct{}

	// recallMu/recallJob 是 llmSelector 异步召回的单槽任务：beginMemoryRecall
	// 放入，consumeMemoryRecall 在首次模型调用前 try-consume。
	recallMu  sync.Mutex
	recallJob *memoryRecallJob

	// recallReuse 是 llmSelector 召回降频的会话级沿用缓存（recallMu 保护）：
	// 一次 LLM 选择结果在会话内沿用 memoryRecallReuseTurns 条合格消息，避免
	// 连续对话每条消息都打一次选择小模型。条目只含文件名列表，不逐出（IM
	// 会话量级下内存可忽略，进程退出即释放）。
	recallReuse map[string]*memoryRecallReuse

	// ctx/cancel/wg 管理本子系统全部后台 goroutine（异步召回 + 抽取），
	// shutdown 等待退出。
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// markMemoryWriteObserved 置位指定会话的防双写标志（map 懒初始化，零值可用）。
func (m *memoryRuntime) markMemoryWriteObserved(sessionID string) {
	m.writeObservedMu.Lock()
	defer m.writeObservedMu.Unlock()
	if m.writeObserved == nil {
		m.writeObserved = map[string]struct{}{}
	}
	m.writeObserved[sessionID] = struct{}{}
}

// consumeMemoryWriteObserved 消费并清零指定会话的防双写标志，返回该会话是否
// 置位过。只动本会话的条目，其他会话的置位不受影响。
func (m *memoryRuntime) consumeMemoryWriteObserved(sessionID string) bool {
	m.writeObservedMu.Lock()
	defer m.writeObservedMu.Unlock()
	if _, ok := m.writeObserved[sessionID]; !ok {
		return false
	}
	delete(m.writeObserved, sessionID)
	return true
}

// memoryRecallReuseTurns 是一次 LLM 召回选择结果在同会话内的沿用回合数（含
// 产生它的那条合格消息）：每会话首次合格消息发起选择，其后沿用同一结果直到
// 计数耗尽再重新选择——连续对话的选择小模型调用数从「每条消息一次」降为约
// 「每 memoryRecallReuseTurns 条一次」（10 条消息 ≤ 2 次，验收 ≤ 3 次）。
// 失效条件刻意取最简的固定条数，不做时间窗与主题切换检测（票
// 2026-12-20-runtime-efficiency-04「取实现最简者」）。选择结果包括「无相关
// 记忆」（空选择），同样沿用——选择模型故障/无记忆时不会每条消息重试空转。
const memoryRecallReuseTurns = 5

// memoryRecallReuse 是一个会话的召回沿用状态。
type memoryRecallReuse struct {
	selected []memoryHeader // 最近一次 LLM 选择的记忆（沿用期内固定）
	turns    int            // 已服务（含产生它的那条）的合格消息数
}

// memoryRecallJob 是一次异步召回的完整上下文：sessionID 标记归属会话（消费
// 侧校验防跨会话串扰）；未就绪时保留槽中由同会话下一条消息续用，不作废。
type memoryRecallJob struct {
	sessionID   string
	requestID   string
	candidates  []memoryHeader
	recentTools string
	done        chan struct{}
	selected    []memoryHeader
}

// newMemoryRuntime 在 New() 装配：确保记忆目录存在（提示词承诺"目录已存在，
// 直接写入"），并对齐沙箱的 symlink 解析口径。选择器：宿主为 SelectorTier
// 配置了池模型时用 LLM 选择器，否则用一期 keywordSelector。
func newMemoryRuntime(opts Options, sandboxRoot string) *memoryRuntime {
	if opts.Memory == nil || !opts.Memory.enabled() {
		return nil
	}
	dir := strings.TrimSpace(opts.Memory.Dir)
	if dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		runtimeLogger.warnf("[api:memory] mkdir %s failed, auto memory disabled: %v", dir, err)
		return nil
	}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil && strings.TrimSpace(resolved) != "" {
		dir = resolved
	}

	cfg := *opts.Memory
	cfg.Dir = dir
	extraDirs := make([]string, 0, len(cfg.ExtraDirs))
	for _, extra := range cfg.ExtraDirs {
		extra = strings.TrimSpace(extra)
		if extra == "" {
			continue
		}
		if abs, err := filepathAbs(extra); err == nil {
			extra = abs
		}
		extraDirs = append(extraDirs, extra)
	}
	cfg.ExtraDirs = extraDirs

	selector := memorySelector(keywordSelector{})
	if ls := newLLMSelector(opts); ls != nil {
		selector = ls
	}

	ctx, cancel := context.WithCancel(context.Background())
	return &memoryRuntime{
		cfg:         cfg,
		store:       &memoryStore{autoDir: dir, extraDirs: extraDirs, perSession: cfg.PerSession, bucketKey: cfg.BucketKey},
		selector:    selector,
		recallReuse: map[string]*memoryRecallReuse{},
		guard: &memoryWriteGuard{
			autoDir:     dir,
			extraDirs:   extraDirs,
			sandboxRoot: sandboxRoot,
		},
		ctx:    ctx,
		cancel: cancel,
	}
}

// newMemoryBucketDirResolver 构造 memory_review 工具的桶目录解析闭包：
// New() 时以 opts.Memory 快照判断可用性（禁用/无目录即 nil，工具不注册），
// Execute 时才解析——此时会话 ID 已随 ctx 注入，PerSession 桶按当前会话派生，
// 多用户 IM 下各会话只梳理自己的记忆。与 newMemoryRuntime 同款启用判断。
func newMemoryBucketDirResolver(opts Options) func(context.Context) (string, error) {
	mem := opts.Memory
	if mem == nil || !mem.enabled() || strings.TrimSpace(mem.Dir) == "" {
		return nil
	}
	dir := strings.TrimSpace(mem.Dir)
	perSession := mem.PerSession
	bucketKey := mem.BucketKey
	return func(ctx context.Context) (string, error) {
		sessionID, ok := ToolSessionIDFromContext(ctx)
		if !ok || strings.TrimSpace(sessionID) == "" {
			return "", errors.New("memory review: no session id in context")
		}
		return (&memoryStore{autoDir: dir, perSession: perSession, bucketKey: bucketKey}).sessionBucketDir(sessionID), nil
	}
}

// memoryQueryGate 回合门槛：文本 CJK ≥4 字符通过；否则需 >1 个空白分词。
// 单词短句（"继续"、"ok"）不值得召回。
func memoryQueryGate(text string) bool {
	if text == "" {
		return false
	}
	cjk := 0
	for _, r := range text {
		if unicode.Is(unicode.Han, r) {
			cjk++
		}
	}
	if cjk >= 4 {
		return true
	}
	return len(strings.Fields(text)) > 1
}

// memoryAgeDays 计算 mtime 的天龄（对齐 comate：UTC 秒差整除 86400，负值归 0）。
func memoryAgeDays(mtime, now time.Time) int {
	d := now.Sub(mtime)
	if d <= 0 {
		return 0
	}
	days := int(d / (24 * time.Hour))
	if days < 0 {
		return 0
	}
	return days
}

// memoryFreshnessWarning 新鲜度警示（comate memory_runtime.py 逐字移植，
// 文案一个字符都不能改）。
func memoryFreshnessWarning(ageDays int) string {
	return fmt.Sprintf("This memory is %d days old. Memories are point-in-time observations, not live state — claims about code behavior or file:line citations may be outdated. Verify against current code before asserting as fact.", ageDays)
}

// memoryFreshnessLabel 每条记忆的来源标签行。
func memoryFreshnessLabel(source memorySourceKind, ageDays int) string {
	if source == memorySourceExtra {
		return "User-authored knowledge (always applies)"
	}
	switch {
	case ageDays <= 0:
		return "Memory (saved today)"
	case ageDays == 1:
		return "Memory (saved yesterday)"
	default:
		return fmt.Sprintf("Memory (saved %d days ago)", ageDays)
	}
}

// surfacedMemory 是一条待注入的记忆（元数据 + 截断后内容）。
type surfacedMemory struct {
	header  memoryHeader
	content string
}

func (m surfacedMemory) render(now time.Time) string {
	age := memoryAgeDays(m.header.ModTime, now)
	header := fmt.Sprintf("%s: %s", memoryFreshnessLabel(m.header.Source, age), filepath.ToSlash(m.header.Path))
	if m.header.Source == memorySourceAuto && age >= memoryFreshnessThresholdDays {
		header = memoryFreshnessWarning(age) + "\n\n" + header
	}
	return header + "\n\n" + m.content
}

// renderMemoryInjection 渲染合成 user 消息正文（对齐 comate 包裹格式）。
func renderMemoryInjection(entries []surfacedMemory, now time.Time) string {
	parts := make([]string, 0, len(entries))
	for _, e := range entries {
		parts = append(parts, e.render(now))
	}
	return "<system-reminder>\nRelevant memory surfaced for this turn:\n\n" +
		strings.Join(parts, "\n\n") + "\n</system-reminder>"
}

// memorySessionUsage 扫描历史中既有注入项的 metadata：返回已注入文件集合
// （去重）与累计注入字节数（预算）。兼容 JSON 恢复历史的数值类型。
func memorySessionUsage(msgs []message.Message) (surfaced map[string]struct{}, consumed int) {
	surfaced = map[string]struct{}{}
	for _, m := range msgs {
		if m.Metadata == nil {
			continue
		}
		if origin, ok := m.Metadata[memoryMetadataOrigin].(string); !ok || origin != memoryOriginRelevantMemory {
			continue
		}
		if paths, ok := m.Metadata[memoryMetadataPaths].(string); ok {
			for _, p := range strings.Split(paths, "|") {
				if p != "" {
					surfaced[p] = struct{}{}
				}
			}
		}
		consumed += asMetadataInt(m.Metadata[memoryMetadataTotalBytes])
	}
	return surfaced, consumed
}

func asMetadataInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	default:
		return 0
	}
}

// beginMemoryRecall 在用户消息落盘后、本回合首次模型调用前启动召回。直接向
// prep.history 追加合成 user 消息（不走 Runtime.Inject——DEFER 队列回合末才
// drain，会晚一回合）。合成标记沿用 SDK 现有机制获得压缩豁免。
//
// keywordSelector 保持一期同步语义（Select 后立即注入）；llmSelector 走异步
// 预取：goroutine 里做模型选择，consumeMemoryRecall 在首次模型调用前
// try-consume——未就绪保留槽中由同会话下一条消息续用（comate consume_ready
// 语义 + 预取续用），选择结果并按 memoryRecallReuseTurns 在会话内沿用降频。
func (rt *Runtime) beginMemoryRecall(prep *preparedRun) {
	if rt == nil || rt.memory == nil {
		return
	}
	if rt.opts.subagentDisabled {
		return // 子 agent 上下文跳过（spec §6.1）
	}
	query := strings.TrimSpace(prep.prompt)
	if !memoryQueryGate(query) {
		return
	}

	surfaced, consumed := memorySessionUsage(prep.history.All())
	if consumed >= memorySessionBudgetBytes {
		return
	}
	// PerSession 模式下只扫当前会话的桶（多用户 IM 场景防记忆串扰）；
	// 全局桶模式下 sessionID 被忽略，行为与历史一致。
	sessionID := strings.TrimSpace(prep.normalized.SessionID)
	candidates := filterSurfacedMemories(rt.memory.store.scan(sessionID), surfaced)
	if len(candidates) == 0 {
		return
	}

	if llm, ok := rt.memory.selector.(memoryLLMSelector); ok {
		rt.beginLLMRecall(prep, llm, query, surfaced, candidates, consumed)
		return
	}
	selected := rt.memory.selector.Select(query, candidates)
	if len(selected) == 0 {
		return
	}
	rt.appendRecallInjection(prep, selected, consumed, time.Now())
}

// beginLLMRecall 是 llmSelector 召回的入口，按序尝试三条路径：
//  1. 会话沿用缓存未耗尽 → 用缓存的选择结果按当下去重/预算注入，不发选择
//     调用（降频：一次选择服务 memoryRecallReuseTurns 条合格消息）；
//  2. 槽中有本会话未消费的预取 → 不发新调用（会覆盖作废它），等其就绪由
//     consumeMemoryRecall 续用；
//  3. 否则发起新的异步预取。
func (rt *Runtime) beginLLMRecall(prep *preparedRun, llm memoryLLMSelector, query string, surfaced map[string]struct{}, candidates []memoryHeader, consumed int) {
	sessionID := strings.TrimSpace(prep.normalized.SessionID)
	rt.memory.recallMu.Lock()
	reuse := rt.memory.recallReuse[sessionID]
	// 票 19 / B-DEF-21：额度消耗延迟到「选择结果可用」确认之后——先探查
	// filterSurfacedMemories 结果，全滤空（本回合无可注入记忆）时不动 turns
	// 也不删缓存条目。否则每次全滤空回合都在烧沿用期，一次选择服务
	// memoryRecallReuseTurns 条**合格**消息的降频意图名存实亡。
	if reuse != nil && len(filterSurfacedMemories(reuse.selected, surfaced)) == 0 {
		rt.memory.recallMu.Unlock()
		return
	}
	if reuse != nil {
		reuse.turns++
		if reuse.turns >= memoryRecallReuseTurns {
			// 沿用耗尽：本条消息仍由该结果服务，删除条目让下一条重新选择。
			delete(rt.memory.recallReuse, sessionID)
		}
	}
	ownPending := rt.memory.recallJob != nil && rt.memory.recallJob.sessionID == sessionID
	rt.memory.recallMu.Unlock()

	if reuse != nil {
		selected := filterSurfacedMemories(reuse.selected, surfaced)
		if len(selected) > 0 {
			rt.appendRecallInjection(prep, selected, consumed, time.Now())
		}
		return
	}
	if ownPending {
		return
	}
	rt.beginAsyncRecall(prep, llm, query, candidates)
}

// beginAsyncRecall 为 llmSelector 发起预取 goroutine：单槽存放任务，goroutine
// 完成后关闭 done。结果由本回合的 consumeMemoryRecall 消费；未就绪保留槽中
// 由同会话下一条消息续用，跨会话被新预取覆盖时作废。
func (rt *Runtime) beginAsyncRecall(prep *preparedRun, llm memoryLLMSelector, query string, candidates []memoryHeader) {
	job := &memoryRecallJob{
		sessionID:   strings.TrimSpace(prep.normalized.SessionID),
		requestID:   strings.TrimSpace(prep.normalized.RequestID),
		candidates:  candidates,
		recentTools: memoryRecentToolsSection(collectRecentToolNames(prep.history.All(), memoryRecentToolsLimit)),
		done:        make(chan struct{}),
	}
	rt.memory.recallMu.Lock()
	rt.memory.recallJob = job
	rt.memory.recallMu.Unlock()
	rt.memory.wg.Add(1)
	go func() {
		defer rt.memory.wg.Done()
		job.selected = llm.SelectMemory(rt.memory.ctx, query, candidates, job.recentTools)
		close(job.done)
	}()
}

// consumeMemoryRecall 在本回合首次模型调用前尝试消费异步召回：就绪则注入并
// 写入会话沿用缓存；未就绪则保留在槽中（不作废），由同会话下一条消息续用
// （绝不阻塞、绝不晚到本回合）。只消费本会话的任务，其他会话的留在槽内由
// 归属方消费或被新预取覆盖作废。
func (rt *Runtime) consumeMemoryRecall(prep *preparedRun) {
	if rt == nil || rt.memory == nil {
		return
	}
	sessionID := strings.TrimSpace(prep.normalized.SessionID)
	rt.memory.recallMu.Lock()
	job := rt.memory.recallJob
	if job != nil && job.sessionID != sessionID {
		job = nil // 归属其他会话：不动槽，互不串扰
	}
	if job != nil {
		rt.memory.recallJob = nil
	}
	rt.memory.recallMu.Unlock()
	if job == nil {
		return
	}
	select {
	case <-job.done:
	default:
		// 未就绪：放回槽中供同会话下一条消息续用（已花的调用不白烧），
		// 本回合放弃注入。槽已被其他会话的预取覆盖时不放回。
		rt.memory.recallMu.Lock()
		if rt.memory.recallJob == nil {
			rt.memory.recallJob = job
		}
		rt.memory.recallMu.Unlock()
		runtimeLogger.printf("[api:memory] llm recall not ready, retained for next turn session=%s", job.sessionID)
		return
	}
	rt.rememberRecallReuse(sessionID, job.selected)
	if len(job.selected) == 0 {
		return
	}
	// 注入按当下历史重算去重与预算：沿用/续用的选择结果不重复注入已 surface
	// 过的记忆，也不突破会话预算。
	surfaced, consumed := memorySessionUsage(prep.history.All())
	selected := filterSurfacedMemories(job.selected, surfaced)
	if len(selected) == 0 {
		return
	}
	runtimeLogger.printf("[api:memory] llm recall consumed session=%s paths=%d", sessionID, len(selected))
	rt.appendRecallInjection(prep, selected, consumed, time.Now())
}

// rememberRecallReuse 把一次 LLM 选择结果写入会话沿用缓存（turns=1 表示产生
// 它的那条消息已由这次选择服务）。
func (rt *Runtime) rememberRecallReuse(sessionID string, selected []memoryHeader) {
	rt.memory.recallMu.Lock()
	if rt.memory.recallReuse == nil {
		rt.memory.recallReuse = map[string]*memoryRecallReuse{}
	}
	rt.memory.recallReuse[sessionID] = &memoryRecallReuse{selected: selected, turns: 1}
	rt.memory.recallMu.Unlock()
}

// injectMemoryDirHint 在 PerSession 模式下向会话历史注入一条"本会话记忆目录"
// 提示（合成 user 消息，带压缩豁免标记）。去重按路径比对：历史提示记录的桶
// 路径与当前解析的一致才跳过——memory_dir 迁移/配置变更后旧提示（压缩豁免）
// 仍留在历史里，按路径去重才能补注入新路径；旧格式提示无路径元数据，一律视
// 为过期补注入（实机事故：迁移后长会话照旧路径写记忆，召回永远扫不到）。
// 常驻 memory-usage 提示在 PerSession 下不可用（路径无法按会话派生），没有这
// 条提示主对话只能凭旧上下文猜路径，会把用户要求记住的信息写到桶根等本会话
// 召回扫不到的位置，且防双写会连带压制抽取兜底。
func (rt *Runtime) injectMemoryDirHint(prep *preparedRun) {
	if rt == nil || rt.memory == nil || !rt.memory.cfg.PerSession {
		return
	}
	if rt.opts.subagentDisabled {
		return
	}
	sessionID := strings.TrimSpace(prep.normalized.SessionID)
	if sessionID == "" {
		return
	}
	bucket := filepath.ToSlash(rt.memory.store.sessionBucketDir(sessionID))
	stale := false
	for _, m := range prep.history.All() {
		if m.Metadata == nil {
			continue
		}
		if origin, _ := m.Metadata[memoryMetadataOrigin].(string); origin != memoryOriginSessionDir {
			continue
		}
		if prev, _ := m.Metadata[memoryMetadataSessionDirPath].(string); prev == bucket {
			return
		}
		stale = true
	}
	content := "<system-reminder>\nMemory directory for this session: " + bucket +
		"\nWhen the user asks you to remember something, write it as a topic .md file (frontmatter: name/description/type) in this directory. " +
		"Memories outside this directory are not surfaced for this session."
	if stale {
		content += "\nThis supersedes any earlier memory directory hint in this conversation."
	}
	content += "\n</system-reminder>"
	prep.history.Append(message.Message{
		Role:    "user",
		Content: content,
		Metadata: map[string]any{
			metadataTimestamp:            time.Now().UnixMilli(),
			metadataSynthetic:            true,
			metadataSyntheticKey:         memoryOriginSessionDir,
			memoryMetadataOrigin:         memoryOriginSessionDir,
			memoryMetadataSessionDirPath: bucket,
		},
	})
	pruneSyntheticInjections(prep.history)
}

// appendRecallInjection 把选中的记忆按预算逐条 surface 并追加合成 user 消息；
// 预算放不下的整条放弃（comate 同款 break 语义）。
func (rt *Runtime) appendRecallInjection(prep *preparedRun, selected []memoryHeader, consumed int, now time.Time) {
	remaining := memorySessionBudgetBytes - consumed
	entries := make([]surfacedMemory, 0, len(selected))
	var paths []string
	total := 0
	for _, h := range selected {
		content, _, err := surfaceMemoryDocument(h.Path, filepath.ToSlash(h.Path))
		if err != nil {
			runtimeLogger.warnf("[api:memory] surface %s failed: %v", h.Path, err)
			continue
		}
		entry := surfacedMemory{header: h, content: content}
		size := len(entry.render(now))
		if total+size > remaining {
			break // 预算放不下的整条放弃（comate 同款 break 语义）
		}
		entries = append(entries, entry)
		paths = append(paths, filepath.ToSlash(h.Path))
		total += size
	}
	if len(entries) == 0 {
		return
	}

	prep.history.Append(message.Message{
		Role:    "user",
		Content: renderMemoryInjection(entries, now),
		Metadata: map[string]any{
			metadataTimestamp:        now.UnixMilli(),
			metadataSynthetic:        true,
			metadataSyntheticKey:     memoryOriginRelevantMemory,
			memoryMetadataOrigin:     memoryOriginRelevantMemory,
			memoryMetadataPaths:      strings.Join(paths, "|"),
			memoryMetadataTotalBytes: total,
		},
	})
	pruneSyntheticInjections(prep.history)
}

func filterSurfacedMemories(headers []memoryHeader, surfaced map[string]struct{}) []memoryHeader {
	if len(surfaced) == 0 {
		return headers
	}
	out := make([]memoryHeader, 0, len(headers))
	for _, h := range headers {
		if _, ok := surfaced[filepath.ToSlash(h.Path)]; ok {
			continue
		}
		out = append(out, h)
	}
	return out
}

// MemoryReviewList 返回会话记忆文件的清单文本与注入预算余量（宿主 /memory
// 执行体，票 15 ⑤）：与 memory_review 同源的扫描能力（store.scan 解析
// frontmatter），一行一条「类型 文件名: 描述」；Memory 禁用或桶内无有效记忆
// 文件时 ok=false。预算 = memorySessionBudgetBytes（60000B）的会话已注入量。
func (rt *Runtime) MemoryReviewList(sessionID string) (list string, budgetBytes int, ok bool) {
	if rt == nil || rt.memory == nil || rt.memory.store == nil {
		return "", 0, false
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return "", 0, false
	}
	headers := rt.memory.store.scan(sessionID)
	if len(headers) == 0 {
		return "", memorySessionBudgetBytes, false
	}
	lines := make([]string, 0, len(headers))
	for _, h := range headers {
		lines = append(lines, fmt.Sprintf("- [%s] %s: %s", h.Type, h.Filename, h.Description))
	}
	return strings.Join(lines, "\n"), memorySessionBudgetBytes, true
}
