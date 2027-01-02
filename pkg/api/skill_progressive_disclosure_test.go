package api

// 票 skill-progressive-disclosure：skill 预加载改渐进披露。
// 生产实证（2027-01-02）：60+ 无 matchers 的 SKILL.md 全文拼进单条 user
// 消息，实测 449,721 字符。本组测试锚定：预加载段不再携带 SKILL.md 正文
// （全文只经 skill 工具按需加载）、激活提示轻量、程序化 handler 输出的
// 兜底护栏（单条上限截断 + 总量预算硬上限）。

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/runtime/skills"
	toolbuiltin "github.com/lzq70112/agentsdk-go/pkg/tool/builtin"
)

// writeProgressiveSkill 写一个文件型 skill：body 首行带唯一标记，其余为
// 填充（≈5KB），用于泄漏检测与体积红线断言。
func writeProgressiveSkill(t *testing.T, root, name string) {
	t.Helper()
	dir := filepath.Join(root, ".agents", "skills", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	body := fmt.Sprintf("PROG-BODY-%s\n%s\n", name, strings.Repeat("filler "+name+" ", 500))
	md := fmt.Sprintf("---\nname: %s\ndescription: progressive disclosure fixture %s\n---\n%s", name, name, body)
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(md), 0o600); err != nil {
		t.Fatalf("write SKILL.md %s: %v", name, err)
	}
}

func mustRegisterLoadedSkills(t *testing.T, root string) *skills.Registry {
	t.Helper()
	regs, errs := skills.LoadFromFS(skills.LoaderOptions{ProjectRoot: root})
	if len(errs) != 0 {
		t.Fatalf("load skills: %v", errs)
	}
	if len(regs) == 0 {
		t.Fatal("precondition: no skills loaded")
	}
	reg := skills.NewRegistry()
	for _, r := range regs {
		if err := reg.Register(r.Definition, r.Handler); err != nil {
			t.Fatalf("register %s: %v", r.Definition.Name, err)
		}
	}
	return reg
}

// TestSkillPreloadProgressiveDisclosure60Plus 锚定生产红线：65 个文件型
// skill（无 matchers，T28 默认参与自动激活 → 激活集=全库）在普通回合的
// 预加载注入不随 skill 库线性增长——SKILL.md 正文一律不进 prompt，注入
// 体积锚定生产案例 449,721 字符的 5% 红线（22,486 字符）之下。
func TestSkillPreloadProgressiveDisclosure60Plus(t *testing.T) {
	root := t.TempDir()
	const skillCount = 65
	for i := 0; i < skillCount; i++ {
		writeProgressiveSkill(t, root, fmt.Sprintf("prog-skill-%02d", i))
	}
	reg := mustRegisterLoadedSkills(t, root)

	rt := &Runtime{opts: Options{skReg: reg}}
	prompt := "ordinary turn prompt"
	_, after, err := rt.executeSkills(context.Background(), prompt, skills.ActivationContext{Prompt: prompt}, &Request{})
	if err != nil {
		t.Fatalf("executeSkills: %v", err)
	}

	// 正文零泄漏：任一 skill 的正文标记不得出现在 prompt。
	for i := 0; i < skillCount; i++ {
		if strings.Contains(after, fmt.Sprintf("PROG-BODY-prog-skill-%02d", i)) {
			t.Fatalf("SKILL.md body leaked into preload prompt (skill %02d)", i)
		}
	}
	// 激活提示在场且带名单（name+description 全量清单由 system prompt 的
	// "# Available skills" 段承载，user 侧只留轻量激活提示）。
	if !strings.Contains(after, "<skill-activation>") {
		t.Fatalf("activation notice missing, got: %.200s", after)
	}
	if !strings.Contains(after, "prog-skill-00") {
		t.Fatal("activation notice should list activated skill names")
	}
	// 体积红线：增长有界 + 绝对值低于生产案例 5%（22,486 字符）。
	growth := len(after) - len(prompt)
	t.Logf("preload injection for %d skills: %d bytes (prompt %d)", skillCount, growth, len(prompt))
	if growth > 4096 {
		t.Fatalf("preload injection grows with skill library: %d bytes for %d skills", growth, skillCount)
	}
	if len(after) >= 22486 {
		t.Fatalf("injection exceeds production red line 22486: %d", len(after))
	}
}

// TestSkillToolLoadsFullBodyOnce 锚定按需加载通道：预加载段不带正文，
// skill 工具的 tool result 恰好携带全文一次（渐进披露的两端）。
func TestSkillToolLoadsFullBodyOnce(t *testing.T) {
	root := t.TempDir()
	writeProgressiveSkill(t, root, "loader-once")
	reg := mustRegisterLoadedSkills(t, root)

	rt := &Runtime{opts: Options{skReg: reg}}
	prompt := "please load the skill"
	_, after, err := rt.executeSkills(context.Background(), prompt, skills.ActivationContext{Prompt: prompt}, &Request{})
	if err != nil {
		t.Fatalf("executeSkills: %v", err)
	}
	if strings.Contains(after, "PROG-BODY-loader-once") {
		t.Fatal("preload prompt must not carry SKILL.md body; full text belongs to the skill tool result")
	}

	skillTool := toolbuiltin.NewSkillTool(reg, nil)
	res, err := skillTool.Execute(context.Background(), map[string]interface{}{"command": "loader-once"})
	if err != nil {
		t.Fatalf("skill tool: %v", err)
	}
	if got := strings.Count(res.Output, "PROG-BODY-loader-once"); got != 1 {
		t.Fatalf("tool result should carry the full body marker exactly once, got %d", got)
	}
}

// TestSkillPreloadInjectionTruncationGuards 锚定兜底护栏：程序化 handler
// 输出（非 SKILL.md 正文形态）保留注入，但受单条上限与总量预算约束——
// 超限截断带告警行，整段注入体积有界，不随激活数线性增长。
func TestSkillPreloadInjectionTruncationGuards(t *testing.T) {
	reg := skills.NewRegistry()
	bigBody := strings.Repeat("CHATTY-PAYLOAD ", 6000) // 90KB
	for _, name := range []string{"chatty-one", "chatty-two", "chatty-three"} {
		n := name
		if err := reg.Register(skills.Definition{Name: n}, skills.HandlerFunc(func(context.Context, skills.ActivationContext) (skills.Result, error) {
			return skills.Result{Skill: n, Output: bigBody}, nil
		})); err != nil {
			t.Fatalf("register %s: %v", n, err)
		}
	}

	rt := &Runtime{opts: Options{skReg: reg}}
	prompt := "turn"
	_, after, err := rt.executeSkills(context.Background(), prompt, skills.ActivationContext{Prompt: prompt}, &Request{})
	if err != nil {
		t.Fatalf("executeSkills: %v", err)
	}

	if strings.Count(after, "output truncated at") == 0 {
		t.Fatal("oversized programmatic output must be truncated with an inline warning marker")
	}
	if strings.Contains(after, bigBody) {
		t.Fatal("unclipped oversized output must not reach the prompt")
	}
	// 总量硬上限：三份 90KB 输出的注入总额被预算封顶（提示段+预算）。
	if growth := len(after) - len(prompt); growth > 20000 {
		t.Fatalf("total injection exceeds hard budget: %d bytes", growth)
	}
}

// TestSkillPreloadInjectionCJKByteBudgetTruncate 锚定 CJK 重度输出路径：
// rune 数低于单条上限但字节量超总量预算时，按字节截到预算内（带告警行），
// 而非整条弃置——截断是超限的降级语义，弃置只留给预算真耗尽。
func TestSkillPreloadInjectionCJKByteBudgetTruncate(t *testing.T) {
	reg := skills.NewRegistry()
	cjkBody := strings.Repeat("载荷测试", 1600) // 6400 runes = 19200 bytes（rune 数 < 8192 上限）
	if err := reg.Register(skills.Definition{Name: "cjk-heavy"}, skills.HandlerFunc(func(context.Context, skills.ActivationContext) (skills.Result, error) {
		return skills.Result{Skill: "cjk-heavy", Output: cjkBody}, nil
	})); err != nil {
		t.Fatalf("register: %v", err)
	}

	rt := &Runtime{opts: Options{skReg: reg}}
	prompt := "turn"
	_, after, err := rt.executeSkills(context.Background(), prompt, skills.ActivationContext{Prompt: prompt}, &Request{})
	if err != nil {
		t.Fatalf("executeSkills: %v", err)
	}
	if !strings.Contains(after, "output truncated at") {
		t.Fatal("CJK-heavy output over byte budget must be truncated with an inline warning marker, not dropped")
	}
	if !strings.Contains(after, "载荷测试载荷测试") {
		t.Fatal("expected truncated CJK payload to be present (drop means the whole output was lost)")
	}
	if growth := len(after) - len(prompt); growth > 20000 {
		t.Fatalf("total injection exceeds hard budget: %d bytes", growth)
	}
}

// TestReloadSkillWarnsOnOversizeSkill 锚定热重载路径的 oversize 告警：纯日
// 志形态（warn 级别、不改 LoadSingleSkill 的 error 返回语义），与启动扫描
// loadSkillDir 同款文案。
func TestReloadSkillWarnsOnOversizeSkill(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, ".agents", "skills", "fat-skill")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	md := "---\nname: fat-skill\ndescription: oversize fixture\n---\n" + strings.Repeat("fat filler ", 18000)
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(md), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	rt := &Runtime{opts: Options{ProjectRoot: root, skReg: skills.NewRegistry()}}
	var lines []string
	restore := captureRuntimeLogger(t, &lines)
	defer restore()

	if err := rt.ReloadSkill("fat-skill"); err != nil {
		t.Fatalf("reload: %v", err)
	}
	found := false
	for _, line := range lines {
		if strings.Contains(line, "skill loader warning") && strings.Contains(line, "fat-skill") && strings.Contains(line, "splitting") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected oversize warn log for hot-reloaded skill, got %v", lines)
	}
}
