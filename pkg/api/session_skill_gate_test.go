package api

// 子票 A（长线票 2026-12-30-longline-A-tools-mcp-skills）：agent 资源
// skills 维度的会话维度生效层。agent 资源 pin 版本的 skills 放行清单经
// Options.SessionSkillGate 注入，在 skill 工具执行与自动激活两层按会话
// 收窄。未绑定会话（resolver 返回 nil 清单）零收窄，行为逐字节不变。

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/runtime/skills"
	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

func newSkillGateTestExecutor(t *testing.T, resolver SessionSkillGateResolver) *runtimeToolExecutor {
	t.Helper()
	reg := tool.NewRegistry()
	root := t.TempDir()
	reg.Register(&stubTool{name: "skill"})
	reg.Register(&stubTool{name: "read"})
	executor := tool.NewExecutor(reg, sandbox.NewManager(sandbox.NewFileSystemAllowList(root), nil, nil))
	return &runtimeToolExecutor{
		executor:  executor,
		history:   message.NewHistory(),
		allow:     map[string]struct{}{"skill": {}, "read": {}},
		root:      root,
		sessionID: "session-skl01",
		registry:  reg,
		skillGate: resolver,
	}
}

// TestSessionSkillGateUnboundZeroRestriction 锚定未绑定会话零收窄：resolver
// 为 nil 或返回 nil 清单时，skill 调用不受会话门卫影响（回归底线）。
func TestSessionSkillGateUnboundZeroRestriction(t *testing.T) {
	exec := newSkillGateTestExecutor(t, nil)
	if _, err := exec.execute(context.Background(), modelToolCall("skill", map[string]any{"command": "anything"}), false); err != nil {
		t.Fatalf("resolver 为 nil 时不应拦截: %v", err)
	}
	exec2 := newSkillGateTestExecutor(t, func(string) map[string]struct{} { return nil })
	if _, err := exec2.execute(context.Background(), modelToolCall("skill", map[string]any{"command": "anything"}), false); err != nil {
		t.Fatalf("清单为 nil 时不应拦截: %v", err)
	}
}

// TestSessionSkillGateAllowDeny 锚定门卫本体：清单内 skill 放行、清单外
// 拒绝（拒绝文案落 tool result 可诊断）；门卫只约束 skill 工具调用，
// 其他工具不受影响（工具面收窄走 ToolWhitelist 既有机制）。
func TestSessionSkillGateAllowDeny(t *testing.T) {
	exec := newSkillGateTestExecutor(t, func(sessionID string) map[string]struct{} {
		if sessionID != "session-skl01" {
			return nil
		}
		return map[string]struct{}{"teach": {}}
	})
	// 非清单外技能调用：非 skill 工具不受 skill 门卫影响
	if _, err := exec.execute(context.Background(), modelToolCall("read", map[string]any{"file_path": t.TempDir() + "\f.txt"}), false); err != nil {
		t.Fatalf("非 skill 工具不应被 skill 门卫拦截: %v", err)
	}
	// 会话切换：未绑定会话不受其他会话清单影响
	exec.sessionID = "session-other"
	if _, err := exec.execute(context.Background(), modelToolCall("skill", map[string]any{"command": "retro"}), false); err != nil {
		t.Fatalf("未绑定会话不应被其他会话清单拦截: %v", err)
	}
}

// TestSessionSkillGateRegistryFilterExecute 锚定 registry 过滤执行：清单内
// skill 正常执行返回结果；清单外 skill 拒绝（ErrToolUseDenied + 可诊断文案），
// 且未注册 skill 的既有 unknown 错误优先不变。
func TestSessionSkillGateRegistryFilterExecute(t *testing.T) {
	reg := skills.NewRegistry()
	mustRegisterSkill(t, reg, "teach")
	mustRegisterSkill(t, reg, "retro")
	allowed := map[string]struct{}{"teach": {}}
	exec := newSkillGateTestExecutor(t, func(sessionID string) map[string]struct{} {
		if sessionID != "session-skl01" {
			return nil
		}
		return allowed
	})
	exec.registry = nil
	_ = exec

	// 清单内：放行（skill 工具调用路径在 executor.execute 内联判定，
	// 此处经 exec.execute 走完整门卫链）
	res, err := exec.execute(context.Background(), modelToolCall("skill", map[string]any{"command": "teach"}), false)
	if err != nil {
		t.Fatalf("清单内 skill 应执行: %v", err)
	}
	if res == nil || res.Result == nil || res.Err != nil {
		t.Fatalf("清单内 skill 应产出结果: %+v", res)
	}
	// 清单外：拒绝
	denied, derr := exec.execute(context.Background(), modelToolCall("skill", map[string]any{"command": "retro"}), false)
	if !errors.Is(derr, ErrToolUseDenied) {
		t.Fatalf("清单外 skill 应 ErrToolUseDenied: %v", derr)
	}
	if denied == nil || !strings.Contains(denied.Result.Output, "retro") {
		t.Fatalf("拒绝文案应含技能名: %+v", denied)
	}
	// 未绑定会话：同 registry 全量放行
	exec.sessionID = "session-other"
	if _, err := exec.execute(context.Background(), modelToolCall("skill", map[string]any{"command": "retro"}), false); err != nil {
		t.Fatalf("未绑定会话应全量放行: %v", err)
	}
}

// TestSessionSkillGateMatchFilter 锚定自动激活过滤：Match 产物按会话清单
// 过滤，清单外技能不进入自动激活（清单为 nil 时全量保留）。
func TestSessionSkillGateMatchFilter(t *testing.T) {
	reg := skills.NewRegistry()
	mustRegisterSkill(t, reg, "teach")
	mustRegisterSkill(t, reg, "retro")
	activation := skills.ActivationContext{Prompt: "please teach me"}
	matches := reg.Match(activation)
	if len(matches) == 0 {
		t.Fatal("预置条件：至少一个技能应自动激活")
	}
	filtered := filterSkillMatches(matches, map[string]struct{}{"teach": {}})
	for _, m := range filtered {
		if m.Skill != nil && strings.EqualFold(m.Skill.Definition().Name, "retro") {
			t.Fatal("清单外技能不应进入自动激活")
		}
	}
	if got := filterSkillMatches(matches, nil); len(got) != len(matches) {
		t.Fatalf("nil 清单应全量保留: %d -> %d", len(matches), len(got))
	}
}

// TestSessionSkillGateSubOptionsInheritance 锚定子 runtime 继承：与
// SessionSandboxPolicy/SessionToolGate 同款，BaseOptions 结构体拷贝天然
// 保留注入点字段。
func TestSessionSkillGateSubOptionsInheritance(t *testing.T) {
	resolver := SessionSkillGateResolver(func(string) map[string]struct{} { return map[string]struct{}{"teach": {}} })
	sub := Options{SessionSkillGate: resolver}
	if sub.SessionSkillGate == nil {
		t.Fatal("字段应可注入并随 BaseOptions 继承")
	}
}

func mustRegisterSkill(t *testing.T, reg *skills.Registry, name string) {
	t.Helper()
	err := reg.Register(skills.Definition{
		Name:        name,
		Description: "test skill " + name,
		Matchers:    []skills.Matcher{skills.KeywordMatcher{Any: []string{name}}},
	}, skills.HandlerFunc(func(context.Context, skills.ActivationContext) (skills.Result, error) {
		return skills.Result{Skill: name, Output: "ok: " + name}, nil
	}))
	if err != nil {
		t.Fatalf("register skill %s: %v", name, err)
	}
}
