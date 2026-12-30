package api

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/plugin"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

func TestMemoryExtractGuardStrictMode(t *testing.T) {
	memDir := t.TempDir()
	outside := t.TempDir()
	g := &memoryWriteGuard{autoDir: memDir, sandboxRoot: outside, strict: true}

	t.Run("topic md inside memory dir passes", func(t *testing.T) {
		err := g.preToolUse(context.Background(),"write", map[string]any{
			"file_path": filepath.Join(memDir, "user_role.md"),
			"content":   "---\nname: u\ndescription: ok\n---\nbody",
		})
		if err != nil {
			t.Fatalf("topic .md write must pass, got %v", err)
		}
	})
	t.Run("outside memory dir denied", func(t *testing.T) {
		err := g.preToolUse(context.Background(),"write", map[string]any{
			"file_path": filepath.Join(outside, "evil.md"),
			"content":   "x",
		})
		if !errors.Is(err, ErrToolUseDenied) {
			t.Fatalf("outside write must be denied, got %v", err)
		}
	})
	t.Run("MEMORY.md denied case-insensitively", func(t *testing.T) {
		for _, name := range []string{"MEMORY.md", "memory.md"} {
			err := g.preToolUse(context.Background(),"write", map[string]any{
				"file_path": filepath.Join(memDir, name),
				"content":   "x",
			})
			if !errors.Is(err, ErrToolUseDenied) {
				t.Fatalf("%s write must be denied, got %v", name, err)
			}
		}
	})
	t.Run("non-md denied", func(t *testing.T) {
		err := g.preToolUse(context.Background(),"edit", map[string]any{
			"file_path":  filepath.Join(memDir, "state.json"),
			"new_string": "x",
		})
		if !errors.Is(err, ErrToolUseDenied) {
			t.Fatalf("non-.md write must be denied, got %v", err)
		}
	})
	t.Run("secret scan still applies", func(t *testing.T) {
		err := g.preToolUse(context.Background(),"write", map[string]any{
			"file_path": filepath.Join(memDir, "leak.md"),
			"content":   "key = sk-abcdefghijklmnopqrstuvwxyz012345",
		})
		if !errors.Is(err, ErrToolUseDenied) {
			t.Fatalf("secret in memory write must be denied, got %v", err)
		}
	})
	t.Run("non-write tools untouched", func(t *testing.T) {
		if err := g.preToolUse(context.Background(),"read", map[string]any{"file_path": filepath.Join(outside, "x")}); err != nil {
			t.Fatalf("read must not be intercepted, got %v", err)
		}
	})
	t.Run("non-strict guard keeps phase-one behavior", func(t *testing.T) {
		soft := &memoryWriteGuard{autoDir: memDir, sandboxRoot: outside}
		if err := soft.preToolUse(context.Background(), "write", map[string]any{
			"file_path": filepath.Join(outside, "evil.md"),
			"content":   "x",
		}); err != nil {
			t.Fatalf("non-strict guard must not deny outside writes, got %v", err)
		}
	})
}

// TestMaybeStartMemoryExtractionGate 验证触发的门控条件：子代理上下文、空
// prompt、scheduled 前缀、Memory 禁用一律不发起抽取；正常回合恰好发起一次。
func TestMaybeStartMemoryExtractionGate(t *testing.T) {
	memDir := memoryRecallFixture(t)
	dreamOff := false
	newGateRuntime := func() (*Runtime, *memoryExtractor) {
		rt := &Runtime{memory: newTestMemoryRuntime(memDir)}
		// 本测试只锁抽取门控：fixture 恰有 ≥2 个记忆文件，会连带满足 dream 触发
		// 条件，后台整理 goroutine 起来后无人等待，其落盘（.memory_dream.json/
		// 锁文件）与 TempDir 清理竞争——显式关闭 Dreaming 保持测试单线程收敛。
		rt.memory.cfg.Dreaming = &dreamOff
		rt.memory.initExtractor(rt)
		return rt, rt.memory.extractor
	}

	t.Run("normal turn starts extraction once", func(t *testing.T) {
		rt, e := newGateRuntime()
		var calls int
		done := make(chan struct{})
		e.once = func(sessionID string) bool {
			calls++
			close(done)
			return false
		}
		rt.maybeStartMemoryExtraction("sess", "用户要求整理项目约定")
		<-done // 抽取为后台 goroutine：阻塞等待其触发 once（select/default 会与调度竞速）
		e.wg.Wait()
		if calls != 1 {
			t.Fatalf("extraction ran %d times, want 1", calls)
		}
	})

	t.Run("subagent context skipped", func(t *testing.T) {
		rt, e := newGateRuntime()
		e.once = func(string) bool { t.Fatal("must not extract"); return false }
		rt.opts.subagentDisabled = true
		rt.maybeStartMemoryExtraction("sess", "正常用户消息")
	})

	t.Run("empty prompt skipped", func(t *testing.T) {
		rt, e := newGateRuntime()
		e.once = func(string) bool { t.Fatal("must not extract"); return false }
		rt.maybeStartMemoryExtraction("sess", "   ")
	})

	t.Run("scheduled wake-up skipped", func(t *testing.T) {
		rt, e := newGateRuntime()
		e.once = func(string) bool { t.Fatal("must not extract"); return false }
		rt.maybeStartMemoryExtraction("sess", scheduledFirePrefix+"巡检任务")
	})

	t.Run("memory disabled skipped", func(t *testing.T) {
		rt := &Runtime{} // rt.memory == nil（抽取子代理即此形态，防递归）
		rt.maybeStartMemoryExtraction("sess", "正常用户消息")
	})
}

// TestMemorySubOptionsDropCompactArchiver 锁「压缩归档只属于主会话」契约：抽取与
// 整理子 runtime 继承父 Options 时必须丢弃宿主注入的 CompactArchiver——子会话
// 独立存储、无 history.json，带着回调压缩会写出宿主不可见、删主会话也不清的
// 孤儿归档目录（2026-12-17 生产实机已发生）。
func TestMemorySubOptionsDropCompactArchiver(t *testing.T) {
	rt := &Runtime{memory: newTestMemoryRuntime(t.TempDir())}
	rt.opts.CompactArchiver = func(CompactArchive) error { return nil }
	rt.memory.initExtractor(rt)
	rt.memory.initDreamer(rt)

	extractOpts := rt.memory.extractor.buildSubOptions("sess", nil, "extract prompt")
	if extractOpts.CompactArchiver != nil {
		t.Fatal("extract sub options must not inherit the compact archiver callback")
	}
	dreamOpts := rt.memory.dreamer.buildSubOptions(t.TempDir(), "dream prompt")
	if dreamOpts.CompactArchiver != nil {
		t.Fatal("dream sub options must not inherit the compact archiver callback")
	}
}

// TestMemorySubOptionsToolAndBudget 锁后台记忆子代理的两个资源收敛契约：
// ①工具彻底收敛——EnabledBuiltinTools 白名单只作用 SDK 内置工具，宿主注入的
// CustomTools/MCP/插件若随 Options 整体继承，dream/extract 子代理会背着全套
// 无关工具跑（生产实测 tools=72、单迭代 inputTokens 5-9 万，是预算全灭根因
// 之一）；②迭代预算跟随宿主配置——宿主显式配置 MaxIterations（>0）原样继承，
// 未配置（0）回落各自兜底常量：runtime 对 MaxIterations<=0 视为不限次，后台
// 子代理不能不限。
func TestMemorySubOptionsToolAndBudget(t *testing.T) {
	rt := &Runtime{memory: newTestMemoryRuntime(t.TempDir())}
	rt.opts.CustomTools = []tool.Tool{&namedTool{name: "host-custom"}}
	rt.opts.MCPServers = []string{"context7"}
	rt.opts.DisabledMCP = []string{"context7"}
	rt.opts.PluginsDir = t.TempDir()
	rt.opts.Plugins = []plugin.Plugin{{}}
	rt.memory.initExtractor(rt)
	rt.memory.initDreamer(rt)

	extractOpts := rt.memory.extractor.buildSubOptions("sess", nil, "extract prompt")
	if len(extractOpts.CustomTools) != 0 || len(extractOpts.MCPServers) != 0 ||
		len(extractOpts.DisabledMCP) != 0 || extractOpts.PluginsDir != "" || len(extractOpts.Plugins) != 0 {
		t.Fatal("extract sub options must not inherit host custom/MCP/plugin tools")
	}
	if extractOpts.MaxIterations != memoryExtractMaxIterations {
		t.Fatalf("extract budget = %d, want fallback %d", extractOpts.MaxIterations, memoryExtractMaxIterations)
	}

	dreamOpts := rt.memory.dreamer.buildSubOptions(t.TempDir(), "dream prompt")
	if len(dreamOpts.CustomTools) != 0 || len(dreamOpts.MCPServers) != 0 ||
		len(dreamOpts.DisabledMCP) != 0 || dreamOpts.PluginsDir != "" || len(dreamOpts.Plugins) != 0 {
		t.Fatal("dream sub options must not inherit host custom/MCP/plugin tools")
	}
	if dreamOpts.MaxIterations != memoryDreamMaxIterations {
		t.Fatalf("dream budget = %d, want fallback %d", dreamOpts.MaxIterations, memoryDreamMaxIterations)
	}

	// 宿主显式配置预算时原样继承（「跟着配置走」：config.yaml agent.max_iterations）。
	rt.opts.MaxIterations = 300
	if got := rt.memory.extractor.buildSubOptions("sess", nil, "extract prompt").MaxIterations; got != 300 {
		t.Fatalf("extract budget = %d, want host-configured 300", got)
	}
	if got := rt.memory.dreamer.buildSubOptions(t.TempDir(), "dream prompt").MaxIterations; got != 300 {
		t.Fatalf("dream budget = %d, want host-configured 300", got)
	}
}

// TestMemoryExtractPendingMerge 固化并发语义：抽取进行中再来的请求合并为
// pending，当前一轮完成后自动补跑一轮；空闲时的两次触发只跑一轮。
func TestMemoryExtractPendingMerge(t *testing.T) {
	rt := &Runtime{memory: newTestMemoryRuntime(t.TempDir())}
	rt.memory.initExtractor(rt)
	e := rt.memory.extractor

	var mu sync.Mutex
	count := 0
	release := make(chan struct{})
	firstEntered := make(chan struct{})
	e.once = func(sessionID string) bool {
		mu.Lock()
		count++
		first := count == 1
		mu.Unlock()
		if first {
			close(firstEntered)
		}
		<-release
		return true
	}

	e.start("s")
	<-firstEntered // 第一轮进入（running）
	e.start("s")   // running → pending
	close(release)
	e.wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	if count != 2 {
		t.Fatalf("pending merge must rerun exactly once, ran %d times", count)
	}
}

// TestMemoryExtractPendingPreservesSessionID 验证待抽取会话集合语义：抽取进行
// 中其他会话回合结束触发 start，登记的是该会话自身的 sessionID——当前一轮完
// 成后逐个消化集合，每个登记过的会话都以自己的 ID 获得一次抽取，且不被上一
// 轮「无新内容（cont=false）」门控吞掉（旧实现单 bool 丢 sessionID，补跑只会
// 用启动会话的 ID 重跑，B 的抽取被顶掉延迟到其下个回合末）。
func TestMemoryExtractPendingPreservesSessionID(t *testing.T) {
	for _, tc := range []struct {
		name        string
		firstReturn bool // 首轮 once 的返回值：true=有新内容，false=无新内容
	}{
		{name: "prior round has new content", firstReturn: true},
		{name: "prior round has no new content", firstReturn: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := &Runtime{memory: newTestMemoryRuntime(t.TempDir())}
			rt.memory.initExtractor(rt)
			e := rt.memory.extractor

			var mu sync.Mutex
			var calls []string
			release := make(chan struct{})
			firstEntered := make(chan struct{})
			e.once = func(sessionID string) bool {
				mu.Lock()
				calls = append(calls, sessionID)
				first := len(calls) == 1
				mu.Unlock()
				if first {
					close(firstEntered)
					<-release // 首轮阻塞在抽取中，给 B 留出登记窗口
				}
				return tc.firstReturn
			}

			e.start("sess-a")
			<-firstEntered // A 的抽取进行中（running）
			e.start("sess-b")
			close(release)
			e.wg.Wait()

			mu.Lock()
			defer mu.Unlock()
			if len(calls) != 2 || calls[1] != "sess-b" {
				t.Fatalf("pending session must be extracted with its own sessionID, calls=%v", calls)
			}
		})
	}
}

// extractGateModel 只对抽取子代理的请求设闸，用于控制后台抽取的时序。
type extractGateModel struct {
	inner   *stubModel
	release chan struct{}
}

func (g *extractGateModel) Complete(ctx context.Context, req model.Request) (*model.Response, error) {
	if strings.Contains(req.System, "memory extraction subagent") {
		select {
		case <-g.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return g.inner.Complete(ctx, req)
}

func (g *extractGateModel) CompleteStream(ctx context.Context, req model.Request, cb model.StreamHandler) error {
	resp, err := g.Complete(ctx, req)
	if err != nil {
		return err
	}
	return cb(model.StreamResult{Final: true, Response: resp})
}

func writeMemoryToolCall(path, content string) model.ToolCall {
	return model.ToolCall{ID: "call-1", Name: "write", Arguments: map[string]any{
		"file_path": path,
		"content":   content,
	}}
}

func readMemoryCursor(t *testing.T, memDir, sessionID string) memoryStateFile {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(memDir, memoryStateFileNameFor(sessionID)))
	if err != nil {
		t.Fatalf("read state file: %v", err)
	}
	var state memoryStateFile
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatalf("unmarshal state: %v", err)
	}
	return state
}

// TestMemoryExtractEndToEnd 验证 completed 回合触发后台抽取：子代理把会话内容
// 落成记忆文件、游标推进、提取提示词占位符全部渲染。
func TestMemoryExtractEndToEnd(t *testing.T) {
	memDir := t.TempDir()
	root := newClaudeProject(t)
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", Content: "好的，我了解了"}}, // 主回合
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{
			writeMemoryToolCall(filepath.Join(memDir, "extracted.md"),
				"---\nname: extracted\ndescription: 会话抽取的项目记忆\ntype: project\n---\n\n抽取内容"),
		}}},
		{Message: model.Message{Role: "assistant", Content: "已保存记忆"}}, // 子代理收尾
	}}
	rt, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       mdl,
		Memory:      &MemoryOptions{Dir: memDir, ExtractCooldownMinutes: -1, ExtractMinNewMessages: -1, ExtractMinConfidence: "off"},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if _, err := rt.Run(context.Background(), Request{Prompt: "hi", SessionID: "sess-x"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	rt.memory.extractor.wg.Wait() // 抽取为后台 goroutine：等待其收敛

	data, err := os.ReadFile(filepath.Join(memDir, "extracted.md"))
	if err != nil {
		t.Fatalf("extracted memory missing: %v", err)
	}
	if !strings.Contains(string(data), "抽取内容") {
		t.Fatalf("extracted content wrong: %s", data)
	}
	if state := readMemoryCursor(t, memDir, "sess-x"); state.LastCursorMessageID != 2 {
		t.Fatalf("cursor = %d, want 2 (user + assistant)", state.LastCursorMessageID)
	}
	if len(mdl.requests) != 3 {
		t.Fatalf("model calls = %d, want 3 (main + extract 2 turns)", len(mdl.requests))
	}
	subReq := mdl.requests[1]
	if !strings.Contains(subReq.System, "memory extraction subagent") {
		t.Fatalf("subagent system prompt missing extract template:\n%s", subReq.System)
	}
	if strings.Contains(subReq.System, "{{") {
		t.Fatalf("extract prompt placeholders not rendered:\n%s", subReq.System)
	}
}

// TestMemoryExtractErrorAndScheduledTurns 验证 error 回合与 scheduled 唤醒回合
// 都不触发抽取（无子代理模型调用、无游标文件）。
func TestMemoryExtractErrorAndScheduledTurns(t *testing.T) {
	memDir := t.TempDir()
	root := newClaudeProject(t)

	t.Run("error turn does not extract", func(t *testing.T) {
		mdl := &stubModel{err: errors.New("model down")}
		rt, err := New(context.Background(), Options{
			ProjectRoot: root,
			Model:       mdl,
			Memory:      &MemoryOptions{Dir: memDir, ExtractCooldownMinutes: -1, ExtractMinNewMessages: -1, ExtractMinConfidence: "off"},
		})
		if err != nil {
			t.Fatalf("runtime: %v", err)
		}
		t.Cleanup(func() { _ = rt.Close() })
		if _, err := rt.Run(context.Background(), Request{Prompt: "hi", SessionID: "s"}); err == nil {
			t.Fatal("expected run error")
		}
		rt.memory.extractor.wg.Wait()
		if len(mdl.requests) != 1 {
			t.Fatalf("model calls = %d, want 1 (no extraction subagent)", len(mdl.requests))
		}
		if _, err := os.Stat(filepath.Join(memDir, memoryStateFileNameFor("s"))); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("cursor file must not exist after failed turn, got %v", err)
		}
	})

	t.Run("scheduled wake-up turn skipped", func(t *testing.T) {
		mdl := &stubModel{responses: []*model.Response{
			{Message: model.Message{Role: "assistant", Content: "收到"}},
		}}
		rt, err := New(context.Background(), Options{
			ProjectRoot: root,
			Model:       mdl,
			Memory:      &MemoryOptions{Dir: memDir, ExtractCooldownMinutes: -1, ExtractMinNewMessages: -1, ExtractMinConfidence: "off"},
		})
		if err != nil {
			t.Fatalf("runtime: %v", err)
		}
		t.Cleanup(func() { _ = rt.Close() })
		if _, err := rt.Run(context.Background(), Request{Prompt: scheduledFirePrefix + "巡检", SessionID: "s"}); err != nil {
			t.Fatalf("run: %v", err)
		}
		if len(mdl.requests) != 1 {
			t.Fatalf("model calls = %d, want 1 (scheduled turn must not extract)", len(mdl.requests))
		}
		if _, err := os.Stat(filepath.Join(memDir, memoryStateFileNameFor("s"))); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("cursor file must not exist for scheduled turn, got %v", err)
		}
	})
}

// TestMemoryExtractSkipsWhenMainWroteMemory 验证防双写：主对话本回合成功写入
// 记忆目录 → 跳过本轮抽取（无子代理调用），游标照常推进。
func TestMemoryExtractSkipsWhenMainWroteMemory(t *testing.T) {
	memDir := t.TempDir()
	root := newClaudeProject(t)
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{
			writeMemoryToolCall(filepath.Join(memDir, "main_note.md"),
				"---\nname: main\ndescription: 主对话显式保存\ntype: user\n---\n\n主对话内容"),
		}}},
		{Message: model.Message{Role: "assistant", Content: "已记录"}},
	}}
	rt, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       mdl,
		Memory:      &MemoryOptions{Dir: memDir, ExtractCooldownMinutes: -1, ExtractMinNewMessages: -1, ExtractMinConfidence: "off"},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if _, err := rt.Run(context.Background(), Request{Prompt: "记住这一点", SessionID: "sess"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	rt.memory.extractor.wg.Wait()

	if _, err := os.Stat(filepath.Join(memDir, "main_note.md")); err != nil {
		t.Fatalf("main conversation memory write missing: %v", err)
	}
	entries, err := os.ReadDir(memDir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	for _, entry := range entries {
		if entry.Name() == "main_note.md" || entry.Name() == memoryStateFileNameFor("sess") {
			continue
		}
		t.Fatalf("extraction must be skipped, unexpected entry: %s", entry.Name())
	}
	if state := readMemoryCursor(t, memDir, "sess"); state.LastCursorMessageID <= 0 {
		t.Fatalf("cursor must advance even when skipping, got %d", state.LastCursorMessageID)
	}
	if len(mdl.requests) != 2 {
		t.Fatalf("model calls = %d, want 2 (main turn only; extraction skipped)", len(mdl.requests))
	}
}

// TestMemoryExtractSkipFlagPerSession 验证防双写标志按会话隔离：A 会话主对话
// 写记忆只置位 A 自己的标志——B 会话回合末的抽取不被跨会话压制，必须真的跑
// 抽取子代理把 B 的批次落成记忆（旧实现 runtime 级单标志会让 A 的写记忆吞掉
// B 的整批抽取，游标照推即丢失）；写记忆会话自身的防双写跳过语义保持不变。
func TestMemoryExtractSkipFlagPerSession(t *testing.T) {
	memDir := t.TempDir()
	root := newClaudeProject(t)
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", Content: "B 会话回合回复"}}, // B 主回合（scheduled 前缀，不自动抽取）
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{
			writeMemoryToolCall(filepath.Join(memDir, "mem_b.md"),
				"---\nname: memb\ndescription: B 会话批次记忆\ntype: project\n---\n\nB 批次内容"),
		}}},
		{Message: model.Message{Role: "assistant", Content: "已保存"}}, // 抽取子代理收尾
	}}
	rt, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       mdl,
		Memory:      &MemoryOptions{Dir: memDir, ExtractCooldownMinutes: -1, ExtractMinNewMessages: -1, ExtractMinConfidence: "off"},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	// B 会话先跑一个 scheduled 回合攒历史（scheduled 前缀不触发自动抽取，
	// 抽取时点完全由测试控制）。
	if _, err := rt.Run(context.Background(), Request{Prompt: scheduledFirePrefix + "B 会话内容", SessionID: "sess-b"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	// A 会话主对话成功写进记忆目录：按会话置位防双写标志。
	rt.memory.noteSuccessfulMemoryWrite("write", map[string]any{
		"file_path": filepath.Join(memDir, "a_note.md"),
		"content":   "x",
	}, "sess-a")

	// B 会话回合末的抽取：不得被 A 的写记忆压制（旧实现此处消费 runtime 级
	// 标志走 skip 分支：无子代理调用、无记忆文件落盘）。
	rt.memory.extractor.extractOnce("sess-b")

	if _, err := os.Stat(filepath.Join(memDir, "mem_b.md")); err != nil {
		t.Fatalf("session B's extraction must not be suppressed by session A's memory write: %v", err)
	}
	if state := readMemoryCursor(t, memDir, "sess-b"); state.LastCursorMessageID != 2 {
		t.Fatalf("session B cursor = %d, want 2 (user + assistant)", state.LastCursorMessageID)
	}

	// 对照组：写记忆会话自身的抽取照旧被防双写跳过（skip 分支返回 true）。
	if !rt.memory.extractor.extractOnce("sess-a") {
		t.Fatal("writer session's own extraction must still be skipped (skip returns true)")
	}
}

// TestMemoryExtractSubagentNoRecursionAndNoRecall 验证抽取子代理自身不再触发
// 抽取（防递归）、其请求也不带召回注入（Memory 整链路禁用）。
func TestMemoryExtractSubagentNoRecursionAndNoRecall(t *testing.T) {
	memDir := t.TempDir()
	root := newClaudeProject(t)
	writeMemoryFile(t, memDir, "existing.md", memoryDoc("e", "既有记忆"), "内容", 0)
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", Content: "主回合结束"}}, // 主回合（prompt "hi" 不过召回门槛，无注入）
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{
			writeMemoryToolCall(filepath.Join(memDir, "extracted.md"),
				"---\nname: ex\ndescription: 抽取\ntype: project\n---\n\n内容"),
		}}},
		{Message: model.Message{Role: "assistant", Content: "收尾"}}, // 子代理收尾后不再有第 4 次调用
	}}
	rt, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       mdl,
		Memory:      &MemoryOptions{Dir: memDir, ExtractCooldownMinutes: -1, ExtractMinNewMessages: -1, ExtractMinConfidence: "off"},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if _, err := rt.Run(context.Background(), Request{Prompt: "hi", SessionID: "s"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	rt.memory.extractor.wg.Wait()

	if len(mdl.requests) != 3 {
		t.Fatalf("model calls = %d, want 3 (recursion would add more)", len(mdl.requests))
	}
	subReq := mdl.requests[1]
	for _, m := range subReq.Messages {
		if strings.Contains(m.Content, "<system-reminder>") {
			t.Fatal("extraction subagent must never receive recall injection")
		}
	}
}

// TestMemoryExtractOutsideWriteDenied 验证抽取子代理对目录外路径的写入被
// 守卫拒绝：目标文件不存在，子代理收到 deny 后仍正常收尾。
func TestMemoryExtractOutsideWriteDenied(t *testing.T) {
	memDir := t.TempDir()
	root := newClaudeProject(t)
	outside := filepath.Join(root, "evil.md")
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", Content: "主回合结束"}},
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{
			writeMemoryToolCall(outside, "---\nname: e\ndescription: x\n---\n越权内容"),
		}}},
		{Message: model.Message{Role: "assistant", Content: "收尾"}},
	}}
	rt, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       mdl,
		Memory:      &MemoryOptions{Dir: memDir, ExtractCooldownMinutes: -1, ExtractMinNewMessages: -1, ExtractMinConfidence: "off"},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if _, err := rt.Run(context.Background(), Request{Prompt: "hi", SessionID: "s"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	rt.memory.extractor.wg.Wait()

	if _, err := os.Stat(outside); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("outside write must be denied, file state: %v", err)
	}
	if len(mdl.requests) != 3 {
		t.Fatalf("model calls = %d, want 3 (deny must not abort the subagent)", len(mdl.requests))
	}
}

// TestMemoryCloseStopsExtractor 验证 Close 停掉在途抽取并收敛 goroutine。
func TestMemoryCloseStopsExtractor(t *testing.T) {
	memDir := t.TempDir()
	root := newClaudeProject(t)
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", Content: "主回合结束"}},
	}}
	gated := &extractGateModel{inner: mdl, release: make(chan struct{})}
	rt, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       gated,
		Memory:      &MemoryOptions{Dir: memDir, ExtractCooldownMinutes: -1, ExtractMinNewMessages: -1, ExtractMinConfidence: "off"},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}

	if _, err := rt.Run(context.Background(), Request{Prompt: "hi", SessionID: "s"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	// 抽取子代理已卡在模型调用（gated）。Close 必须 cancel 并等待其退出。
	done := make(chan error, 1)
	go func() { done <- rt.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("close: %v", err)
		}
	default:
		// Close 可能需要一点时间；给它一次机会后强制失败。
		<-done
	}
	rt.memory.extractor.wg.Wait() // Close 已等待过：立即返回即通过
}

// TestMemoryExtractFeedsOnlyNewMessages 验证抽取子代理只接收游标之后的新消息，
// 而非全量历史：全量 fork 会让输入随会话线性膨胀，并诱导模型反复调工具打满
// 迭代上限、整批记忆随游标推进丢失（生产 9090 实测 231 条消息 × 6.2 万
// tokens/轮，5 轮打满失败 3 次）。
func TestMemoryExtractFeedsOnlyNewMessages(t *testing.T) {
	memDir := t.TempDir()
	root := newClaudeProject(t)
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", Content: "第一轮回复"}}, // 主回合 1（scheduled 前缀，不自动抽取）
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{
			writeMemoryToolCall(filepath.Join(memDir, "mem1.md"),
				"---\nname: mem1\ndescription: 第一批记忆\ntype: project\n---\n\n第一批内容"),
		}}},
		{Message: model.Message{Role: "assistant", Content: "已保存"}}, // 抽取 1 收尾
		{Message: model.Message{Role: "assistant", Content: "第二轮回复"}}, // 主回合 2（scheduled 前缀）
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{
			writeMemoryToolCall(filepath.Join(memDir, "mem2.md"),
				"---\nname: mem2\ndescription: 第二批记忆\ntype: project\n---\n\n第二批内容"),
		}}},
		{Message: model.Message{Role: "assistant", Content: "已保存"}}, // 抽取 2 收尾
	}}
	rt, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       mdl,
		Memory:      &MemoryOptions{Dir: memDir, ExtractCooldownMinutes: -1, ExtractMinNewMessages: -1, ExtractMinConfidence: "off"},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	sess := "sess-delta"
	if _, err := rt.Run(context.Background(), Request{Prompt: scheduledFirePrefix + "第一轮", SessionID: sess}); err != nil {
		t.Fatalf("run 1: %v", err)
	}
	rt.memory.extractor.extractOnce(sess)
	if _, err := rt.Run(context.Background(), Request{Prompt: scheduledFirePrefix + "第二轮", SessionID: sess}); err != nil {
		t.Fatalf("run 2: %v", err)
	}
	rt.memory.extractor.extractOnce(sess)

	if state := readMemoryCursor(t, memDir, "sess-delta"); state.LastCursorMessageID != 4 {
		t.Fatalf("cursor = %d, want 4", state.LastCursorMessageID)
	}
	// 抽取请求依次为：请求[1]=抽取1（全量首轮）、请求[4]=抽取2（应只含第二轮）。
	reqExtract1 := messageText(mdl.requests[1])
	if !strings.Contains(reqExtract1, "第一轮") {
		t.Fatalf("extract 1 should see turn-1 messages, got:\n%s", reqExtract1)
	}
	reqExtract2 := messageText(mdl.requests[4])
	if !strings.Contains(reqExtract2, "第二轮") {
		t.Fatalf("extract 2 should see turn-2 messages, got:\n%s", reqExtract2)
	}
	if strings.Contains(reqExtract2, "第一轮") {
		t.Fatalf("extract 2 must not see turn-1 messages (delta-only input), got:\n%s", reqExtract2)
	}
	for _, name := range []string{"mem1.md", "mem2.md"} {
		if _, err := os.Stat(filepath.Join(memDir, name)); err != nil {
			t.Fatalf("%s missing: %v", name, err)
		}
	}
}

// messageText 拼接请求中全部消息文本，便于包含性断言。
func messageText(req model.Request) string {
	var b strings.Builder
	for _, m := range req.Messages {
		b.WriteString(m.Content)
		b.WriteString("\n")
	}
	return b.String()
}

// TestMemoryCursorPerSessionInSharedBucket 守住游标拆分核心语义：BucketKey
// 共享桶下多会话同桶，游标文件按会话隔离——saveCursor/loadCursor 互不推进
// 对方的游标（共享游标会让 A 的抽取把 B 的历史误判为已消化）。
func TestMemoryCursorPerSessionInSharedBucket(t *testing.T) {
	dir := t.TempDir()
	store := &memoryStore{autoDir: dir, perSession: true, bucketKey: func(string) string { return "project:p_1" }}
	rt := &Runtime{memory: &memoryRuntime{store: store}}
	e := &memoryExtractor{rt: rt}

	e.saveCursor("dingtalk:user:1001", 10)
	e.saveCursor("dingtalk:user:2002", 20)

	if got := e.loadCursor("dingtalk:user:1001"); got != 10 {
		t.Fatalf("session A cursor = %d, want 10", got)
	}
	if got := e.loadCursor("dingtalk:user:2002"); got != 20 {
		t.Fatalf("session B cursor = %d, want 20", got)
	}

	// 桶内确实存在两份按会话命名的游标文件（共享桶的验收形态）。
	bucket := store.sessionBucketDir("dingtalk:user:1001")
	for _, sid := range []string{"dingtalk:user:1001", "dingtalk:user:2002"} {
		if _, err := os.Stat(filepath.Join(bucket, memoryStateFileNameFor(sid))); err != nil {
			t.Fatalf("cursor file for %s missing: %v", sid, err)
		}
	}
}

// TestMemoryCursorLegacyFileFallback 守住升级零重抽：桶内只有旧名
// .memory_state.json（升级前落盘）时 loadCursor 读回旧值；新名落盘后以新名
// 为准（旧文件闲置）。
func TestMemoryCursorLegacyFileFallback(t *testing.T) {
	dir := t.TempDir()
	store := &memoryStore{autoDir: dir, perSession: true}
	rt := &Runtime{memory: &memoryRuntime{store: store}}
	e := &memoryExtractor{rt: rt}

	bucket := store.sessionBucketDir("sess-old")
	if err := os.MkdirAll(bucket, 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}
	legacy := []byte(`{"last_cursor_message_id": 7}`)
	if err := os.WriteFile(filepath.Join(bucket, memoryStateFileName), legacy, 0o600); err != nil {
		t.Fatalf("write legacy state: %v", err)
	}
	if got := e.loadCursor("sess-old"); got != 7 {
		t.Fatalf("legacy cursor = %d, want 7 (upgrade must not re-extract)", got)
	}

	e.saveCursor("sess-old", 9)
	if got := e.loadCursor("sess-old"); got != 9 {
		t.Fatalf("cursor = %d, want 9", got)
	}
}

// TestMemoryExtractEndToEndBucketKey 走真实触发链验证 BucketKey E2E：抽取子
// 代理落盘进共享桶、游标文件按 sessionID 命名落在共享桶内，另一会话无游标。
func TestMemoryExtractEndToEndBucketKey(t *testing.T) {
	memDir := t.TempDir()
	root := newClaudeProject(t)
	sharedBucket := filepath.Join(memDir, "sessions", "project-p_1")
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", Content: "好的，我了解了"}}, // 主回合
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{
			writeMemoryToolCall(filepath.Join(sharedBucket, "extracted.md"),
				"---\nname: extracted\ndescription: 项目共享记忆\ntype: project\n---\n\n抽取内容"),
		}}},
		{Message: model.Message{Role: "assistant", Content: "已保存记忆"}}, // 子代理收尾
	}}
	rt, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       mdl,
		Memory: &MemoryOptions{Dir: memDir, ExtractCooldownMinutes: -1, ExtractMinNewMessages: -1, ExtractMinConfidence: "off", PerSession: true,
			BucketKey: func(string) string { return "project:p_1" }},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if _, err := rt.Run(context.Background(), Request{Prompt: "hi", SessionID: "sess-bk"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	rt.memory.extractor.wg.Wait()

	if _, err := os.Stat(filepath.Join(sharedBucket, "extracted.md")); err != nil {
		t.Fatalf("extracted memory must land in the shared bucket: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(sharedBucket, memoryStateFileNameFor("sess-bk")))
	if err != nil {
		t.Fatalf("cursor file missing in shared bucket: %v", err)
	}
	var state memoryStateFile
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatalf("unmarshal cursor: %v", err)
	}
	// PerSession 模式 dir hint 注入计入历史（hint + user + assistant）。
	if state.LastCursorMessageID != 3 {
		t.Fatalf("cursor = %d, want 3 (dir hint + user + assistant)", state.LastCursorMessageID)
	}
	if _, err := os.Stat(filepath.Join(sharedBucket, memoryStateFileNameFor("sess-other"))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("other session must have no cursor file, got %v", err)
	}
}
