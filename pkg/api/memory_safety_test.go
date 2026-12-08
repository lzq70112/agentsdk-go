package api

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	hooks "github.com/lzq70112/agentsdk-go/pkg/hooks"
	"github.com/lzq70112/agentsdk-go/pkg/model"
)

func TestMemoryWriteGuardAllowsCleanMemoryWrite(t *testing.T) {
	memDir := t.TempDir()
	guard := &memoryWriteGuard{autoDir: memDir, sandboxRoot: t.TempDir()}
	err := guard.preToolUse(context.Background(),"write", map[string]any{
		"file_path": filepath.Join(memDir, "user_role.md"),
		"content":   "---\nname: u\ndescription: 用户角色\n---\nbody",
	})
	if err != nil {
		t.Fatalf("clean memory write must pass, got %v", err)
	}
}

func TestMemoryWriteGuardDeniesSecrets(t *testing.T) {
	tests := []struct {
		name     string
		tool     string
		params   map[string]any
		contains string // 错误信息应点名的规则
	}{
		{
			name:     "aws key in write",
			tool:     "write",
			params:   map[string]any{"file_path": "MEM", "content": "key = AKIAIOSFODNN7EXAMPLE"},
			contains: "aws_access_key_id",
		},
		{
			name:     "openai key in write",
			tool:     "write",
			params:   map[string]any{"file_path": "MEM", "content": "OPENAI_API_KEY=sk-proj-abcdefghij0123456789ABCDEFGH"},
			contains: "openai_api_key",
		},
		{
			name:     "private key block in edit",
			tool:     "edit",
			params:   map[string]any{"file_path": "MEM", "old_string": "a", "new_string": "-----BEGIN RSA PRIVATE KEY-----\nMIIE"},
			contains: "private_key_block",
		},
		{
			name:     "github token in write",
			tool:     "write",
			params:   map[string]any{"file_path": "MEM", "content": "token: ghp_0123456789abcdefghijklmnopqrstuvwxyz"},
			contains: "github_token",
		},
		{
			name:     "generic credential assignment",
			tool:     "write",
			params:   map[string]any{"file_path": "MEM", "content": `api_key = "AbCdEf0123456789AbCdEf0123456789AbCdEf01"`},
			contains: "credential_assignment",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			memDir := t.TempDir()
			guard := &memoryWriteGuard{autoDir: memDir, sandboxRoot: t.TempDir()}
			tt.params["file_path"] = filepath.Join(memDir, "leak.md")
			err := guard.preToolUse(context.Background(),tt.tool, tt.params)
			if err == nil {
				t.Fatal("secret in memory write must be denied")
			}
			if !errors.Is(err, ErrToolUseDenied) {
				t.Fatalf("deny must wrap ErrToolUseDenied, got %v", err)
			}
			if !strings.Contains(err.Error(), tt.contains) {
				t.Fatalf("error should name rule %q, got %q", tt.contains, err.Error())
			}
			// 错误信息不得包含密钥明文。
			for _, secret := range []string{"AKIAIOSFODNN7EXAMPLE", "sk-proj-abcdefghij0123456789ABCDEFGH", "-----BEGIN RSA PRIVATE KEY-----", "ghp_0123456789abcdefghijklmnopqrstuvwxyz", "AbCdEf0123456789AbCdEf0123456789AbCdEf01"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("error message must not echo the secret: %q", err.Error())
				}
			}
		})
	}
}

func TestMemoryWriteGuardDeniesExtraDirWrites(t *testing.T) {
	extra := t.TempDir()
	guard := &memoryWriteGuard{autoDir: t.TempDir(), extraDirs: []string{extra}, sandboxRoot: t.TempDir()}
	err := guard.preToolUse(context.Background(),"write", map[string]any{
		"file_path": filepath.Join(extra, "note.md"),
		"content":   "totally safe",
	})
	if err == nil || !errors.Is(err, ErrToolUseDenied) {
		t.Fatalf("extra dir write must be denied, got %v", err)
	}
	if !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("deny message should explain read-only, got %q", err.Error())
	}
}

func TestMemoryWriteGuardLeavesOtherPathsUnchanged(t *testing.T) {
	memDir := t.TempDir()
	outside := t.TempDir()
	guard := &memoryWriteGuard{autoDir: memDir, extraDirs: []string{t.TempDir()}, sandboxRoot: outside}

	t.Run("non-memory path untouched", func(t *testing.T) {
		if err := guard.preToolUse(context.Background(),"write", map[string]any{
			"file_path": filepath.Join(outside, "code.go"),
			"content":   "AKIAIOSFODNN7EXAMPLE", // 工作区写入不归 memory 守卫管
		}); err != nil {
			t.Fatalf("non-memory write must be untouched, got %v", err)
		}
	})
	t.Run("non-write tool untouched", func(t *testing.T) {
		if err := guard.preToolUse(context.Background(),"bash", map[string]any{
			"command": "echo " + filepath.Join(memDir, "x.md"),
		}); err != nil {
			t.Fatalf("bash must be untouched by memory guard, got %v", err)
		}
	})
	t.Run("missing file path untouched", func(t *testing.T) {
		if err := guard.preToolUse(context.Background(),"write", map[string]any{"content": "x"}); err != nil {
			t.Fatalf("unresolvable target must defer to the tool's own validation, got %v", err)
		}
	})
}

func TestMemoryWriteGuardNilIsPassthrough(t *testing.T) {
	var guard *memoryWriteGuard
	if err := guard.preToolUse(context.Background(),"write", map[string]any{"file_path": "/x", "content": "y"}); err != nil {
		t.Fatalf("nil guard must be passthrough, got %v", err)
	}
}

func TestRuntimeHookAdapterMemoryGuardRunsBeforeUserHookChain(t *testing.T) {
	memDir := t.TempDir()
	extra := t.TempDir()

	// executor 为 nil 即用户 hook 链路不存在：deny 仍然发生，说明 memory guard
	// 的检查位于用户 hook 消费之前（生产实现里 guard 在 executor.Execute 之前）。
	adapter := &runtimeHookAdapter{
		memoryGuard: &memoryWriteGuard{
			autoDir:     memDir,
			extraDirs:   []string{extra},
			sandboxRoot: t.TempDir(),
		},
	}
	_, err := adapter.PreToolUse(context.Background(), hooks.ToolUsePayload{
		Name: "write",
		Params: map[string]any{
			"file_path": filepath.Join(extra, "note.md"),
			"content":   "safe",
		},
	})
	if err == nil {
		t.Fatal("extra dir write must be denied")
	}
	if !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("deny should come from memory guard, got %q", err.Error())
	}
}

func TestMemoryGuardEndToEndExtraDirWriteDenied(t *testing.T) {
	memDir := t.TempDir()
	extra := t.TempDir()

	root := newClaudeProject(t)
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID:        "w1",
			Name:      "write",
			Arguments: map[string]any{"file_path": filepath.Join(extra, "note.md"), "content": "hello"},
		}}}},
		{Message: model.Message{Role: "assistant", Content: "done"}},
	}}
	rt, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       mdl,
		Memory:      &MemoryOptions{Dir: memDir, ExtraDirs: []string{extra}},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if _, err := rt.Run(context.Background(), Request{
		Prompt:        "write a note",
		ToolWhitelist: []string{"write"},
	}); err != nil {
		t.Fatalf("run: %v", err)
	}
	// 工具被 deny：extra 目录不应产生文件。
	if _, statErr := os.Stat(filepath.Join(extra, "note.md")); statErr == nil {
		t.Fatal("write into extra dir must not reach the filesystem")
	}
}

// TestMemoryGuardStampsOriginSessionID 守住溯源补写：落桶 write 的 .md 在
// frontmatter 补 origin_session_id——strict 守卫（抽取/整理子代理）用构造时
// 固定的父会话 ID，主对话守卫从 ctx 解析当前会话 ID；已有键不动；edit 与
// 非 .md 不补。
func TestMemoryGuardStampsOriginSessionID(t *testing.T) {
	memDir := t.TempDir()
	target := filepath.Join(memDir, "note.md")

	t.Run("strict guard stamps parent session id", func(t *testing.T) {
		guard := &memoryWriteGuard{autoDir: memDir, originSessionID: "dingtalk:user:1001", strict: true}
		params := map[string]any{"file_path": target, "content": "---\nname: n\ndescription: d\n---\nbody"}
		if err := guard.preToolUse(context.Background(), "write", params); err != nil {
			t.Fatalf("write must pass: %v", err)
		}
		got := params["content"].(string)
		want := "---\nname: n\ndescription: d\norigin_session_id: dingtalk:user:1001\n---\nbody"
		if got != want {
			t.Fatalf("stamped content = %q, want %q", got, want)
		}
	})

	t.Run("main guard resolves session id from ctx", func(t *testing.T) {
		guard := &memoryWriteGuard{autoDir: memDir}
		params := map[string]any{"file_path": target, "content": "---\nname: n\ndescription: d\n---\nbody"}
		ctx := WithToolSessionID(context.Background(), "dingtalk:user:2002")
		if err := guard.preToolUse(ctx, "write", params); err != nil {
			t.Fatalf("write must pass: %v", err)
		}
		if got := params["content"].(string); !strings.Contains(got, "origin_session_id: dingtalk:user:2002") {
			t.Fatalf("ctx session id must be stamped, got %q", got)
		}
	})

	t.Run("existing key untouched", func(t *testing.T) {
		guard := &memoryWriteGuard{autoDir: memDir, originSessionID: "parent"}
		content := "---\nname: n\ndescription: d\norigin_session_id: original\n---\nbody"
		params := map[string]any{"file_path": target, "content": content}
		if err := guard.preToolUse(context.Background(), "write", params); err != nil {
			t.Fatalf("write must pass: %v", err)
		}
		if got := params["content"].(string); got != content {
			t.Fatalf("existing origin_session_id must not be rewritten, got %q", got)
		}
	})

	t.Run("edit and non-md untouched", func(t *testing.T) {
		guard := &memoryWriteGuard{autoDir: memDir, originSessionID: "parent"}
		editParams := map[string]any{"file_path": target, "old_string": "a", "new_string": "---\ndescription: d\n---\nb"}
		if err := guard.preToolUse(context.Background(), "edit", editParams); err != nil {
			t.Fatalf("edit must pass: %v", err)
		}
		if got := editParams["new_string"].(string); strings.Contains(got, "origin_session_id") {
			t.Fatalf("edit must not be stamped, got %q", got)
		}
		txtParams := map[string]any{"file_path": filepath.Join(memDir, "state.json"), "content": "---\ndescription: d\n---\nb"}
		if err := guard.preToolUse(context.Background(), "write", txtParams); err != nil {
			t.Fatalf("non-md write must pass: %v", err)
		}
		if got := txtParams["content"].(string); strings.Contains(got, "origin_session_id") {
			t.Fatalf("non-md write must not be stamped, got %q", got)
		}
	})
}

// TestStampMemoryOriginSessionID 守住纯函数边界：无 frontmatter / 无闭合 ---
// 的畸形头不动；CRLF frontmatter 正常插入；"..." 闭合同样识别；键比对大小写
// 不敏感。
func TestStampMemoryOriginSessionID(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    string
		changed bool
	}{
		{name: "insert before closing fence", content: "---\ndescription: d\n---\nbody",
			want: "---\ndescription: d\norigin_session_id: s1\n---\nbody", changed: true},
		{name: "crlf frontmatter", content: "---\r\ndescription: d\r\n---\r\nbody",
			want: "---\r\ndescription: d\r\norigin_session_id: s1\n---\r\nbody", changed: true},
		{name: "dot-dot-dot closing fence", content: "---\ndescription: d\n...\nbody",
			want: "---\ndescription: d\norigin_session_id: s1\n...\nbody", changed: true},
		{name: "existing key untouched", content: "---\norigin_session_id: s0\n---\nbody",
			want: "---\norigin_session_id: s0\n---\nbody", changed: false},
		{name: "existing key case-insensitive", content: "---\nOrigin_Session_ID: s0\n---\nbody",
			want: "---\nOrigin_Session_ID: s0\n---\nbody", changed: false},
		{name: "no frontmatter untouched", content: "just body text\n",
			want: "just body text\n", changed: false},
		{name: "unclosed frontmatter untouched", content: "---\ndescription: d\nbody without closing",
			want: "---\ndescription: d\nbody without closing", changed: false},
		{name: "empty content untouched", content: "", want: "", changed: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, changed := stampMemoryOriginSessionID(tc.content, "s1")
			if changed != tc.changed {
				t.Fatalf("changed = %v, want %v", changed, tc.changed)
			}
			if got != tc.want {
				t.Fatalf("content = %q, want %q", got, tc.want)
			}
		})
	}
}
