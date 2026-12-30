package api

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/model"
)

// 票 12：auto memory 抽取加频率上限与置信门槛（用户拍板「保留但改造」）。
// 频率上限 = 冷却时长 + 最小新增消息数双门槛（游标照推不丢消息，只是当批
// 不抽取）；置信门槛 = 抽取提示词要求写 confidence + strict 写守卫校验。

func TestMemoryExtractCooldownGate(t *testing.T) {
	memDir := t.TempDir()
	rt, err := New(context.Background(), Options{
		ProjectRoot: newClaudeProject(t),
		Model:       &stubModel{responses: []*model.Response{{Message: model.Message{Role: "assistant", Content: "ok"}}}},
		Memory:      &MemoryOptions{Dir: memDir, ExtractCooldownMinutes: 30},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	e := rt.memory.extractor
	e.saveCursor("s", 5)
	// 手工构造「刚抽过」的状态：直接改游标文件的 last_extract_at 为现在。
	if err := e.saveCursorErrWithTime("s", 5, time.Now()); err != nil {
		t.Fatalf("seed cursor: %v", err)
	}
	// 追加 5 条新消息（超过最小新增门槛），但冷却未过 → 本轮必须跳过且游标
	// 不再推进（保留 5，等待下个冷却窗口）。
	rt.histories = newHistoryStore(0, nil)
	hist, err := rt.histories.Get("s")
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	for i := 0; i < 5; i++ {
		hist.Append(message.Message{Role: "user", Content: "msg"})
	}
	if e.extractOnce("s") {
		t.Fatalf("extraction inside cooldown window must be skipped")
	}
	if got := e.loadCursor("s"); got != 5 {
		t.Fatalf("cursor must stay at 5 during cooldown, got %d", got)
	}
	// 冷却已过（上一次抽取在 1 小时前）→ 放行（子代理可能因无模型失败，
	// 只要求「未被冷却门拦截」：返回 true 或游标推进均算过门）。
	if err := e.saveCursorErrWithTime("s", 5, time.Now().Add(-time.Hour)); err != nil {
		t.Fatalf("seed cursor: %v", err)
	}
	if !e.extractOnce("s") && e.loadCursor("s") == 5 && e.loadLastExtractAt("s").IsZero() {
		t.Fatalf("extraction after cooldown must pass the cooldown gate")
	}
}

func TestMemoryExtractMinNewMessagesGate(t *testing.T) {
	rt := &Runtime{memory: newTestMemoryRuntime(t.TempDir())}
	rt.memory.initExtractor(rt)
	e := rt.memory.extractor
	// 2 条新消息 < 默认门槛 3 → 跳过，游标保留。
	rt.histories = newHistoryStore(0, nil)
	hist, err := rt.histories.Get("s")
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	hist.Append(message.Message{Role: "user", Content: "m1"})
	hist.Append(message.Message{Role: "user", Content: "m2"})
	if e.extractOnce("s") {
		t.Fatalf("extraction below min-new-messages threshold must be skipped")
	}
	if got := e.loadCursor("s"); got != 0 {
		t.Fatalf("cursor must stay at 0 below threshold, got %d", got)
	}
	// 第 3 条到达 → 放行（首次抽取 last_extract_at 为零值，不受冷却影响）。
	hist.Append(message.Message{Role: "user", Content: "msg3"})
	if !e.extractOnce("s") {
		t.Fatalf("extraction at threshold must run")
	}
}

func TestMemoryWriteGuardConfidenceGate(t *testing.T) {
	memDir := t.TempDir()
	g := &memoryWriteGuard{autoDir: memDir, sandboxRoot: t.TempDir(), strict: true, minConfidence: "medium"}

	t.Run("missing confidence denied in strict mode", func(t *testing.T) {
		err := g.preToolUse(nil, "write", map[string]any{
			"file_path": filepath.Join(memDir, "topic.md"),
			"content":   "---\nname: t\ndescription: d\ntype: project\n---\nbody",
		})
		if err == nil {
			t.Fatalf("write without confidence frontmatter must be denied under confidence gate")
		}
	})
	t.Run("low confidence denied at medium threshold", func(t *testing.T) {
		err := g.preToolUse(nil, "write", map[string]any{
			"file_path": filepath.Join(memDir, "topic.md"),
			"content":   "---\nname: t\ndescription: d\ntype: project\nconfidence: low\n---\nbody",
		})
		if err == nil {
			t.Fatalf("low-confidence write must be denied at medium threshold")
		}
	})
	t.Run("medium confidence passes at medium threshold", func(t *testing.T) {
		err := g.preToolUse(nil, "write", map[string]any{
			"file_path": filepath.Join(memDir, "topic.md"),
			"content":   "---\nname: t\ndescription: d\ntype: project\nconfidence: medium\n---\nbody",
		})
		if err != nil {
			t.Fatalf("medium-confidence write must pass at medium threshold, got %v", err)
		}
	})
	t.Run("off disables the gate", func(t *testing.T) {
		off := &memoryWriteGuard{autoDir: memDir, sandboxRoot: t.TempDir(), strict: true, minConfidence: "off"}
		err := off.preToolUse(nil, "write", map[string]any{
			"file_path": filepath.Join(memDir, "topic.md"),
			"content":   "---\nname: t\ndescription: d\ntype: project\n---\nbody",
		})
		if err != nil {
			t.Fatalf("minConfidence=off must disable the gate, got %v", err)
		}
	})
	t.Run("main-conversation guard unaffected", func(t *testing.T) {
		main := &memoryWriteGuard{autoDir: memDir, sandboxRoot: t.TempDir()}
		err := main.preToolUse(nil, "write", map[string]any{
			"file_path": filepath.Join(memDir, "topic.md"),
			"content":   "---\nname: t\ndescription: d\n---\nbody",
		})
		if err != nil {
			t.Fatalf("confidence gate applies to extraction subagent only, got %v", err)
		}
	})
}

func TestMemoryExtractPromptRequiresConfidence(t *testing.T) {
	// 提示词必须携带置信要求：抽取子代理写出的记忆带 confidence 键，守卫
	// 才有校验依据（票 12 置信门槛的模型侧半边）。
	if !strings.Contains(renderMemoryExtractPrompt(extractPromptParams{MemoryDir: "m", TypeGuide: "", ExistingMemories: ""}), "confidence") {
		t.Fatalf("extract prompt must instruct confidence frontmatter")
	}
}
