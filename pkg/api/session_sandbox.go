package api

import (
	"fmt"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
	"github.com/lzq70112/agentsdk-go/pkg/shellmatch"
)

// modelToolCallType 是执行门卫的调用入参类型（model.ToolCall 的类型别名，
// 与 runtimeToolExecutor.execute 入参同型）。
type modelToolCallType = model.ToolCall

// 子票 B（长线票 2026-12-30-longline-B-env-sandbox-resource）：environment
// 沙箱策略资源化的会话维度生效层。
//
// 官方 environment 语义（managed-agents choosing-an-environment）把沙箱策略
// 作为环境定义的一部分；本仓把它做成会话维度：宿主经
// Options.SessionSandboxPolicy 按会话 ID 返回该会话绑定环境资源 pin 版本的
// 沙箱策略，runtimeToolExecutor 在 deny 评估点旁按会话收紧。
//
// 增量收紧语义（只减不放）：策略只表达「额外约束」——FS AllowedPaths 是
// 追加放行目录（沙箱根之外的白名单外目录），网络/bash 白名单是非空即启用
// 的白名单门。策略不放宽任何基线（Manager FS 策略、permissions.deny、全局
// settings.Sandbox 均在各自评估点照常生效）。

// SessionSandboxPolicy 是会话级沙箱策略（environment 资源 pin 版本的运行时
// 形态；字段与 config.SandboxConfig / Options.SandboxOptions 同名同语义）。
type SessionSandboxPolicy struct {
	// AllowedPaths 是 FS 追加放行目录（绝对路径）：会话工具的路径解析在
	// 基线策略拒绝时再过本清单，命中放行、否则维持拒绝。
	AllowedPaths []string
	// NetworkAllowDomains 是出网域名白名单：非空时 webfetch/websearch 的
	// 目标 host 必须命中（* .example.com 通配，语义同 sandbox.DomainAllowList）。
	NetworkAllowDomains []string
	// BashAllowlist 是 bash 命令白名单：非 nil 时启用（nil = 不启用），
	// 命令所有段必须命中至少一条模式——模式语法与 permissions.deny 的
	// Bash selector 一致（与 bash SetCommandAllowlist 同一 shellmatch 匹配器）。
	BashAllowlist []string
	// ChildEnvAllowlist 是 bash 子进程环境白名单（长线票子票 B 遗留补接，
	// per-session）：非 nil 时该会话 bash 子进程环境仅保留名单内变量（外加
	// 系统必需项）——优先于全局 SandboxOptions.ChildEnvAllowlist 名单生效；
	// nil = 该会话沿用全局名单（零行为变化）。
	ChildEnvAllowlist []string
}

// SessionSandboxPolicyResolver 按会话返回会话级沙箱策略：nil 函数或返回 nil
// = 该会话未绑定环境资源（零行为变化）。
type SessionSandboxPolicyResolver func(sessionID string) *SessionSandboxPolicy

// sessionSandboxGate 是会话沙箱门卫（executor 每回合构造）：
// FS/network 策略惰性编译自 pin 快照（每回合一次），bash 白名单惰性编译。
type sessionSandboxGate struct {
	policy *SessionSandboxPolicy
	fs     *sandbox.FileSystemAllowList
	net    *sandbox.DomainAllowList
	// bashPatterns 是编译后的命令白名单（nil = 未启用）；bashAllowEnabled
	// 区分「未配置」（不拦）与「空切片」（全禁）。
	bashPatterns     []shellmatch.Pattern
	bashAllowEnabled bool
}

func newSessionSandboxGate(p *SessionSandboxPolicy) *sessionSandboxGate {
	if p == nil {
		return nil
	}
	g := &sessionSandboxGate{policy: p}
	if len(p.AllowedPaths) > 0 {
		g.fs = sandbox.NewFileSystemAllowList("")
		for _, dir := range p.AllowedPaths {
			if d := strings.TrimSpace(dir); d != "" {
				g.fs.Allow(d)
			}
		}
	}
	if len(p.NetworkAllowDomains) > 0 {
		g.net = sandbox.NewDomainAllowList(p.NetworkAllowDomains...)
	}
	if p.BashAllowlist != nil {
		g.bashAllowEnabled = true
		for _, pattern := range p.BashAllowlist {
			if pattern = strings.TrimSpace(pattern); pattern != "" {
				g.bashPatterns = append(g.bashPatterns, shellmatch.Compile(pattern))
			}
		}
	}
	return g
}

// sessionSandboxFilePathTools 是文件类工具与其路径参数键（值解析基准与
// 各工具自身一致：相对路径按工具层解析，门卫只校验参数原文可解析出的
// 绝对形态——相对路径按 executor root 基准 join，与 bashWriteGuard 同口径）。
var sessionSandboxFilePathTools = map[string]string{
	"read":          "file_path",
	"write":         "file_path",
	"edit":          "file_path",
	"notebook_edit": "notebook_path",
	"view_image":    "path",
	"glob":          "path",
	"grep":          "path",
}

// sessionSandboxNetTools 是出网类工具与其 URL 参数键。
var sessionSandboxNetTools = map[string]string{
	"webfetch":  "url",
	"websearch": "url",
}

// enforceSessionSandbox 评估会话沙箱策略，命中返回拒绝错误（nil/未配置/
// 未命中规则 = 放行）。评估点：permissions.deny 之后、权限模式之前——
// 会话沙箱是环境属性而非用户授权，先于 mode；被拒的调用不触发 hook 副作用
// （与 deny 同款约束）。
func (t *runtimeToolExecutor) enforceSessionSandbox(call modelToolCallType) error {
	if t.sessionSandbox == nil {
		return nil
	}
	p := t.sessionSandbox(t.sessionID)
	if p == nil {
		return nil
	}
	g := newSessionSandboxGate(p)
	canon := canonicalToolName(call.Name)

	// bash：命令白名单（复用 shellmatch 段语义，与 permissions.deny/bash
	// SetCommandAllowlist 同一匹配器——避免两套白名单语义漂移）。
	if canon == "bash" {
		if !g.bashAllowEnabled {
			return nil
		}
		cmd, _ := call.Arguments["command"].(string)
		if strings.TrimSpace(cmd) == "" {
			return nil
		}
		if !bashAllowlistPatternsMatch(cmd, g.bashPatterns) {
			return fmt.Errorf("%w: denied by session sandbox policy (environment resource): command %q is not in the session bash allowlist", ErrToolUseDenied, firstLine(cmd))
		}
		return nil
	}

	// webfetch/websearch：出网域名白名单。
	if key, ok := sessionSandboxNetTools[canon]; ok && g.net != nil {
		rawURL, _ := call.Arguments[key].(string)
		u, err := url.Parse(strings.TrimSpace(rawURL))
		if err != nil || u == nil || u.Hostname() == "" {
			// 取不到 host 的非法 URL 不由门卫拦（工具侧自行报错，与 deny 规则同口径）。
			return nil
		}
		if err := g.net.Validate(u.Hostname()); err != nil {
			return fmt.Errorf("%w: denied by session sandbox policy (environment resource): host %q is not in the session network allowlist", ErrToolUseDenied, u.Hostname())
		}
		return nil
	}

	// 文件类工具：基线策略拒绝时再过会话追加放行清单（只减不放——清单只
	// 能放行，不能新增拒绝；基线拒绝之外不加新边界）。
	if key, ok := sessionSandboxFilePathTools[canon]; ok && g.fs != nil && t.sandboxPolicy != nil {
		raw, _ := call.Arguments[key].(string)
		candidate := strings.TrimSpace(raw)
		if candidate == "" {
			return nil
		}
		baselineErr := t.sandboxPolicy.Validate(joinSandboxPath(t.root, candidate))
		if baselineErr == nil {
			return nil // 基线放行
		}
		if err := g.fs.Validate(joinSandboxPath(t.root, candidate)); err != nil {
			// 票 T31 #83：错误信息带上基线拒绝原因（wrap 原错误），宿主可诊断
			// 是基线策略还是会话清单导致拒绝，而非只给笼统的「基线外」文案。
			return fmt.Errorf("%w: denied by session sandbox policy (environment resource): path %q is outside the sandbox root and the session allowed paths (baseline: %v)", ErrToolUseDenied, candidate, baselineErr)
		}
	}
	return nil
}

// joinSandboxPath 以 executor root 为基准解析候选路径（绝对路径原样 Clean，
// 相对路径 join root），与 bashWriteGuard.checkPath 同口径。
func joinSandboxPath(root, candidate string) string {
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(root, candidate)
	}
	return filepath.Clean(candidate)
}

// applySessionChildEnvAllowlist 把会话沙箱策略的 ChildEnvAllowlist 段落到
// bash 实例的会话级覆盖（长线票子票 B 遗留补接，per-session）：宿主按会话
// 绑定 environment 资源 pin 版本下发名单，bash 子进程环境按执行 ctx 的会话
// ID 应用。策略未绑定或未配置该段（nil）时清覆盖回落全局名单——pin 版本
// 漂移/解绑后覆盖不留残留。bashTool 为 nil（tools 自定义）时无操作。
func (t *runtimeToolExecutor) applySessionChildEnvAllowlist() {
	if t.bashTool == nil || t.sessionSandbox == nil {
		return
	}
	p := t.sessionSandbox(t.sessionID)
	if p == nil || p.ChildEnvAllowlist == nil {
		t.bashTool.SetChildEnvAllowlistForSession(t.sessionID, nil)
		return
	}
	t.bashTool.SetChildEnvAllowlistForSession(t.sessionID, p.ChildEnvAllowlist)
}

// firstLine 取命令首行（拒绝文案里的命令原文截断）。
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// bashAllowlistPatternsMatch 与 toolbuiltin 的 bashAllowlistMatches 同语义：
// 所有段命中至少一条模式才放行（纯赋值段跳过，间接执行恒拒）。
func bashAllowlistPatternsMatch(cmd string, patterns []shellmatch.Pattern) bool {
	if len(patterns) == 0 {
		return false
	}
	segs := shellmatch.SplitSegments(cmd)
	if len(segs) == 0 {
		return false
	}
	for _, seg := range segs {
		if strings.TrimSpace(shellmatch.StripEnvPrefixes(seg)) == "" || shellmatch.IsBareAssignment(seg) {
			continue
		}
		if shellmatch.HasIndirectExecution(seg) {
			return false
		}
		matched := false
		for _, p := range patterns {
			if p.MatchSegment(seg) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}
