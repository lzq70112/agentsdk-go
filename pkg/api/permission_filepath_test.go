package api

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/config"
	"github.com/lzq70112/agentsdk-go/pkg/model"
)

// filePermOptions 装配 default（askBeforeRunningTools）档 + allow 文件路径规则
// 的最小 runtime（沙箱显式关闭，测试钉在 mode 层边界而非沙箱层）。
func filePermOptions(t *testing.T, root string, mm *recordingMockModel) Options {
	t.Helper()
	off := false
	return Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         root,
		SystemPrompt:        "main",
		EnabledBuiltinTools: []string{"edit", "write", "read"},
		SettingsOverrides: &config.Settings{
			Permissions: &config.PermissionsConfig{
				DefaultMode: "askBeforeRunningTools",
				Allow:       []string{"Edit(src/**)", "Write(src/**)"},
			},
			Sandbox: &config.SandboxConfig{Enabled: &off},
		},
		InteractiveToolApproval: true,
		AutoCompact:             CompactConfig{Enabled: false},
	}
}

func newFilePermMockModel(toolName string, args map[string]any) *recordingMockModel {
	return &recordingMockModel{responses: []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "call-1", Name: toolName, Arguments: args,
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: "done"}, StopReason: "end_turn"},
	}}
}

// 票 03：Read/Edit 路径规则 + `!` 排除语法（对齐官方 permissions.md）：
// `Read(path)`/`Edit(path)` 规则按路径模式匹配文件工具调用；`Read(!~/notes/public/**)`
// 从 `Read(~/notes/**)` 中挖除（gitignore 式否定）。此前 file-path selector 全部
// 归 unenforceable 静默忽略，Read/Edit 路径规则完全无效。

// fpToolParams 构造文件工具调用参数（file_path 为主参数形态）。
func fpToolParams(path string) map[string]any {
	return map[string]any{"file_path": path}
}

// TestCompileFilePathAllowRulesEnforceable 验收：Read/Edit/Glob/Grep/Write/
// NotebookEdit 的 selector 路径规则可执行（不再归 unenforceable）；语法畸形仍告警。
func TestCompileFilePathAllowRulesEnforceable(t *testing.T) {
	compiled, unenforceable := compileAllowRules([]string{
		"Edit(src/**)",
		"Read(~/notes/**)",
		"Read(!~/notes/public/**)",
		"Glob(docs/**)",
		"Grep(/abs/path/**)",
		"Write(/tmp/out/**)",
		"NotebookEdit(nb/**)",
		"Bash(ssh",
	})
	if len(unenforceable) != 1 || unenforceable[0] != "Bash(ssh" {
		t.Fatalf("file-path selectors must be enforceable; unenforceable = %v", unenforceable)
	}
	if len(compiled) != 7 {
		t.Fatalf("expected 7 compiled rules, got %d: %+v", len(compiled), compiled)
	}
	for _, rule := range compiled {
		if rule.kind != allowFilePath {
			t.Errorf("rule %q should compile as file-path kind, got kind=%d", rule.raw, rule.kind)
		}
	}
}

// TestCompileFilePathDenyRulesEnforceable deny 侧同口径。
func TestCompileFilePathDenyRulesEnforceable(t *testing.T) {
	compiled, unenforceable := compileDenyRules([]string{
		"Read(.env)",
		"Edit(.agents/**)",
		"Bash(ssh",
	})
	if len(unenforceable) != 1 || unenforceable[0] != "Bash(ssh" {
		t.Fatalf("file-path deny selectors must be enforceable; unenforceable = %v", unenforceable)
	}
	if len(compiled) != 2 {
		t.Fatalf("expected 2 compiled deny rules, got %d", len(compiled))
	}
}

// TestAllowEditSrcGlob 验收 1：allow `Edit(src/**)` 使 src 内 Edit 免审批、
// src 外不命中（转审批）。相对模式按沙箱根（workdir）锚定。
func TestAllowEditSrcGlob(t *testing.T) {
	compiled, _ := compileAllowRules([]string{"Edit(src/**)"})
	root := t.TempDir()
	if _, ok := matchAllow(compiled, "edit", fpToolParams(filepath.Join(root, "src", "a.go")), root); !ok {
		t.Error("Edit inside src/** must hit allow rule")
	}
	if _, ok := matchAllow(compiled, "edit", fpToolParams(filepath.Join(root, "src", "sub", "b.go")), root); !ok {
		t.Error("Edit inside nested src/sub must hit allow rule")
	}
	if _, ok := matchAllow(compiled, "edit", fpToolParams(filepath.Join(root, "cmd", "main.go")), root); ok {
		t.Error("Edit outside src/** must not hit allow rule")
	}
}

// TestAllowReadHomeGlobWithNegation 验收 2：`Read(~/notes/**)` + 
// `Read(!~/notes/public/**)`——public 外免审批、public 内转审批（不命中）。
// `~` 展开与 memory_store.go 同口径（HOME 优先、os.UserHomeDir 兜底）。
func TestAllowReadHomeGlobWithNegation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	compiled, unenforceable := compileAllowRules([]string{
		"Read(~/notes/**)",
		"Read(!~/notes/public/**)",
	})
	if len(unenforceable) != 0 {
		t.Fatalf("negation rule must be enforceable: %v", unenforceable)
	}
	private := filepath.Join(home, "notes", "diary.md")
	public := filepath.Join(home, "notes", "public", "post.md")
	if _, ok := matchAllow(compiled, "read", fpToolParams(private), ""); !ok {
		t.Error("Read inside ~/notes (non-public) must hit allow")
	}
	if _, ok := matchAllow(compiled, "read", fpToolParams(public), ""); ok {
		t.Error("Read inside excluded ~/notes/public must not hit allow")
	}
}

// TestDenyReadEnvUnconditional 验收 3：deny `Read(.env)` 精确命中 .env 文件；
// deny 先于 allow 评估（既有评估顺序），任何 allow 不可解除。
func TestDenyReadEnvUnconditional(t *testing.T) {
	compiled, _ := compileDenyRules([]string{"Read(.env)"})
	root := t.TempDir()
	if _, hit := matchDeny(compiled, "read", fpToolParams(filepath.Join(root, ".env")), root); !hit {
		t.Error("deny Read(.env) must hit .env at any depth of root")
	}
	if _, hit := matchDeny(compiled, "read", fpToolParams(filepath.Join(root, "config", ".env")), root); !hit {
		t.Error("deny Read(.env) must hit nested .env")
	}
	if _, hit := matchDeny(compiled, "read", fpToolParams(filepath.Join(root, "env.txt")), root); hit {
		t.Error("deny Read(.env) must not hit env.txt")
	}
}

// TestDenyFilePathWinsOverAllow deny 与 allow 同时命中同一路径时 deny 恒赢——
// 评估顺序（deny → allow）不变，allow 不可解除 deny。
func TestDenyFilePathWinsOverAllow(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	// `~` 在编译期展开（与规则其他解析同点），HOME 必须先于编译设置。
	allow, _ := compileAllowRules([]string{"Read(~/.ssh/**)", "Read(!~/.ssh/id_rsa)"})
	deny, _ := compileDenyRules([]string{"Read(~/.ssh/id_rsa)"})
	other := filepath.Join(home, ".ssh", "config")
	rsa := filepath.Join(home, ".ssh", "id_rsa")
	if _, hit := matchDeny(deny, "read", fpToolParams(rsa), home); !hit {
		t.Fatal("deny must hit id_rsa")
	}
	if _, ok := matchAllow(allow, "read", fpToolParams(other), home); !ok {
		t.Error("allow must hit non-excluded ssh file")
	}
	if _, ok := matchAllow(allow, "read", fpToolParams(rsa), home); ok {
		t.Error("allow must not hit negated id_rsa (deny path)")
	}
}

// TestFilePathRuleNonFileToolParams 验收 4：非 Bash/WebFetch/文件工具的参数
// 规则仍归 unenforceable 告警（如 Slack(selector)）。
func TestFilePathRuleNonFileToolParams(t *testing.T) {
	_, unenforceable := compileAllowRules([]string{"Slack(#chan)", "Foo(bar)"})
	if len(unenforceable) != 2 {
		t.Fatalf("non-file-tool selector rules must stay unenforceable: %v", unenforceable)
	}
	_, denyUnenf := compileDenyRules([]string{"Slack(#chan)"})
	if len(denyUnenf) != 1 {
		t.Fatalf("deny side must also keep non-file-tool selectors unenforceable: %v", denyUnenf)
	}
}

// TestFilePathRuleMatchesPathArg glob/grep 的目标目录走 `path` 参数，
// notebookedit 走 `notebook_path`。
func TestFilePathRuleMatchesPathArg(t *testing.T) {
	root := t.TempDir()
	compiled, _ := compileAllowRules([]string{"Glob(docs/**)"})
	if _, ok := matchAllow(compiled, "glob", map[string]any{"pattern": "**", "path": filepath.Join(root, "docs")}, root); !ok {
		t.Error("glob path arg must match Glob(docs/**)")
	}
	if _, ok := matchAllow(compiled, "glob", map[string]any{"pattern": "**", "path": filepath.Join(root, "other")}, root); ok {
		t.Error("glob path outside docs must not match")
	}
	nb, _ := compileAllowRules([]string{"NotebookEdit(nb/**)"})
	if _, ok := matchAllow(nb, "notebookedit", map[string]any{"notebook_path": filepath.Join(root, "nb", "a.ipynb")}, root); !ok {
		t.Error("notebook_path arg must match NotebookEdit rule")
	}
}

// TestFilePathRuleMissingParamNoMatch 参数取不到路径时按不匹配处理（仍走审批），
// 与 bash selector 的"取不到 command 不匹配"同口径。
func TestFilePathRuleMissingParamNoMatch(t *testing.T) {
	compiled, _ := compileAllowRules([]string{"Edit(src/**)"})
	if _, ok := matchAllow(compiled, "edit", nil, ""); ok {
		t.Error("missing params must not match")
	}
	if _, ok := matchAllow(compiled, "edit", map[string]any{"file_path": "  "}, ""); ok {
		t.Error("blank path must not match")
	}
}

// TestFilePathTildeExpansionUsesHomePriority `~` 展开以 HOME 优先（与
// memoryHomeDir 同口径），HOME 未设时回退 os.UserHomeDir。
func TestFilePathTildeExpansionUsesHomePriority(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	compiled, _ := compileAllowRules([]string{"Read(~/notes/**)"})
	if _, ok := matchAllow(compiled, "read", fpToolParams(filepath.Join(home, "notes", "x.md")), ""); !ok {
		t.Error("~ must expand to HOME")
	}
}

// TestDenyFilePathGloss deny 规则说明渲染：文件路径 deny 规则进环境段清单，
// 让模型在首次调用前就知道哪些路径必拒。
func TestDenyFilePathGloss(t *testing.T) {
	got := denyRuleGloss(denyRule{raw: "Read(.env)", tool: "read", kind: denyFilePath})
	if !strings.Contains(got, ".env") || got == "" {
		t.Fatalf("file-path deny gloss should mention the pattern, got %q", got)
	}
}

// TestAllowFilePathEndToEnd 完整链路：settings 配 `Edit(src/**)`，default 档
// 下 src 内 edit 免审批直通、src 外转审批。真实边界：settings 默认合成
// Sandbox.Enabled=false 不构成直通（审批判定在 mode 层，非沙箱层）。
func TestAllowFilePathEndToEnd(t *testing.T) {
	root := t.TempDir()
	srcFile := filepath.Join(root, "src", "a.go")
	if err := os.MkdirAll(filepath.Dir(srcFile), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(srcFile, []byte("package src\n"), 0o644); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// 命中：src 内新建文件免审批且真实执行（新建文件免 read-before-edit 守卫；
	// Write(src/**) 命中 allow 面验证路径匹配 + 直通链路）。
	target := filepath.Join(root, "src", "new.go")
	mm := newFilePermMockModel("write", map[string]any{
		"file_path": target, "content": "package src // edited",
	})
	rt, err := New(context.Background(), filePermOptions(t, root, mm))
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	defer rt.Close()
	go func() {
		for i := 0; i < 300; i++ {
			if info, ok := rt.PendingApproval("s-fp-hit"); ok {
				_ = rt.DecideApproval(info.ID, false)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	if _, err := rt.Run(context.Background(), Request{SessionID: "s-fp-hit", Prompt: "go"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if info, ok := rt.PendingApproval("s-fp-hit"); ok {
		t.Fatalf("write inside src/** must bypass approval (rule hit), pending approval: %+v", info)
	}
	data, err := os.ReadFile(target)
	if err != nil || !strings.Contains(string(data), "// edited") {
		t.Fatalf("allowed write must execute; err=%v data=%q", err, data)
	}

	// 不命中：src 外 write 转审批（default 档下非只读即审批）。
	outside := filepath.Join(root, "cmd", "main.go")
	if err := os.MkdirAll(filepath.Dir(outside), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	mm2 := newFilePermMockModel("write", map[string]any{"file_path": outside, "content": "v"})
	rt2, err := New(context.Background(), filePermOptions(t, root, mm2))
	if err != nil {
		t.Fatalf("create runtime 2: %v", err)
	}
	defer rt2.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 300; i++ {
			if info, ok := rt2.PendingApproval("s-fp-miss"); ok {
				_ = rt2.DecideApproval(info.ID, false)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	if _, err := rt2.Run(context.Background(), Request{SessionID: "s-fp-miss", Prompt: "go"}); err != nil {
		t.Fatalf("run 2: %v", err)
	}
	<-done
	if info, ok := rt2.PendingApproval("s-fp-miss"); ok {
		t.Fatalf("write outside src/** must require approval, got pass-through: %+v", info)
	}
}
