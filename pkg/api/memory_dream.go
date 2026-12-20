package api

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	_ "embed"

	"github.com/lzq70112/agentsdk-go/pkg/message"
)

// 后台记忆整理（dreaming，comate agent/memory_dream.py + prompts/memory/dream.md
// 移植）。与抽取的分工：抽取按游标增量消化会话历史并写入记忆，整理对记忆桶
// 做全量反思——合并同主题重复文件、修正矛盾、删除过期项。
//
// 触发条件（comate 同款，"变动会话 ≥2" 适配为"桶内主题文件自上次整理后有
// 变化"）：距上次成功整理 ≥ DreamMinHours（默认 6h）；距上次尝试 ≥ 10 分钟
// （失败重试节流，comate _DREAM_SCAN_THROTTLE_SECONDS 同值）；桶内主题 .md
// ≥ 2 个（少于 2 个无可合并）；拿到桶级整理锁（跨进程互斥，陈锁 1h 抢占）。
// 整理由 fork 子代理后台执行，失败只 warn，绝不影响主回合。
const (
	memoryDreamStateFileName = ".memory_dream.json"
	memoryDreamLockFileName  = ".memory_dream.lock"
	// memoryDreamMinFiles 是发起整理的最少主题文件数：单文件无合并对象。
	memoryDreamMinFiles = 2
	// memoryDreamMaxIterations 是整理子代理的回合预算兜底（对齐抽取子代理）：
	// 预算跟随宿主配置（Options.MaxIterations），仅宿主未配置（0）时回落本值。
	memoryDreamMaxIterations = 12
	// memoryDreamTools 是整理子代理的工具白名单：与抽取同款，无 bash、无 edit
	//（记忆文件更新统一走"一次整读 → write 整文件覆盖"）。
	memoryDreamTools = "read,write,glob,grep"
	// memoryDreamLockStale 是整理锁的陈旧阈值：持锁进程崩溃后锁残留，超时
	// 允许下个整理者抢占。
	memoryDreamLockStale = time.Hour
	// memoryDreamRetryThrottle 是失败重试节流（comate 扫描节流同值 10min）：
	// LastDreamAt 只在成功后推进，无节流时持续失败的桶会在每回合末重 fork。
	memoryDreamRetryThrottle = 10 * time.Minute
)

//go:embed prompts/dream.md
var memoryDreamPromptTemplate string

// memoryDreamState 是桶内 .memory_dream.json 的落盘形态：LastDreamAt 只在
// 整理成功后推进（冷却基准）；LastAttemptAt 是失败重试节流基准。
type memoryDreamState struct {
	LastDreamAt   int64 `json:"last_dream_at"`
	LastAttemptAt int64 `json:"last_attempt_at"`
}

// memoryDreamer 与 memoryExtractor 同构：回合正常完成后经 maybeStartMemoryDream
// 触发，全局并发 1。与抽取的 pending 补跑不同，整理进行中再来的请求直接跳过
// （comate active_task 未完成即 return）——错过一轮无关紧要，下个回合末会重新
// 检查条件。
type memoryDreamer struct {
	rt *Runtime

	// once 是单次整理的执行函数（默认 dreamOnce），可替换以便测试注入。
	once func(sessionID string)

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu      sync.Mutex
	running bool
}

// bucketFile 是桶内一个主题记忆文件的极简视图。
type bucketFile struct {
	name    string
	modTime time.Time
}

// initDreamer 在 New() 完成 runtime 装配后初始化整理器（随抽取器同点初始化，
// Memory 禁用时不建）。
func (m *memoryRuntime) initDreamer(rt *Runtime) {
	if m == nil {
		return
	}
	m.dreamer = &memoryDreamer{rt: rt}
	m.dreamer.once = m.dreamer.dreamOnce
	m.dreamer.ctx, m.dreamer.cancel = context.WithCancel(context.Background())
}

// maybeStartMemoryDream 在回合正常完成后检查后台整理条件。与抽取共享触发门
// （Memory 显式启用、非子代理、非 scheduled、有真实用户消息），细化条件
// （冷却/节流/桶变化/锁）在 dreamOnce 内部判定。
func (rt *Runtime) maybeStartMemoryDream(sessionID string) {
	if rt == nil || rt.memory == nil || rt.memory.dreamer == nil {
		return
	}
	if rt.memory.cfg.autoDerived {
		return // 与抽取同门槛：宿主未显式配置 Memory 不静默发起子代理
	}
	if rt.opts.subagentDisabled {
		return // 子代理上下文不再整理（防递归）
	}
	if !rt.memory.cfg.dreamingEnabled() {
		return
	}
	rt.memory.dreamer.start(sessionID)
}

// start 空闲则起后台整理 goroutine；进行中直接跳过。
func (d *memoryDreamer) start(sessionID string) {
	if d == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.running {
		return
	}
	d.running = true
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		defer func() {
			d.mu.Lock()
			d.running = false
			d.mu.Unlock()
		}()
		d.once(sessionID)
	}()
}

// dreamOnce 执行一次整理：条件判定 → 抢锁 → fork 子代理跑 dream 提示词 →
// 成功推进 LastDreamAt。
func (d *memoryDreamer) dreamOnce(sessionID string) {
	rt := d.rt
	if rt == nil || rt.memory == nil {
		return
	}
	bucket := rt.memory.store.sessionBucketDir(sessionID)
	now := time.Now()
	state := d.loadState(bucket)
	minHours := rt.memory.cfg.dreamMinHours()
	if state.LastDreamAt > 0 && now.Sub(time.Unix(state.LastDreamAt, 0)) < minHours {
		return // 冷却期内
	}
	if state.LastAttemptAt > 0 && now.Sub(time.Unix(state.LastAttemptAt, 0)) < memoryDreamRetryThrottle {
		return // 失败重试节流
	}
	files := bucketTopicFiles(bucket)
	if len(files) < memoryDreamMinFiles {
		return // 无可合并内容；不记尝试，每回合末重查成本可忽略
	}
	if state.LastDreamAt > 0 && files[0].modTime.Unix() <= state.LastDreamAt {
		return // 上次整理以来桶无变化
	}

	release, ok := d.acquireLock(bucket)
	if !ok {
		return
	}
	defer release()

	// 先记尝试时间（失败重试节流基准），LastDreamAt 保持不变。
	d.saveState(bucket, memoryDreamState{LastDreamAt: state.LastDreamAt, LastAttemptAt: now.Unix()})

	prompt := renderMemoryDreamPrompt(bucket)
	subOpts := d.buildSubOptions(bucket, prompt)
	subSessionID := newSubSessionID(sessionID)

	subRuntime, err := New(d.ctx, subOpts)
	if err != nil {
		runtimeLogger.warnf("[api:memory-dream] create sub runtime failed session=%s: %v", sessionID, err)
		return
	}
	defer subRuntime.Close()

	if _, err := subRuntime.Run(d.ctx, Request{
		SessionID: subSessionID,
		Prompt:    prompt,
	}); err != nil {
		// 整理失败只 warn（LastDreamAt 不推进，节流后下个回合末重试）。
		runtimeLogger.warnf("[api:memory-dream] subagent run failed session=%s: %v", sessionID, err)
		return
	}
	d.saveState(bucket, memoryDreamState{LastDreamAt: now.Unix(), LastAttemptAt: now.Unix()})
	runtimeLogger.printf("[api:memory-dream] session=%s dream completed over %d memory files", sessionID, len(files))
}

// bucketTopicFiles 返回桶内主题记忆文件（按修改时间新→旧排序）。点前缀的
// 状态/锁文件与 MEMORY.md 索引（SDK 记忆模型无索引约定，写守卫亦拒绝）
// 不在整理范围。
func bucketTopicFiles(bucket string) []bucketFile {
	entries, err := os.ReadDir(bucket)
	if err != nil {
		return nil
	}
	var files []bucketFile
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || strings.HasPrefix(name, ".") || !strings.EqualFold(filepath.Ext(name), ".md") {
			continue
		}
		if strings.EqualFold(name, "MEMORY.md") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, bucketFile{name: name, modTime: info.ModTime()})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].modTime.After(files[j].modTime) })
	return files
}

// acquireLock 获取桶级整理锁（跨进程互斥）：O_EXCL 创建；已存在且未陈旧则
// 放弃本轮，陈锁（超过 stale 阈值）抢占。返回释放函数。
func (d *memoryDreamer) acquireLock(bucket string) (func(), bool) {
	lockPath := filepath.Join(bucket, memoryDreamLockFileName)
	for attempt := 0; attempt < 2; attempt++ {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_ = f.Close()
			return func() { _ = os.Remove(lockPath) }, true
		}
		if !errors.Is(err, os.ErrExist) {
			runtimeLogger.warnf("[api:memory-dream] create lock failed: %v", err)
			return nil, false
		}
		info, statErr := os.Stat(lockPath)
		if statErr != nil || time.Since(info.ModTime()) <= memoryDreamLockStale {
			return nil, false // 他人持锁且未陈旧
		}
		_ = os.Remove(lockPath) // 陈锁抢占后重试创建
	}
	return nil, false
}

// loadState 读取整理状态；文件不存在或损坏按"从未整理"处理。
func (d *memoryDreamer) loadState(bucket string) memoryDreamState {
	data, err := os.ReadFile(filepath.Join(bucket, memoryDreamStateFileName))
	if err != nil {
		return memoryDreamState{}
	}
	var s memoryDreamState
	if err := json.Unmarshal(data, &s); err != nil {
		runtimeLogger.warnf("[api:memory-dream] state file corrupted, reset: %v", err)
		return memoryDreamState{}
	}
	return s
}

// saveState 原子落盘整理状态（tmp+rename，对齐抽取游标写法）。
func (d *memoryDreamer) saveState(bucket string, s memoryDreamState) {
	statePath := filepath.Join(bucket, memoryDreamStateFileName)
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		runtimeLogger.warnf("[api:memory-dream] state marshal failed: %v", err)
		return
	}
	if err := os.MkdirAll(bucket, 0o755); err != nil {
		runtimeLogger.warnf("[api:memory-dream] state dir failed: %v", err)
		return
	}
	tmp := statePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		runtimeLogger.warnf("[api:memory-dream] state write failed: %v", err)
		return
	}
	if err := os.Rename(tmp, statePath); err != nil {
		_ = os.Remove(tmp)
		runtimeLogger.warnf("[api:memory-dream] state rename failed: %v", err)
	}
}

// buildSubOptions 为整理子代理构造自建 Options（对齐抽取子代理）：Memory 整
// 链路禁用（防递归）、工具收敛白名单、System 换 dream 提示词、无历史（整理
// 只看桶内记忆文件）、挂桶级严格写守卫并放行沙箱路径。守卫禁用溯源补写
// （noOriginStamp）：整理重写的文件可能来自桶内任意会话，触发会话 ID 不是
// 原主，无键文件宁缺勿错；已有键由 dream 提示词指引模型保留。
func (d *memoryDreamer) buildSubOptions(bucket, dreamPrompt string) Options {
	sub := d.rt.opts
	// AGENTS.md 解析缓存取父 runtime 活值（经 rt.mu 读，对齐抽取子代理）：
	// 整体值拷贝不持锁，ReloadAgentsMD 可并发更新 rt.opts.agentsMD，活值覆盖
	// 消除该字段的读写竞争；语义不变（子仍拿派发时刻的快照）。
	sub.agentsMD = d.rt.agentsMDCached()
	sub.Memory = &MemoryOptions{Enabled: boolValuePtr(false)}
	sub.EnabledBuiltinTools = strings.Split(memoryDreamTools, ",")
	// 工具彻底收敛：EnabledBuiltinTools 白名单只作用 SDK 内置工具，宿主注入的
	// CustomTools/MCP/插件工具若随 Options 整体继承，子代理会背着全套无关工具
	// 跑（生产实测 tools=72、单迭代 inputTokens 5-9 万），既放大成本又分散模型
	// 注意力。整理只需 read/write/glob/grep 四件套。
	sub.CustomTools = nil
	sub.MCPServers = nil
	sub.DisabledMCP = nil
	sub.PluginsDir = ""
	sub.Plugins = nil
	// 迭代预算跟随宿主配置（Options.MaxIterations）：宿主显式配置（>0）原样
	// 继承；未配置（0）回落固定兜底——runtime 对 MaxIterations<=0 视为不限次，
	// 后台子代理不能不限。
	if sub.MaxIterations <= 0 {
		sub.MaxIterations = memoryDreamMaxIterations
	}
	sub.SystemPrompt = dreamPrompt
	sub.HistoryLoader = func(string) ([]message.Message, error) { return nil, nil }
	sub.subagentDisabled = true
	sub.SystemPromptBuilder = nil
	// 会话环境附加段同 extract fork：dream 提示词自足，宿主环境段是噪音。
	sub.SessionSystemPromptExtra = nil
	// 归档回调同掐断：dream 子会话独立存储，压缩归档只属于主会话，否则落孤儿归档。
	sub.CompactArchiver = nil
	sub.memoryExtractGuard = &memoryWriteGuard{
		autoDir:       bucket,
		sandboxRoot:   d.rt.sbRoot,
		strict:        true,
		noOriginStamp: true,
	}
	sub.Sandbox.AllowedPaths = append(append([]string(nil), sub.Sandbox.AllowedPaths...), bucket)
	return sub
}

// renderMemoryDreamPrompt 渲染整理提示词：comate prompts/memory/dream.md 移植
// （按 SDK 桶模型删去 MEMORY.md 索引段与转录检索段），单占位符替换。
func renderMemoryDreamPrompt(bucket string) string {
	return strings.ReplaceAll(memoryDreamPromptTemplate, "{{MEMORY_DIR_PATH}}", filepath.ToSlash(bucket))
}
