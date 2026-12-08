package api

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/model"
)

// dreamBucket 在 PerSession 记忆目录下构造指定会话的桶并写入主题文件与状态。
// 返回桶路径；fileModAge 指定主题文件的 mtime 距今时长（测试可控"桶是否变化"）。
func dreamBucket(t *testing.T, memDir, sessionID string, fileModAge time.Duration, names ...string) string {
	t.Helper()
	bucket := filepath.Join(memDir, "sessions", sessionID)
	if err := os.MkdirAll(bucket, 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}
	mod := time.Now().Add(-fileModAge)
	for _, name := range names {
		path := filepath.Join(bucket, name)
		content := "---\nname: " + strings.TrimSuffix(name, ".md") + "\ndescription: 测试记忆\ntype: project\n---\n\n内容"
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		if err := os.Chtimes(path, mod, mod); err != nil {
			t.Fatalf("chtimes %s: %v", name, err)
		}
	}
	return bucket
}

func writeDreamState(t *testing.T, bucket string, s memoryDreamState) {
	t.Helper()
	data, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal dream state: %v", err)
	}
	if err := os.WriteFile(filepath.Join(bucket, memoryDreamStateFileName), data, 0o600); err != nil {
		t.Fatalf("write dream state: %v", err)
	}
}

// writeMemoryState 预置抽取游标（dream 测试用它让抽取无新消息可抽而跳过，
// 避免与整理并发争用 stubModel 的请求记录）。
func writeMemoryState(t *testing.T, bucket, sessionID string, s memoryStateFile) {
	t.Helper()
	data, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal memory state: %v", err)
	}
	if err := os.WriteFile(filepath.Join(bucket, memoryStateFileNameFor(sessionID)), data, 0o600); err != nil {
		t.Fatalf("write memory state: %v", err)
	}
}

func readDreamState(t *testing.T, bucket string) memoryDreamState {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(bucket, memoryDreamStateFileName))
	if err != nil {
		t.Fatalf("read dream state: %v", err)
	}
	var s memoryDreamState
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatalf("unmarshal dream state: %v", err)
	}
	return s
}

// TestMemoryDreamEndToEnd 走真实触发链：回合完成 → maybeStartMemoryExtraction
// → 整理子代理 fork → LastDreamAt 推进、提示词渲染正确。抽取经预置游标跳过，
// 保证模型调用序列确定（主回合 + 整理子代理）。
func TestMemoryDreamEndToEnd(t *testing.T) {
	memDir := t.TempDir()
	root := newClaudeProject(t)
	sessionID := "sess-dream"
	bucket := dreamBucket(t, memDir, sessionID, 2*time.Hour, "alpha.md", "beta.md")
	writeDreamState(t, bucket, memoryDreamState{LastDreamAt: time.Now().Add(-7 * time.Hour).Unix()})
	// 预置抽取游标为大数：extractOnce 检测游标超前历史即收敛并跳过（无新
	// 消息可抽），抽取不 fork，避免与整理并发争用 stubModel 的请求记录；
	// 用大数而非精确值，与记忆提示注入是否计入历史解耦。
	writeMemoryState(t, bucket, sessionID, memoryStateFile{LastCursorMessageID: 999})

	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", Content: "主回合回复"}},
		{Message: model.Message{Role: "assistant", Content: "已合并重复记忆"}},
	}}
	rt, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       mdl,
		Memory:      &MemoryOptions{Dir: memDir, PerSession: true},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if _, err := rt.Run(context.Background(), Request{Prompt: "hi", SessionID: sessionID}); err != nil {
		t.Fatalf("run: %v", err)
	}
	rt.memory.extractor.wg.Wait()
	rt.memory.dreamer.wg.Wait()

	state := readDreamState(t, bucket)
	if state.LastDreamAt <= time.Now().Add(-time.Minute).Unix() {
		t.Fatalf("last_dream_at 未推进: %d", state.LastDreamAt)
	}
	if len(mdl.requests) != 2 {
		t.Fatalf("model calls = %d, want 2 (main + dream)", len(mdl.requests))
	}
	subReq := mdl.requests[1]
	if !strings.Contains(subReq.System, "Dream: Memory Consolidation") {
		t.Fatalf("dream prompt missing:\n%s", subReq.System)
	}
	if !strings.Contains(subReq.System, filepath.ToSlash(bucket)) {
		t.Fatalf("dream prompt 未渲染桶路径:\n%s", subReq.System)
	}
	if strings.Contains(subReq.System, "{{MEMORY_DIR_PATH}}") {
		t.Fatalf("dream prompt 占位符未替换:\n%s", subReq.System)
	}
}

// TestMemoryDreamGating 守住四道条件闸与开关：冷却期内 / 失败重试节流内 /
// 主题文件不足 / 桶自上次整理后无变化 / Dreaming 显式关闭，均不 fork 子代理。
func TestMemoryDreamGating(t *testing.T) {
	cases := []struct {
		name    string
		files   []string
		fileAge time.Duration
		state   memoryDreamState
		dream   *bool // nil = 默认开
	}{
		{name: "冷却期内不整理", files: []string{"a.md", "b.md"}, fileAge: time.Hour,
			state: memoryDreamState{LastDreamAt: time.Now().Add(-time.Hour).Unix()}},
		{name: "失败重试节流内不整理", files: []string{"a.md", "b.md"}, fileAge: 2 * time.Hour,
			state: memoryDreamState{LastDreamAt: time.Now().Add(-7 * time.Hour).Unix(), LastAttemptAt: time.Now().Add(-5 * time.Minute).Unix()}},
		{name: "单文件无可合并", files: []string{"a.md"}, fileAge: 2 * time.Hour,
			state: memoryDreamState{LastDreamAt: time.Now().Add(-7 * time.Hour).Unix()}},
		{name: "桶无变化不整理", files: []string{"a.md", "b.md"}, fileAge: 8 * time.Hour,
			state: memoryDreamState{LastDreamAt: time.Now().Add(-7 * time.Hour).Unix()}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memDir := t.TempDir()
			root := newClaudeProject(t)
			bucket := dreamBucket(t, memDir, "sess-gate", tc.fileAge, tc.files...)
			writeDreamState(t, bucket, tc.state)

			mdl := &stubModel{responses: []*model.Response{
				{Message: model.Message{Role: "assistant", Content: "整理完成"}},
			}}
			rt, err := New(context.Background(), Options{
				ProjectRoot: root,
				Model:       mdl,
				Memory:      &MemoryOptions{Dir: memDir, PerSession: true, Dreaming: tc.dream},
			})
			if err != nil {
				t.Fatalf("runtime: %v", err)
			}
			t.Cleanup(func() { _ = rt.Close() })

			rt.memory.dreamer.dreamOnce("sess-gate")
			if len(mdl.requests) != 0 {
				t.Fatalf("条件不满足时不应 fork 整理子代理，实际 model calls = %d", len(mdl.requests))
			}
		})
	}

	t.Run("Dreaming 显式关闭时入口直接返回", func(t *testing.T) {
		memDir := t.TempDir()
		root := newClaudeProject(t)
		bucket := dreamBucket(t, memDir, "sess-off", 2*time.Hour, "a.md", "b.md")
		writeDreamState(t, bucket, memoryDreamState{LastDreamAt: time.Now().Add(-7 * time.Hour).Unix()})

		mdl := &stubModel{responses: []*model.Response{
			{Message: model.Message{Role: "assistant", Content: "整理完成"}},
		}}
		off := false
		rt, err := New(context.Background(), Options{
			ProjectRoot: root,
			Model:       mdl,
			Memory:      &MemoryOptions{Dir: memDir, PerSession: true, Dreaming: &off},
		})
		if err != nil {
			t.Fatalf("runtime: %v", err)
		}
		t.Cleanup(func() { _ = rt.Close() })

		rt.maybeStartMemoryDream("sess-off")
		rt.memory.dreamer.wg.Wait()
		if len(mdl.requests) != 0 {
			t.Fatalf("Dreaming 关闭时不应 fork 整理子代理")
		}
	})
}

// TestMemoryDreamLock 守住桶级锁语义：他人持锁且未陈旧 → 跳过且锁保留；
// 陈锁（超过 1h）→ 抢占整理，完成后锁清除。
func TestMemoryDreamLock(t *testing.T) {
	newRT := func(t *testing.T) (*Runtime, *stubModel, string) {
		memDir := t.TempDir()
		root := newClaudeProject(t)
		bucket := dreamBucket(t, memDir, "sess-lock", 2*time.Hour, "a.md", "b.md")
		writeDreamState(t, bucket, memoryDreamState{LastDreamAt: time.Now().Add(-7 * time.Hour).Unix()})
		mdl := &stubModel{responses: []*model.Response{
			{Message: model.Message{Role: "assistant", Content: "整理完成"}},
		}}
		rt, err := New(context.Background(), Options{
			ProjectRoot: root,
			Model:       mdl,
			Memory:      &MemoryOptions{Dir: memDir, PerSession: true},
		})
		if err != nil {
			t.Fatalf("runtime: %v", err)
		}
		t.Cleanup(func() { _ = rt.Close() })
		return rt, mdl, bucket
	}

	t.Run("他人持锁未陈旧则跳过", func(t *testing.T) {
		rt, mdl, bucket := newRT(t)
		lockPath := filepath.Join(bucket, memoryDreamLockFileName)
		if err := os.WriteFile(lockPath, []byte("x"), 0o600); err != nil {
			t.Fatalf("write lock: %v", err)
		}
		rt.memory.dreamer.dreamOnce("sess-lock")
		if len(mdl.requests) != 0 {
			t.Fatalf("他人持锁时不应整理")
		}
		if _, err := os.Stat(lockPath); err != nil {
			t.Fatalf("他人持有的锁不应被移除: %v", err)
		}
	})

	t.Run("陈锁抢占且完成后清除", func(t *testing.T) {
		rt, mdl, bucket := newRT(t)
		lockPath := filepath.Join(bucket, memoryDreamLockFileName)
		if err := os.WriteFile(lockPath, []byte("x"), 0o600); err != nil {
			t.Fatalf("write lock: %v", err)
		}
		stale := time.Now().Add(-2 * memoryDreamLockStale)
		if err := os.Chtimes(lockPath, stale, stale); err != nil {
			t.Fatalf("chtimes lock: %v", err)
		}
		rt.memory.dreamer.dreamOnce("sess-lock")
		if len(mdl.requests) == 0 {
			t.Fatalf("陈锁应被抢占并发起整理")
		}
		if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
			t.Fatalf("整理完成后锁应被清除，stat err = %v", err)
		}
		if state := readDreamState(t, bucket); state.LastDreamAt == 0 {
			t.Fatalf("整理成功后 last_dream_at 应推进")
		}
	})
}

// TestMemoryDreamPromptRender 守住占位符渲染。
func TestMemoryDreamPromptRender(t *testing.T) {
	out := renderMemoryDreamPrompt(filepath.Join("mem", "sessions", "s1"))
	if strings.Contains(out, "{{MEMORY_DIR_PATH}}") {
		t.Fatalf("占位符未替换:\n%s", out)
	}
	if !strings.Contains(out, "mem/sessions/s1") {
		t.Fatalf("桶路径未渲染:\n%s", out)
	}
}

// dreamGateModel 只对整理子代理的请求设闸，用于控制持锁方的时序。
type dreamGateModel struct {
	inner   *stubModel
	release chan struct{}
}

func (g *dreamGateModel) Complete(ctx context.Context, req model.Request) (*model.Response, error) {
	if strings.Contains(req.System, "Dream: Memory Consolidation") {
		select {
		case <-g.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return g.inner.Complete(ctx, req)
}

func (g *dreamGateModel) CompleteStream(ctx context.Context, req model.Request, cb model.StreamHandler) error {
	resp, err := g.Complete(ctx, req)
	if err != nil {
		return err
	}
	return cb(model.StreamResult{Final: true, Response: resp})
}

// TestMemoryDreamSharedBucketLockContention 守住共享桶（BucketKey）下 dream
// 的桶级锁语义：同桶两会话并发整理，一个持锁 fork、另一个因持锁 promptly
// 放弃，桶状态不被破坏、锁在持锁方完成后释放。
func TestMemoryDreamSharedBucketLockContention(t *testing.T) {
	memDir := t.TempDir()
	root := newClaudeProject(t)
	// 桶名用 sanitize 后形态构造（store.bucketKey 返回 "project:p_1" 的派生结果）。
	bucket := dreamBucket(t, memDir, "project-p_1", 2*time.Hour, "alpha.md", "beta.md")
	writeDreamState(t, bucket, memoryDreamState{LastDreamAt: time.Now().Add(-7 * time.Hour).Unix()})

	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", Content: "整理完成"}},
	}}
	release := make(chan struct{})
	gated := &dreamGateModel{inner: mdl, release: release}
	rt, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       gated,
		Memory: &MemoryOptions{Dir: memDir, PerSession: true,
			BucketKey: func(string) string { return "project:p_1" }},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	doneA := make(chan struct{})
	go func() {
		defer close(doneA)
		rt.memory.dreamer.dreamOnce("sess-a")
	}()
	// 等 A 持锁（锁文件出现）。
	lockPath := filepath.Join(bucket, memoryDreamLockFileName)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(lockPath); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("session A never acquired the dream lock")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// B 同桶并发：他人持锁未陈旧 → promptly 放弃（返回即证明未 fork）。
	doneB := make(chan struct{})
	go func() {
		defer close(doneB)
		rt.memory.dreamer.dreamOnce("sess-b")
	}()
	select {
	case <-doneB:
	case <-time.After(5 * time.Second):
		t.Fatal("session B must give up promptly while A holds the lock")
	}

	close(release) // 放行 A
	<-doneA

	if len(mdl.requests) != 1 {
		t.Fatalf("model calls = %d, want 1 (only the lock holder forks)", len(mdl.requests))
	}
	if state := readDreamState(t, bucket); state.LastDreamAt == 0 {
		t.Fatal("dream state must survive the contention")
	}
	if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("lock must be released after A completes, stat err = %v", err)
	}
}
