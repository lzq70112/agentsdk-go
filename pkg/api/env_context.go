package api

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/sysproc"
)

// envProbeTimeout 是单个环境探测命令的上限。环境探测是尽力而为的：任何
// 一步失败都静默省略对应行，绝不允许环境采集阻塞或失败 runtime 初始化。
const envProbeTimeout = 1500 * time.Millisecond

// buildEnvironmentSection 采集本 SDK 自身的运行环境上下文（working directory、
// git 状态、平台、shell、日期、deny 清单）：模型不知道自己 cwd、平台、git 状态
// 时只能靠猜，文件路径与 shell 语义随之打偏。denyRules 是 settings.Permissions.Deny
// 原文：deny 拦截发生在执行层，模型只能事后看到"被拒"报错，把生效清单写进
// 系统提示让它在第一次调用前就知道哪些命令模式必拒，从源头减少误试。
func buildEnvironmentSection(projectRoot, sandboxRoot string, denyRules []string) string {
	var b strings.Builder
	b.WriteString("# Environment\n\n")
	b.WriteString("You have been invoked in the following environment:\n\n")
	b.WriteString(fmt.Sprintf("- Working directory: %s\n", projectRoot))
	if sandboxRoot != "" && sandboxRoot != projectRoot {
		b.WriteString(fmt.Sprintf("- Sandbox root: %s\n", sandboxRoot))
	}
	writeGitInfo(&b, projectRoot)
	b.WriteString(fmt.Sprintf("- Platform: %s/%s\n", runtime.GOOS, runtime.GOARCH))
	if osVer := probeOSVersion(); osVer != "" {
		b.WriteString(fmt.Sprintf("- OS Version: %s\n", osVer))
	}
	if shell := probeShell(); shell != "" {
		b.WriteString(fmt.Sprintf("- Shell: %s\n", shell))
	}
	b.WriteString(fmt.Sprintf("- Current date: %s\n", time.Now().Format("2006-01-02")))
	writeDenyRules(&b, denyRules)
	return b.String()
}

// writeDenyRules 渲染 deny 清单小节。清单条目取规则原文（保住 Bash(ssh:*)
// 这类原始拼写），但逐条说明复用 compileDenyRules 的形态分类生成——避免第
// 二套形态判断与拦截层语义漂移。unenforceable 规则（畸形、非 bash 工具的
// selector）不进清单：它们不会真的拦截，写成"会被拒绝"反而教模型绕开不
// 存在的限制。无生效规则时整段省略。
func writeDenyRules(b *strings.Builder, denyRules []string) {
	compiled, _ := compileDenyRules(denyRules)
	if len(compiled) == 0 {
		return
	}
	b.WriteString("\n## Command restrictions (permissions.deny — active rules)\n\n")
	for _, rule := range compiled {
		line := "- " + rule.raw
		if gloss := denyRuleGloss(rule); gloss != "" {
			line += " — " + gloss
		}
		b.WriteString(line + "\n")
	}
	b.WriteString("\n模型注意：以上命令模式会被拒绝且不会执行，请从一开始就选用替代路径（如可用的 MCP 工具），不要尝试。\n")
}

// denyRuleGloss 按 denyKind 生成一句中文说明，让模型不必拆解 shellmatch
// 语法就能理解匹配范围。仅覆盖四种已编译形态；kind 由 compileDenyRules 判定。
func denyRuleGloss(rule denyRule) string {
	switch rule.kind {
	case denyBare:
		return "该工具一律拒绝"
	case denyPrefix:
		return "以 " + strings.TrimSuffix(denySelectorTarget(rule.raw), ":*") + " 开头的命令一律拒绝"
	case denyExact:
		return "命令与 " + denySelectorTarget(rule.raw) + " 完全一致时拒绝"
	case denyWildcard:
		return "命令匹配 " + denySelectorTarget(rule.raw) + "（* 为通配段）时拒绝"
	case denyFilePath:
		return "路径匹配 " + denySelectorTarget(rule.raw) + " 时拒绝"
	}
	return ""
}

// denySelectorTarget 从 "Tool(selector)" 原文中取 selector 部分。仅对已通过
// compileDenyRules 校验的 selector 规则调用（恰有一对括号且以 ) 结尾）。
func denySelectorTarget(raw string) string {
	open := strings.IndexRune(raw, '(')
	return strings.TrimSpace(raw[open+1 : len(raw)-1])
}

// writeGitInfo 报告 git 仓库状态。非 git 目录零 exec：.git 存在性检测先行。
func writeGitInfo(b *strings.Builder, projectRoot string) {
	if _, err := os.Stat(filepath.Join(projectRoot, ".git")); err != nil {
		b.WriteString("- Is a git repository: false\n")
		return
	}
	b.WriteString("- Is a git repository: true\n")
	// 分支行（票 33 #97）：origin/HEAD 探测在 detached HEAD 下会输出字面
	// "HEAD"，语义错误。探测到 "HEAD" 时改报实际 commit sha，让模型拿到
	// 可用的定位信息而不是无效分支名。
	branch := runProbe(projectRoot, "git", "rev-parse", "--abbrev-ref", "origin/HEAD")
	if branch == "" {
		branch = runProbe(projectRoot, "git", "rev-parse", "--abbrev-ref", "HEAD")
	}
	if branch == "HEAD" {
		if sha := runProbe(projectRoot, "git", "rev-parse", "HEAD"); sha != "" {
			branch = sha
		}
	}
	if branch != "" {
		b.WriteString(fmt.Sprintf("- Main branch: %s\n", branch))
	}
	if out := runProbe(projectRoot, "git", "remote", "get-url", "origin"); out != "" {
		b.WriteString(fmt.Sprintf("- Git remote: %s\n", out))
	}
}

// probeOSVersion 尽力而为取 OS 版本：Windows 用 cmd /c ver，其余 uname -sr。
func probeOSVersion() string {
	if runtime.GOOS == "windows" {
		out := runProbe("", "cmd", "/c", "ver")
		if i := strings.Index(out, "[Version "); i >= 0 {
			if j := strings.Index(out[i:], "]"); j > 0 {
				return "Windows (" + out[i+len("[Version "):i+j] + ")"
			}
		}
		return ""
	}
	return runProbe("", "uname", "-sr")
}

// probeShell 报告实际 shell：优先 SHELL（Git Bash/Unix），Windows 回退 ComSpec。
func probeShell() string {
	if s := os.Getenv("SHELL"); s != "" {
		return filepath.Base(s)
	}
	if s := os.Getenv("ComSpec"); s != "" {
		return filepath.Base(s)
	}
	return ""
}

// runProbe 在 dir 下执行探测命令，超时或失败返回空串。
func runProbe(dir, name string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), envProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	sysproc.HideConsole(cmd)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
