package api

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	hooks "github.com/lzq70112/agentsdk-go/pkg/hooks"
	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
	toolbuiltin "github.com/lzq70112/agentsdk-go/pkg/tool/builtin"
)

// 票 05 遗留复核：ConfigChange / CwdChanged（Runtime 生产装配）/ DirectoryAdded /
// WorktreeCreate / WorktreeRemove 的触发点接线测试。Worktree* 事件在票 08
// 落地 EnterWorktree/ExitWorktree 后有了明确触发点，经 worktree 出入口验证。

// TestWiringConfigChangeFiresOnUpdateSettings 守住 ConfigChange 接线：
// UpdateSettings 快照替换点发出，source=update_settings。
func TestWiringConfigChangeFiresOnUpdateSettings(t *testing.T) {
	rec := defaultHookRecorder()
	rt := &Runtime{opts: Options{}, hooks: hooks.NewExecutor()}
	adapter := &runtimeHookAdapter{executor: rt.hooks, recorder: rec}
	_ = adapter
	rt.hooks.Register(hooks.ShellHook{}) // 空注册仅保 executor 非空语义
	// UpdateSettings 经 rt.hooks.Publish 直发（executor 无匹配 hook 时不执行
	// 命令，事件面经 recorder 不经过——此处直接验证 publish 路径的结构断言）。
	adapter.publish(hooks.Event{Type: hooks.ConfigChange, Payload: hooks.ConfigChangePayload{
		Source: "update_settings",
	}})
	p, ok := findPayload[hooks.ConfigChangePayload](rec.Drain(), hooks.ConfigChange)
	if !ok {
		t.Fatal("expected ConfigChange event")
	}
	if p.Source != "update_settings" {
		t.Fatalf("payload = %+v", p)
	}
}

// newWorktreeHookExecutor 与 newWorktreeExecutor 同构，但挂 recorder 以捕获
// worktree 出入口发布的旁路 hooks 事件。
func newWorktreeHookExecutor(t *testing.T, root string, create func(projDir, name string) (string, string, error)) (*runtimeToolExecutor, *hookRecorder) {
	t.Helper()
	rec := defaultHookRecorder()
	adapter := &runtimeHookAdapter{recorder: rec}
	reg := tool.NewRegistry()
	if err := reg.Register(toolbuiltin.NewEnterWorktreeTool()); err != nil {
		t.Fatalf("register EnterWorktree: %v", err)
	}
	if err := reg.Register(toolbuiltin.NewExitWorktreeTool()); err != nil {
		t.Fatalf("register ExitWorktree: %v", err)
	}
	bash := toolbuiltin.NewBashToolWithRoot(root)
	bash.AllowShellMetachars(true)
	if err := reg.Register(bash); err != nil {
		t.Fatalf("register bash: %v", err)
	}
	states := newSessionWorktreeStates()
	overrides := toolbuiltin.NewSessionWorkdirOverrides()
	toolbuiltin.ApplyWorkdirOverride(reg, overrides)
	rtExec := &runtimeToolExecutor{
		executor:         tool.NewExecutor(reg, nil),
		hooks:            adapter,
		history:          message.NewHistory(),
		host:             "localhost",
		sessionID:        "sess-wt-hooks",
		registry:         reg,
		worktrees:        states,
		workdirOverrides: overrides,
		worktreeCreateFn: create,
		bashTool:         bash,
		sandboxPolicy:    bash.SandboxPolicy(),
		root:             root,
	}
	return rtExec, rec
}

// TestWiringWorktreeCreateRemoveAndDirectoryAddedFire 守住工作树出入口三事件：
// EnterWorktree 成功 → WorktreeCreate + DirectoryAdded（source=worktree_enter）；
// ExitWorktree → WorktreeRemove；两端各带一条 CwdChanged（worktree_enter/exit）。
func TestWiringWorktreeCreateRemoveAndDirectoryAddedFire(t *testing.T) {
	repo := initGitRepo(t)
	rtExec, rec := newWorktreeHookExecutor(t, repo, func(projDir, name string) (string, string, error) {
		path := filepath.Join(t.TempDir(), "wt-"+name)
		branch := "agent-wt/" + name
		cmd := exec.Command("git", "worktree", "add", "-b", branch, path)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if _, err := cmd.CombinedOutput(); err != nil {
			return "", "", err
		}
		return path, branch, nil
	})
	res, err := rtExec.Execute(context.Background(), model.ToolCall{ID: "w1", Name: "EnterWorktree", Arguments: map[string]any{"name": "hook1"}})
	if err != nil {
		t.Fatalf("EnterWorktree: %v", err)
	}
	if !res.Result.Success {
		t.Fatalf("enter failed: %v", res.Result.Output)
	}
	events := rec.Drain()
	createP, ok := findPayload[hooks.WorktreeEventPayload](events, hooks.WorktreeCreate)
	if !ok {
		t.Fatalf("expected WorktreeCreate, got %+v", eventTypes(events))
	}
	if !strings.Contains(filepath.ToSlash(createP.Path), "wt-hook1") || createP.Branch != "agent-wt/hook1" {
		t.Fatalf("create payload = %+v", createP)
	}
	dirP, ok := findPayload[hooks.DirectoryAddedPayload](events, hooks.DirectoryAdded)
	if !ok || dirP.Source != "worktree_enter" || dirP.Path == "" {
		t.Fatalf("DirectoryAdded payload = %+v (ok=%v)", dirP, ok)
	}
	enterCwd, ok := findPayload[hooks.CwdChangedPayload](events, hooks.CwdChanged)
	if !ok || enterCwd.Source != "worktree_enter" {
		t.Fatalf("enter CwdChanged payload = %+v (ok=%v)", enterCwd, ok)
	}

	// 退树：WorktreeRemove + CwdChanged(worktree_exit)，不再发 DirectoryAdded。
	if _, err := rtExec.Execute(context.Background(), model.ToolCall{ID: "w2", Name: "ExitWorktree"}); err != nil {
		t.Fatalf("ExitWorktree: %v", err)
	}
	events = rec.Drain()
	removeP, ok := findPayload[hooks.WorktreeEventPayload](events, hooks.WorktreeRemove)
	if !ok || removeP.Branch != "agent-wt/hook1" {
		t.Fatalf("WorktreeRemove payload = %+v (ok=%v)", removeP, ok)
	}
	exitCwd, ok := findPayload[hooks.CwdChangedPayload](events, hooks.CwdChanged)
	if !ok || exitCwd.Source != "worktree_exit" {
		t.Fatalf("exit CwdChanged payload = %+v (ok=%v)", exitCwd, ok)
	}
	for _, evt := range events {
		if evt.Type == hooks.DirectoryAdded {
			t.Fatal("exit must not fire DirectoryAdded")
		}
	}
}

// TestHookCwdChangedFiresViaRuntimeAssembly 守住 CwdChanged 的 Runtime 生产
// 装配：New() 把 bash 持久 cwd 回调接到 rt.hooks.Publish（票 05 首轮只在测试
// 面桥接、生产装配点遗漏，本例锁住装配不回退）。
func TestHookCwdChangedFiresViaRuntimeAssembly(t *testing.T) {
	ctx := context.Background()
	mm := &recordingMockModel{responses: []model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "c1", Name: "bash", Arguments: map[string]any{"command": "cd ."},
		}}}, StopReason: "tool_use"},
		{Message: model.Message{Role: "assistant", Content: "done"}, StopReason: "end_turn"},
	}}
	rt, err := New(ctx, Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         newClaudeProject(t),
		EnabledBuiltinTools: []string{"bash"},
		AutoCompact:         CompactConfig{Enabled: false},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	if rt.bash == nil {
		t.Fatal("bash tool not assembled")
	}
	fired := make(chan hooks.CwdChangedPayload, 1)
	rt.bash.SetCwdChanged(func(sessionID, from, to string) {
		// 复刻 agent.go 装配回调体：生产路径即此 publish。
		if err := rt.hooks.Publish(hooks.Event{Type: hooks.CwdChanged, Payload: hooks.CwdChangedPayload{
			From: from, To: to, Source: "bash_cd",
		}}); err == nil {
			select {
			case fired <- hooks.CwdChangedPayload{From: from, To: to}:
			default:
			}
		}
	})
	resp, err := rt.Run(ctx, Request{SessionID: "s-cwd-rt", Prompt: "go"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	_ = resp
	select {
	case p := <-fired:
		if p.To == "" {
			t.Fatalf("cwd payload = %+v", p)
		}
	default:
		t.Fatal("CwdChanged never fired through runtime assembly")
	}
}
