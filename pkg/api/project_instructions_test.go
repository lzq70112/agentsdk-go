package api

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/message"
)

func newProjectInstrRuntime(workdir string, subagentDisabled bool) *Runtime {
	return &Runtime{opts: Options{
		SessionWorkdir:   func(string) string { return workdir },
		subagentDisabled: subagentDisabled,
	}}
}

func newProjectInstrPrep(sessionID string) *preparedRun {
	return &preparedRun{
		ctx:        context.Background(),
		prompt:     "继续",
		history:    message.NewHistory(),
		normalized: Request{SessionID: sessionID, RequestID: "r1"},
	}
}

func projectInstrMessages(hist *message.History) []message.Message {
	var out []message.Message
	for _, m := range hist.All() {
		if m.Metadata == nil {
			continue
		}
		if origin, _ := m.Metadata[memoryMetadataOrigin].(string); origin == projectInstrOrigin {
			out = append(out, m)
		}
	}
	return out
}

// TestInjectProjectInstructions 守住 workdir AGENTS.md 注入契约：按需注入、
// 路径+sha 去重、变更追加 supersede（旧消息原位不动）、切目录重注入、预算
// 截断、子代理豁免——注入只发生在历史末尾（KV cache 契约）。
func TestInjectProjectInstructions(t *testing.T) {
	workdir := t.TempDir()

	t.Run("no callback or empty workdir injects nothing", func(t *testing.T) {
		prep := newProjectInstrPrep("s1")
		(&Runtime{}).injectProjectInstructions(prep)
		(&Runtime{opts: Options{SessionWorkdir: func(string) string { return "" }}}).injectProjectInstructions(prep)
		if len(projectInstrMessages(prep.history)) != 0 {
			t.Fatal("no callback / empty workdir must not inject")
		}
	})

	t.Run("missing agents md injects nothing", func(t *testing.T) {
		prep := newProjectInstrPrep("s1")
		newProjectInstrRuntime(workdir, false).injectProjectInstructions(prep)
		if prep.history.Len() != 0 {
			t.Fatalf("missing AGENTS.md must not inject, len=%d", prep.history.Len())
		}
	})

	t.Run("injects with path and sha metadata", func(t *testing.T) {
		if err := os.WriteFile(filepath.Join(workdir, "AGENTS.md"), []byte("# proj rule\nuse go 1.24"), 0o600); err != nil {
			t.Fatalf("write AGENTS.md: %v", err)
		}
		prep := newProjectInstrPrep("s1")
		newProjectInstrRuntime(workdir, false).injectProjectInstructions(prep)
		msgs := projectInstrMessages(prep.history)
		if len(msgs) != 1 {
			t.Fatalf("expected 1 injection, got %d", len(msgs))
		}
		if !strings.Contains(msgs[0].Content, "(project instructions, checked into the codebase):") {
			t.Fatalf("injection must carry zcode-style source label, got %q", msgs[0].Content)
		}
		if !strings.Contains(msgs[0].Content, "use go 1.24") {
			t.Fatal("injection must carry AGENTS.md content")
		}
		if _, ok := msgs[0].Metadata[projectInstrPath].(string); !ok {
			t.Fatal("injection must record project_instructions_path")
		}
		if sha, _ := msgs[0].Metadata[projectInstrSHA].(string); len(sha) != 16 {
			t.Fatalf("injection must record 16-hex sha, got %q", sha)
		}
	})

	t.Run("unchanged content is zero-injection", func(t *testing.T) {
		prep := newProjectInstrPrep("s1")
		rt := newProjectInstrRuntime(workdir, false)
		rt.injectProjectInstructions(prep)
		rt.injectProjectInstructions(prep)
		if got := len(projectInstrMessages(prep.history)); got != 1 {
			t.Fatalf("identical path+sha must not re-inject, got %d", got)
		}
	})

	t.Run("content change appends supersede and keeps old message in place", func(t *testing.T) {
		prep := newProjectInstrPrep("s1")
		rt := newProjectInstrRuntime(workdir, false)
		rt.injectProjectInstructions(prep)
		first := projectInstrMessages(prep.history)[0]

		if err := os.WriteFile(filepath.Join(workdir, "AGENTS.md"), []byte("# proj rule\nuse go 1.25"), 0o600); err != nil {
			t.Fatalf("rewrite AGENTS.md: %v", err)
		}
		rt.injectProjectInstructions(prep)
		msgs := projectInstrMessages(prep.history)
		if len(msgs) != 2 {
			t.Fatalf("changed sha must append new injection, got %d", len(msgs))
		}
		// KV cache 契约：旧消息原位不动（历史只追加），新消息带 supersede 声明。
		if msgs[0].Content != first.Content || msgs[0].Metadata[projectInstrSHA] != first.Metadata[projectInstrSHA] {
			t.Fatal("old injection message must stay untouched")
		}
		if !strings.Contains(msgs[1].Content, "supersedes any earlier project instructions") {
			t.Fatalf("new injection must declare supersede, got %q", msgs[1].Content)
		}
		if !strings.Contains(msgs[1].Content, "use go 1.25") {
			t.Fatalf("new injection must carry updated content, got %q", msgs[1].Content)
		}
	})

	t.Run("workdir switch re-injects for new path", func(t *testing.T) {
		other := t.TempDir()
		if err := os.WriteFile(filepath.Join(other, "AGENTS.md"), []byte("# other rule"), 0o600); err != nil {
			t.Fatalf("write AGENTS.md: %v", err)
		}
		prep := newProjectInstrPrep("s1")
		newProjectInstrRuntime(workdir, false).injectProjectInstructions(prep)
		newProjectInstrRuntime(other, false).injectProjectInstructions(prep)
		msgs := projectInstrMessages(prep.history)
		if len(msgs) != 2 {
			t.Fatalf("workdir switch must re-inject, got %d", len(msgs))
		}
		if !strings.Contains(msgs[1].Content, "other rule") {
			t.Fatalf("re-injection must carry new workdir content, got %q", msgs[1].Content)
		}
	})

	t.Run("oversized content truncated at budget", func(t *testing.T) {
		big := strings.Repeat("规则", 5000) // 30000 字节，超 8192 预算
		bigDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(bigDir, "AGENTS.md"), []byte(big), 0o600); err != nil {
			t.Fatalf("write AGENTS.md: %v", err)
		}
		prep := newProjectInstrPrep("s1")
		newProjectInstrRuntime(bigDir, false).injectProjectInstructions(prep)
		msgs := projectInstrMessages(prep.history)
		if len(msgs) != 1 {
			t.Fatalf("expected 1 injection, got %d", len(msgs))
		}
		if !strings.Contains(msgs[0].Content, "truncated at 8192 bytes") {
			t.Fatal("truncated injection must carry budget note")
		}
		// 正文（prefix 之后、截断注记之前）必须 ≤ 8192 字节。
		prefix := "(project instructions, checked into the codebase):\n"
		start := strings.Index(msgs[0].Content, prefix) + len(prefix)
		end := strings.Index(msgs[0].Content, "[AGENTS.md truncated")
		if end < 0 || end <= start {
			t.Fatalf("malformed injection body: %q", msgs[0].Content)
		}
		if body := msgs[0].Content[start:end]; len(body) > projectInstructionsMaxBytes {
			t.Fatalf("body exceeds budget: %d", len(body))
		}
	})

	t.Run("subagent disabled skips", func(t *testing.T) {
		prep := newProjectInstrPrep("s1")
		newProjectInstrRuntime(workdir, true).injectProjectInstructions(prep)
		if prep.history.Len() != 0 {
			t.Fatal("subagent context must not inject project instructions")
		}
	})
}
