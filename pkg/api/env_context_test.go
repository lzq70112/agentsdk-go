package api

import (
	"strings"
	"testing"
)

func TestBuildEnvironmentSectionBasics(t *testing.T) {
	out := buildEnvironmentSection("D:/Works/demo", "", nil)
	if !strings.Contains(out, "# Environment") {
		t.Fatalf("missing heading: %q", out)
	}
	if !strings.Contains(out, "- Working directory: D:/Works/demo") {
		t.Fatalf("missing working directory: %q", out)
	}
	if !strings.Contains(out, "- Platform: ") {
		t.Fatalf("missing platform: %q", out)
	}
	if !strings.Contains(out, "- Current date: ") {
		t.Fatalf("missing date: %q", out)
	}
	if strings.Contains(out, "Sandbox root") {
		t.Fatalf("sandbox root should be omitted when empty: %q", out)
	}
	if strings.Contains(out, "Command restrictions") {
		t.Fatalf("deny section should be omitted without rules: %q", out)
	}
}

func TestBuildEnvironmentSectionSandboxRoot(t *testing.T) {
	out := buildEnvironmentSection("/proj", "/sandbox", nil)
	if !strings.Contains(out, "- Sandbox root: /sandbox") {
		t.Fatalf("missing sandbox root: %q", out)
	}
}

func TestBuildEnvironmentSectionNonGit(t *testing.T) {
	// pkg/api 下无 .git：应报 false 且不做 git exec。
	out := buildEnvironmentSection(".", "", nil)
	if !strings.Contains(out, "- Is a git repository: false") {
		t.Fatalf("expected non-git report: %q", out)
	}
	if strings.Contains(out, "Main branch") || strings.Contains(out, "Git remote") {
		t.Fatalf("non-git repo should omit git details: %q", out)
	}
}

func TestBuildEnvironmentSectionGitRepo(t *testing.T) {
	dir := t.TempDir()
	if runProbe(dir, "git", "init", "-q") == "" && runProbe(dir, "git", "status") == "" {
		t.Skip("git unavailable")
	}
	out := buildEnvironmentSection(dir, "", nil)
	if !strings.Contains(out, "- Is a git repository: true") {
		t.Fatalf("expected git report: %q", out)
	}
}

// TestBuildEnvironmentSectionDenyRules 四种已编译形态都要渲染原文+说明；
// unenforceable 规则（畸形）不得出现——它们不会真拦截。文件路径 deny 规则
//（票 03）可执行，进清单渲染。
func TestBuildEnvironmentSectionDenyRules(t *testing.T) {
	out := buildEnvironmentSection("/proj", "", []string{
		"Bash(ssh:*)",
		"Bash(scp:*)",
		"Bash(docker ps)",
		"Bash(docker * ps)",
		"Bash",
		"Read(secret.md)",
		"Bash((bad",
	})
	for _, want := range []string{
		"## Command restrictions (permissions.deny — active rules)",
		"- Bash(ssh:*) — 以 ssh 开头的命令一律拒绝",
		"- Bash(scp:*) — 以 scp 开头的命令一律拒绝",
		"- Bash(docker ps) — 命令与 docker ps 完全一致时拒绝",
		"- Bash(docker * ps) — 命令匹配 docker * ps（* 为通配段）时拒绝",
		"- Bash — 该工具一律拒绝",
		"- Read(secret.md) — 路径匹配 secret.md 时拒绝",
		"不要尝试",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
	for _, banned := range []string{"Bash((bad"} {
		if strings.Contains(out, banned) {
			t.Fatalf("unenforceable rule %q should be omitted: %q", banned, out)
		}
	}
}
