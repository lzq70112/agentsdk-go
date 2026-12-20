package api

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// 本文件锁定「子 Runtime spawn 复用父 Runtime 已构建的 skills 注册表与
// AGENTS.md 解析结果」契约（docs/spec/2026-12-20-runtime-efficiency-03）：
// spawn 只做快照拷贝，不再全量重读 SKILL.md / AGENTS.md；且为快照语义——
// 父注册表后续动态变更（ReloadSkill/UnregisterSkill/SetDisabledSkills）与
// AGENTS.md 文件变更都不影响已 spawn 的子 Runtime；复用前后进入 prompt 的
// 字节（skills listing 段、memory 段）必须一致。

// writeSkill 写一个最小 SKILL.md（name/description frontmatter + body）。
func writeSkill(t *testing.T, root, name, description string) {
	t.Helper()
	dir := filepath.Join(root, ".agents", "skills", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir skill dir %s: %v", dir, err)
	}
	content := fmt.Sprintf("---\nname: %s\ndescription: %s\n---\nbody of %s\n", name, description, name)
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o644); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
	}
}

// writeAgentsMD 写工程根目录 AGENTS.md。
func writeAgentsMD(t *testing.T, root, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte(content), 0o644); err != nil {
		t.Fatalf("write AGENTS.md: %v", err)
	}
}

// newReuseTestRuntime 在指定工程根上构建一个标准测试 Runtime：
// 全量内置工具（subagent 可用）、关 Rules、关 Memory，排除无关段干扰。
func newReuseTestRuntime(t *testing.T, root string) *Runtime {
	t.Helper()
	rt, err := New(context.Background(), Options{
		ProjectRoot:  root,
		Model:        staticModel{content: "ok"},
		RulesEnabled: boolPtr(false),
		Memory:       &MemoryOptions{Enabled: boolPtr(false)},
	})
	if err != nil {
		t.Fatalf("New(parent): %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	if rt.subagent == nil {
		t.Fatal("parent runtime did not register a subagent tool")
	}
	return rt
}

// spawnReuseChild 走真实 spawn 路径（subagentTool.buildSubOptions → New）。
func spawnReuseChild(t *testing.T, parent *Runtime) *Runtime {
	t.Helper()
	child, err := New(context.Background(), parent.subagent.buildSubOptions(AgentType{}, nil))
	if err != nil {
		t.Fatalf("New(child): %v", err)
	}
	t.Cleanup(func() { _ = child.Close() })
	return child
}

func listSkillDescriptions(rt *Runtime) map[string]string {
	out := map[string]string{}
	for _, def := range rt.ListSkills() {
		out[def.Name] = def.Description
	}
	return out
}

// TestSubRuntimeSkillsRegistrySnapshot 锁两点：
// ①子 Runtime 不再逐个解析 SKILL.md——父构建后修改/新增 SKILL.md 文件，
// spawn 出的子注册表仍与父一致（重读则会看到新内容）；
// ③快照语义——同文件变更对子不可见（父注册表后续状态凝固在 spawn 时刻）。
func TestSubRuntimeSkillsRegistrySnapshot(t *testing.T) {
	root := t.TempDir()
	writeSkill(t, root, "alpha", "alpha v1")
	writeSkill(t, root, "beta", "beta v1")
	parent := newReuseTestRuntime(t, root)

	// 父构建后变更文件：改 beta 描述 + 新增 gamma。
	writeSkill(t, root, "beta", "beta v2 CHANGED")
	writeSkill(t, root, "gamma", "gamma fresh")

	child := spawnReuseChild(t, parent)

	got := listSkillDescriptions(child)
	if len(got) != 2 {
		t.Fatalf("child skills = %+v, want exactly {alpha, beta} (no re-read of changed/new files)", got)
	}
	if got["beta"] != "beta v1" {
		t.Fatalf("child beta description = %q, want snapshot %q (must not re-read SKILL.md)", got["beta"], "beta v1")
	}
	// 与父当前注册表逐条一致（快照来源）。
	if diff := fmt.Sprint(listSkillDescriptions(parent)); diff != fmt.Sprint(got) {
		t.Fatalf("child registry diverged from parent snapshot:\nparent=%s\nchild=%s", diff, fmt.Sprint(got))
	}

	// 对照组：同输入独立构建能看到新内容，证明文件变更真实生效、断言有效。
	freshReg, errs := buildSkillsRegistry(Options{ProjectRoot: root})
	for _, err := range errs {
		t.Fatalf("independent buildSkillsRegistry: %v", err)
	}
	fresh := map[string]string{}
	for _, def := range freshReg.List() {
		fresh[def.Name] = def.Description
	}
	if fresh["beta"] != "beta v2 CHANGED" {
		t.Fatalf("control build should see updated beta, got %q", fresh["beta"])
	}
	if _, ok := fresh["gamma"]; !ok {
		t.Fatal("control build should see newly added gamma")
	}
}

// TestSubRuntimeSkillsListingByteIdentical 锁 KV cache 字节一致硬约束：
// 同输入下「独立构建」与「子 Runtime 复用（快照拷贝）」渲染出的 skills
// listing 字节一致，且子 system prompt 的 skills/memory 段与父对应段字节一致。
func TestSubRuntimeSkillsListingByteIdentical(t *testing.T) {
	root := t.TempDir()
	writeSkill(t, root, "alpha", "alpha desc")
	writeSkill(t, root, "beta", "beta desc")
	writeAgentsMD(t, root, "SHARED-AGENTS-MD-CONTENT")
	parent := newReuseTestRuntime(t, root)
	child := spawnReuseChild(t, parent)

	independentReg, errs := buildSkillsRegistry(Options{ProjectRoot: root})
	for _, err := range errs {
		t.Fatalf("buildSkillsRegistry: %v", err)
	}
	independentListing := buildSkillsListing(independentReg)
	parentListing := buildSkillsListing(parent.opts.skReg)
	childListing := buildSkillsListing(child.opts.skReg)
	if independentListing == "" {
		t.Fatal("skills listing unexpectedly empty")
	}
	if childListing != independentListing {
		t.Fatalf("child listing != independently built listing:\n--- independent ---\n%s\n--- child ---\n%s", independentListing, childListing)
	}
	if childListing != parentListing {
		t.Fatalf("child listing != parent listing:\n--- parent ---\n%s\n--- child ---\n%s", parentListing, childListing)
	}

	// system prompt 对应段字节一致（environment 段含随机会话路径，不比对）。
	parentBuilder := parent.opts.SystemPromptBuilder
	childBuilder := child.opts.SystemPromptBuilder
	for _, section := range []string{SystemPromptSectionSkills, SystemPromptSectionMemory} {
		pSection, pok := parentBuilder.sections[section]
		cSection, cok := childBuilder.sections[section]
		if pok != cok || pSection.Content != cSection.Content {
			t.Fatalf("system prompt %q section diverged:\n--- parent ---\n%q\n--- child ---\n%q", section, pSection.Content, cSection.Content)
		}
	}
	if !strings.Contains(childListing, "alpha desc") || !strings.Contains(childListing, "beta desc") {
		t.Fatalf("listing content sanity check failed: %q", childListing)
	}
}

// TestSubRuntimeAgentsMDSnapshot 锁 AGENTS.md 复用契约：父构建后文件变更，
// 子 Runtime 仍用父解析结果（不再逐次读盘 + @include 解析）；对照组独立
// New 能看到新内容。
func TestSubRuntimeAgentsMDSnapshot(t *testing.T) {
	root := t.TempDir()
	writeSkill(t, root, "alpha", "alpha desc")
	writeAgentsMD(t, root, "AGENTS-V1-CONTENT")
	parent := newReuseTestRuntime(t, root)

	writeAgentsMD(t, root, "AGENTS-V2-CHANGED")
	child := spawnReuseChild(t, parent)

	childPrompt := child.GetSystemPrompt()
	if !strings.Contains(childPrompt, "AGENTS-V1-CONTENT") {
		t.Fatal("child system prompt should carry parent's AGENTS.md parse (snapshot reuse)")
	}
	if strings.Contains(childPrompt, "AGENTS-V2-CHANGED") {
		t.Fatal("child system prompt must not re-read changed AGENTS.md")
	}

	// 对照组：独立 New 反映新内容。
	fresh := newReuseTestRuntime(t, root)
	if !strings.Contains(fresh.GetSystemPrompt(), "AGENTS-V2-CHANGED") {
		t.Fatal("control runtime should see updated AGENTS.md")
	}
}

// TestSubRuntimeDisabledSkillsSnapshot 锁禁用过滤语义：父注册表已应用父的
// 禁用清单（New 时过滤 + SetDisabledSkills 即时移除），子快照 = 父存活集合，
// 被禁 skill 不在子 Runtime 复活。
func TestSubRuntimeDisabledSkillsSnapshot(t *testing.T) {
	root := t.TempDir()
	writeSkill(t, root, "alpha", "alpha desc")
	writeSkill(t, root, "beta", "beta desc")
	parent, err := New(context.Background(), Options{
		ProjectRoot:    root,
		Model:          staticModel{content: "ok"},
		RulesEnabled:   boolPtr(false),
		Memory:         &MemoryOptions{Enabled: boolPtr(false)},
		DisabledSkills: []string{"beta"},
	})
	if err != nil {
		t.Fatalf("New(parent): %v", err)
	}
	t.Cleanup(func() { _ = parent.Close() })

	child := spawnReuseChild(t, parent)
	got := listSkillDescriptions(child)
	if _, ok := got["beta"]; ok {
		t.Fatalf("disabled skill beta must not reappear in child registry, got %+v", got)
	}
	if _, ok := got["alpha"]; !ok {
		t.Fatalf("enabled skill alpha missing from child registry, got %+v", got)
	}
}

// TestSubRuntimeAgentsMDReloadPropagation 锁 ReloadAgentsMD→spawn 传播契约：
// 宿主（im/admin/config_manager.go 真实调用 Admin UI 热更）reload 后新派发的
// 子 Runtime 必须拿到父当前解析结果（parentContext 从 rt.opts 活值装配，而非
// subagentTool 注册时的 opts 拷贝），子的 Memory 段与父当前 prompt 字节一致；
// 同时锁快照语义不回溯——reload 前已 spawn 的子保持其 spawn 时刻快照。
func TestSubRuntimeAgentsMDReloadPropagation(t *testing.T) {
	root := t.TempDir()
	writeSkill(t, root, "alpha", "alpha desc")
	writeAgentsMD(t, root, "AGENTS-V1-CONTENT")
	parent := newReuseTestRuntime(t, root)
	childBefore := spawnReuseChild(t, parent)

	writeAgentsMD(t, root, "AGENTS-V2-RELOADED")
	if err := parent.ReloadAgentsMD(); err != nil {
		t.Fatalf("ReloadAgentsMD: %v", err)
	}
	if !strings.Contains(parent.GetSystemPrompt(), "AGENTS-V2-RELOADED") {
		t.Fatal("parent prompt should reflect reloaded AGENTS.md")
	}

	// reload 后 spawn：子 Memory 段与父当前段字节一致（不分叉）。
	childAfter := spawnReuseChild(t, parent)
	pSec, pok := parent.opts.SystemPromptBuilder.sections[SystemPromptSectionMemory]
	cSec, cok := childAfter.opts.SystemPromptBuilder.sections[SystemPromptSectionMemory]
	if !pok || !cok {
		t.Fatalf("memory section missing: parent=%v child=%v", pok, cok)
	}
	if pSec.Content != cSec.Content {
		t.Fatalf("reloaded child memory section diverged from parent:\n--- parent ---\n%q\n--- child ---\n%q", pSec.Content, cSec.Content)
	}
	if !strings.Contains(childAfter.GetSystemPrompt(), "AGENTS-V2-RELOADED") {
		t.Fatal("child spawned after reload must carry the reloaded AGENTS.md parse")
	}

	// 快照语义不回溯：reload 前已 spawn 的子保持 V1 快照。
	if strings.Contains(childBefore.GetSystemPrompt(), "AGENTS-V2-RELOADED") {
		t.Fatal("child spawned before reload must keep its spawn-time snapshot")
	}
}

// TestConcurrentSubRuntimeSpawnRegistryRace 并发执行本票引入的 spawn 共享读
// 路径（copySkillsRegistry 注册表快照拷贝 + buildSubOptions 子选项装配），
// 同时对父注册表做动态写（SetDisabledSkills/ReloadSkill/UnregisterSkill），
// -race 下必须干净：快照拷贝读父走注册表自带锁，buildSubOptions 读父经
// rt.mu，与父写点互斥。
//
// 并发面刻意不包含完整 New() 全链路：New() 每次都会重赋值进程级
// initRuntimeLogger 全局（logger.go:95，预存设计，注释自述"last constructed
// Runtime controls the log destination"），并发 New 在 -race 下必然检出该
// 预存竞争——与本票改动无关，且生产 spawn（dispatch/记忆抽取/整理）均为
// 同步串行调用，不会并发触发。完整 spawn 的快照语义已由上面的串行测试覆盖。
func TestConcurrentSubRuntimeSpawnRegistryRace(t *testing.T) {
	root := t.TempDir()
	writeSkill(t, root, "alpha", "alpha desc")
	writeSkill(t, root, "beta", "beta desc")
	writeAgentsMD(t, root, "RACE-AGENTS-CONTENT")
	parent := newReuseTestRuntime(t, root)

	var wg sync.WaitGroup

	// 写点 goroutine：固定次数触发父注册表的动态变更路径（有界循环，避免
	// 无限循环在慢盘/CI 下把测试拖到超时；ReloadSkill 每轮读盘，Windows 上
	// 文件操作较慢）。纯内存+注册表操作，不调用 FailNow（仅限主 goroutine）。
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			parent.SetDisabledSkills([]string{fmt.Sprintf("transient-%d", i%3)})
			_ = parent.ReloadSkill("beta")
			parent.UnregisterSkill("alpha")
		}
	}()

	// 并发共享读：每 goroutine 多次快照拷贝 + 子选项装配（spawn 路径中本票
	// 触碰父状态的两处读）。
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				subOpts := parent.subagent.buildSubOptions(AgentType{}, nil)
				copied, errs := copySkillsRegistry(subOpts.skReg)
				if len(errs) > 0 {
					t.Errorf("copySkillsRegistry: %v", errs[0])
					return
				}
				if copied == nil {
					t.Error("copySkillsRegistry returned nil registry")
					return
				}
			}
		}()
	}

	// 全部 goroutine 有界循环：直接等齐收尾。
	wg.Wait()

	// 收尾串行完整 spawn：确认并发写点结束后父状态一致、快照可用。
	child := spawnReuseChild(t, parent)
	if child.opts.skReg == nil {
		t.Fatal("child runtime has nil skills registry")
	}
}
