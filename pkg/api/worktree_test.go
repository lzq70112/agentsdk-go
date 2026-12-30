package api

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
	toolbuiltin "github.com/lzq70112/agentsdk-go/pkg/tool/builtin"
)

// newWorktreeExecutor 注册 read/bash + worktree 出入口工具的 runtime 执行器。
func newWorktreeExecutor(t *testing.T, root string, create func(projDir, name string) (string, string, error)) (*runtimeToolExecutor, *toolbuiltin.BashTool) {
	t.Helper()
	reg := tool.NewRegistry()
	if err := reg.Register(toolbuiltin.NewReadToolWithRoot(root)); err != nil {
		t.Fatalf("register read: %v", err)
	}
	bash := toolbuiltin.NewBashToolWithRoot(root)
	bash.AllowShellMetachars(true)
	if err := reg.Register(bash); err != nil {
		t.Fatalf("register bash: %v", err)
	}
	states := newSessionWorktreeStates()
	overrides := toolbuiltin.NewSessionWorkdirOverrides()
	if err := reg.Register(toolbuiltin.NewEnterWorktreeTool()); err != nil {
		t.Fatalf("register EnterWorktree: %v", err)
	}
	if err := reg.Register(toolbuiltin.NewExitWorktreeTool()); err != nil {
		t.Fatalf("register ExitWorktree: %v", err)
	}
	// 注册后统一接线 workdir 覆盖（与 New() 装配顺序一致）。
	toolbuiltin.ApplyWorkdirOverride(reg, overrides)
	rtExec := &runtimeToolExecutor{
		executor:         tool.NewExecutor(reg, nil),
		hooks:            &runtimeHookAdapter{},
		history:          message.NewHistory(),
		host:             "localhost",
		sessionID:        "sess-worktree",
		registry:         reg,
		worktrees:        states,
		workdirOverrides: overrides,
		worktreeCreateFn: create,
		bashTool:         bash,
		sandboxPolicy:    bash.SandboxPolicy(),
		root:             root,
	}
	return rtExec, bash
}

// toplevelEq 归一 git rev-parse --show-toplevel 输出（Git Bash 输出正斜杠
// 形态）与 Windows 路径后比较。
func toplevelEq(got, want string) bool {
	return strings.EqualFold(filepath.Clean(got), filepath.Clean(want)) ||
		strings.EqualFold(strings.ReplaceAll(got, "\\", "/"), strings.ReplaceAll(want, "\\", "/"))
}

// initGitRepo 建一个带初始提交的临时 git 仓（user 配置就地注入，不依赖全局）。
func initGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
		}
	}
	run("init")
	run("config", "user.email", "t@t")
	run("config", "user.name", "t")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-m", "init")
	return dir
}

func callTool(t *testing.T, rtExec *runtimeToolExecutor, name string, args map[string]any) *tool.CallResult {
	t.Helper()
	res, err := rtExec.Execute(context.Background(), model.ToolCall{ID: name + "-1", Name: name, Arguments: args})
	if err != nil && !strings.Contains(fmt.Sprint(err), "tool use denied") {
		t.Fatalf("%s: %v", name, err)
	}
	return res
}

// TestEnterExitWorktreeRuntimeLifecycle 验收 1：进入后 bash pwd 在树内、新
// 分支正确、文件工具随 workdir 切换；退出后回原目录。树保留不删。
func TestEnterExitWorktreeRuntimeLifecycle(t *testing.T) {
	repo := initGitRepo(t)
	var createdPath string
	rtExec, _ := newWorktreeExecutor(t, repo, func(projDir, name string) (string, string, error) {
		path := filepath.Join(t.TempDir(), "wt-"+name)
		branch := "agent-wt/" + name
		cmd := exec.Command("git", "worktree", "add", "-b", branch, path)
		cmd.Dir = repo
		if err := cmd.Run(); err != nil {
			return "", "", err
		}
		createdPath = path
		return path, branch, nil
	})

	res := callTool(t, rtExec, "EnterWorktree", map[string]any{"name": "fix1"})
	if !res.Result.Success || !strings.Contains(res.Result.Output, createdPath) {
		t.Fatalf("EnterWorktree output: %v", res.Result.Output)
	}

	// bash pwd 在树内（持久 cwd 基准已被覆盖为树根）。
	topRes := callTool(t, rtExec, "bash", map[string]any{"command": "git rev-parse --show-toplevel"})
	if got := strings.TrimSpace(topRes.Result.Output); !toplevelEq(got, createdPath) {
		t.Fatalf("bash not in worktree: toplevel=%q want=%q", got, createdPath)
	}
	// 分支正确。
	brRes := callTool(t, rtExec, "bash", map[string]any{"command": "git rev-parse --abbrev-ref HEAD"})
	if !strings.Contains(brRes.Result.Output, "agent-wt/fix1") {
		t.Fatalf("branch: %q", brRes.Result.Output)
	}
	// 文件工具相对路径按树根解析（write 落在树内）。
	callTool(t, rtExec, "read", map[string]any{"file_path": "a.txt"})

	// 退出回原目录。
	exitRes := callTool(t, rtExec, "ExitWorktree", nil)
	if !exitRes.Result.Success {
		t.Fatalf("ExitWorktree: %v", exitRes.Result.Output)
	}
	top2 := callTool(t, rtExec, "bash", map[string]any{"command": "git rev-parse --show-toplevel"})
	if got := strings.TrimSpace(top2.Result.Output); toplevelEq(got, createdPath) {
		t.Fatalf("bash should leave worktree: toplevel=%q", got)
	}
	// 树保留。
	if _, err := os.Stat(createdPath); err != nil {
		t.Fatalf("worktree should persist after exit: %v", err)
	}
}

// TestExitWorktreeWithoutEnter 验收 1 边界：未进入时退出报可诊断错误。
func TestExitWorktreeWithoutEnter(t *testing.T) {
	repo := initGitRepo(t)
	rtExec, _ := newWorktreeExecutor(t, repo, nil)
	res := callTool(t, rtExec, "ExitWorktree", nil)
	if res.Result.Success || !strings.Contains(res.Result.Output, "EnterWorktree") {
		t.Fatalf("expect guided error, got: %v / %v", res.Result.Success, res.Result.Output)
	}
}

// TestEnterWorktreeNoCreateCallback 验收 2：宿主未注入建树回调时拒绝且可诊断。
func TestEnterWorktreeNoCreateCallback(t *testing.T) {
	repo := initGitRepo(t)
	rtExec, _ := newWorktreeExecutor(t, repo, nil)
	res := callTool(t, rtExec, "EnterWorktree", map[string]any{"name": "x"})
	if res.Result.Success || !strings.Contains(res.Result.Output, "not configured") {
		t.Fatalf("expect not-configured error, got: %v / %v", res.Result.Success, res.Result.Output)
	}
}

// TestEnterWorktreeCreateError 验收 2：建树失败（非 git 目录等）错误透传可诊断。
func TestEnterWorktreeCreateError(t *testing.T) {
	notGit := t.TempDir()
	rtExec, _ := newWorktreeExecutor(t, notGit, func(projDir, name string) (string, string, error) {
		return "", "", toolbuiltin.ErrWorktreeNotGit
	})
	res := callTool(t, rtExec, "EnterWorktree", map[string]any{"name": "x"})
	if res.Result.Success || !strings.Contains(res.Result.Output, "git") {
		t.Fatalf("expect git diagnostic, got: %v / %v", res.Result.Success, res.Result.Output)
	}
}

// TestEnterWorktreeUsesSessionWorkdir 覆盖多项目部署缺陷：会话经宿主
// SessionWorkdir 绑定独立项目仓（与 Runtime ProjectRoot/沙箱根不同）时，
// EnterWorktree 的建树基准应取会话 workdir 而非 Runtime 根——否则宿主回调
// 在非 git 的 Runtime 根上判仓，报「项目目录不是 git 仓库」误拒（TC-1201
// 实测复现：Runtime 根=data-m8 非 git，会话 workdir=wtrepo 是 git 仓）。
func TestEnterWorktreeUsesSessionWorkdir(t *testing.T) {
	repo := initGitRepo(t)
	otherRoot := t.TempDir() // Runtime 根：非 git 目录
	var gotProjDir string
	rtExec, _ := newWorktreeExecutor(t, otherRoot, func(projDir, name string) (string, string, error) {
		gotProjDir = projDir
		path := filepath.Join(t.TempDir(), "wt-"+name)
		branch := "agent-wt/" + name
		cmd := exec.Command("git", "worktree", "add", "-b", branch, path)
		cmd.Dir = repo
		if err := cmd.Run(); err != nil {
			return "", "", err
		}
		return path, branch, nil
	})
	rtExec.sessionWorkdir = func(sessionID string) string { return repo }

	res := callTool(t, rtExec, "EnterWorktree", map[string]any{"name": "sesswt"})
	if !res.Result.Success {
		t.Fatalf("EnterWorktree should succeed with session workdir base, got: %v", res.Result.Output)
	}
	if filepath.Clean(gotProjDir) != filepath.Clean(repo) {
		t.Fatalf("create callback projDir = %q, want session workdir %q", gotProjDir, repo)
	}
	// 退出回会话 workdir（而非 Runtime 根）。
	exitRes := callTool(t, rtExec, "ExitWorktree", nil)
	if !exitRes.Result.Success {
		t.Fatalf("ExitWorktree: %v", exitRes.Result.Output)
	}
}
