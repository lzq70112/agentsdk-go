package plugin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestParseCommandFrontmatterExtended 守住票 03 缺口 3：allowed-tools 与 model
// frontmatter 必须解析进 Command 结构——官方 frontmatter 扩展键，丢了宿主就
// 无法收窄工具面/切模型。
func TestParseCommandFrontmatterExtended(t *testing.T) {
	cmd, err := parseCommandFile("---\ndescription: deploy\nargument-hint: <env>\nallowed-tools: Bash, Read\nmodel: haiku\n---\nDeploy $1")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(cmd.AllowedTools) != 2 || cmd.AllowedTools[0] != "Bash" || cmd.AllowedTools[1] != "Read" {
		t.Fatalf("allowed-tools mismatch: %+v", cmd.AllowedTools)
	}
	if cmd.Model != "haiku" {
		t.Fatalf("model mismatch: %q", cmd.Model)
	}
	if cmd.ArgumentHint != "<env>" || cmd.Template != "Deploy $1" {
		t.Fatalf("existing keys must survive: %+v", cmd)
	}

	// 空值/缺省 = 不收窄。
	plain, err := parseCommandFile("body only")
	if err != nil || plain.AllowedTools != nil || plain.Model != "" {
		t.Fatalf("plain command must not narrow: %+v err=%v", plain, err)
	}
	empty, err := parseCommandFile("---\nallowed-tools:\nmodel:\n---\nx")
	if err != nil || empty.AllowedTools != nil || empty.Model != "" {
		t.Fatalf("empty values must yield no narrowing: %+v err=%v", empty, err)
	}
}

// TestRenderContextBashRef 守住票 03 缺口 2 的 !cmd 面：内联命令执行取输出、
// 危险命令被 SafetyCheck 拒绝（不出现在渲染结果里）。
func TestRenderContextBashRef(t *testing.T) {
	cmd := Command{Template: "now: !{echo hello42}"}
	got := cmd.RenderContext("", "", "")
	if !strings.Contains(got, "hello42") {
		t.Fatalf("inline bash output must be inlined, got %q", got)
	}

	// 危险命令：SafetyCheck 拒绝，渲染为内联错误标记而非静默吞掉。
	danger := Command{Template: "x !{sudo rm -rf /}"}
	got = danger.RenderContext("", "", "")
	if !strings.Contains(got, "执行失败") || strings.Contains(got, "banned") == false && !strings.Contains(got, "执行失败") {
		t.Fatalf("dangerous command must be blocked with an inline marker, got %q", got)
	}
}

// TestRenderContextBashRefWindows 平台 shell 差异冒烟：Windows 走 cmd /C。
func TestRenderContextBashRefBacktickForm(t *testing.T) {
	cmd := Command{Template: "v `!echo bt-form`"}
	got := cmd.RenderContext("", "", "")
	if !strings.Contains(got, "bt-form") {
		t.Fatalf("backtick form must expand, got %q", got)
	}
}

// TestRenderContextFileRef 守住 @file：相对项目根读取内联；越出项目根拒绝。
func TestRenderContextFileRef(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("readme-body"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := Command{Template: "docs: @README.md"}
	got := cmd.RenderContext("x", root, "")
	if !strings.Contains(got, "readme-body") {
		t.Fatalf("@file content must be inlined, got %q", got)
	}

	// 越界：.. 穿越与绝对路径都必须拒绝并留标记（拒绝即不落内容）。
	escape := Command{Template: "bad @../secret.txt"}
	got = escape.RenderContext("x", root, "")
	if !strings.Contains(got, "读取失败") || strings.Contains(got, "readme-body") {
		t.Fatalf("path escape must be refused with a marker, got %q", got)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(root), "secret.txt"), []byte("leak"), 0o644); err == nil {
		abs := Command{Template: "bad @" + filepath.Join(filepath.Dir(root), "secret.txt")}
		got = abs.RenderContext("x", root, "")
		if strings.Contains(got, "leak") {
			t.Fatalf("absolute @path must be refused, got %q", got)
		}
	}
}

// TestRenderPlainKeepsLiteralArgs 纯 Render 不执行 !/@（保持既有调用方语义）。
func TestRenderPlainKeepsLiteral(t *testing.T) {
	cmd := Command{Template: "a $1 !{echo hi}"}
	if got := cmd.Render("x"); got != "a x !{echo hi}" {
		t.Fatalf("Render must keep literal template, got %q", got)
	}
}

// TestLoadStandaloneCommandsAndMerge 守住票 03 缺口 1：散置目录加载 +
// 官方优先级合并（项目 > 用户 > 插件，同名先到先得）。
func TestLoadStandaloneCommandsAndMerge(t *testing.T) {
	project := t.TempDir()
	user := t.TempDir()
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(dir, name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(project, "foo.md", "---\ndescription: project foo\n---\nproject body")
	write(project, "shared.md", "project shared")
	write(user, "bar.md", "---\ndescription: user bar\n---\nuser body")
	write(user, "shared.md", "user shared")

	projectCmds, err := LoadStandaloneCommands(project)
	if err != nil || len(projectCmds) != 2 {
		t.Fatalf("project commands: %+v err=%v", projectCmds, err)
	}
	userCmds, err := LoadStandaloneCommands(user)
	if err != nil || len(userCmds) != 2 {
		t.Fatalf("user commands: %+v err=%v", userCmds, err)
	}

	missing, err := LoadStandaloneCommands(filepath.Join(t.TempDir(), "nope"))
	if err != nil || missing != nil {
		t.Fatalf("missing dir must be empty not error: %+v err=%v", missing, err)
	}

	// 缺失目录静默跳过已在上面覆盖；这里验证官方优先级：项目 > 用户 > 插件。
	pluginCmds := []Command{{Name: "shared", Template: "plugin shared"}, {Name: "alpha", Template: "p"}}
	merged := MergeCommands(projectCmds, userCmds, pluginCmds)
	get := func(name string) Command {
		for _, c := range merged {
			if c.Name == name {
				return c
			}
		}
		t.Fatalf("missing %q in %+v", name, merged)
		return Command{}
	}
	if get("foo").Template != "project body" || get("bar").Template != "user body" {
		t.Fatalf("standalone commands must load: %+v", merged)
	}
	if get("shared").Template != "project shared" {
		t.Fatalf("project must beat user/plugin on same name, got %+v", get("shared"))
	}
	if get("alpha").Template != "p" {
		t.Fatalf("plugin-only command must survive merge: %+v", merged)
	}
}
