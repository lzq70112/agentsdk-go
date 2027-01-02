package skills

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// #11：同 mtime 但 size 变化时必须重载（FAT/2s 粒度 FS 兜底）。
func TestHandlerReloadsWhenSizeChangesWithSameModTime(t *testing.T) {
	root := t.TempDir()
	skillPath := filepath.Join(root, ".agents", "skills", "samesizemtime", "SKILL.md")
	writeSkill(t, skillPath, "samesizemtime", "original body")

	regs, errs := LoadFromFS(LoaderOptions{ProjectRoot: root})
	if len(errs) != 0 {
		t.Fatalf("unexpected errs: %v", errs)
	}
	handler := regs[0].Handler
	res1, err := handler.Execute(context.Background(), ActivationContext{})
	if err != nil {
		t.Fatalf("first execute: %v", err)
	}
	if got := res1.Output.(map[string]any)["body"]; got != "original body" {
		t.Fatalf("first body = %v", got)
	}

	// 改写为不同 size 内容后，把 mtime 拨回与首次一致，模拟同刻覆盖写。
	newBody := "updated but different size body"
	if err := os.WriteFile(skillPath, []byte("---\nname: samesizemtime\ndescription: test\n---\n"+newBody), 0o600); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	firstModTime := time.Now().Add(-time.Hour)
	if err := os.Chtimes(skillPath, firstModTime, firstModTime); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	if err := os.Chtimes(skillPath, firstModTime, firstModTime); err != nil {
		t.Fatalf("chtimes: %v", err)
	}

	res2, err := handler.Execute(context.Background(), ActivationContext{})
	if err != nil {
		t.Fatalf("second execute: %v", err)
	}
	if got := res2.Output.(map[string]any)["body"]; got != newBody {
		t.Fatalf("expected reload on size change with same mtime, got body %v", got)
	}
}

// #25：用户级 ~/.agents/skills 第三扫描源，项目级同名覆盖用户级。
func TestLoadFromFSScansUserSkillsDir(t *testing.T) {
	home := t.TempDir()
	root := t.TempDir()

	mustWrite(t, filepath.Join(home, ".agents", "skills", "user-only", "SKILL.md"),
		"---\nname: user-only\ndescription: from user home\n---\nuser body")
	mustWrite(t, filepath.Join(home, ".agents", "skills", "shared", "SKILL.md"),
		"---\nname: shared\ndescription: user shared\n---\nuser shared body")
	mustWrite(t, filepath.Join(root, ".agents", "skills", "shared", "SKILL.md"),
		"---\nname: shared\ndescription: project shared\n---\nproject shared body")

	regs, errs := LoadFromFS(LoaderOptions{ProjectRoot: root, UserHome: home, EnableUser: true})
	if len(errs) != 0 {
		t.Fatalf("unexpected errs: %v", errs)
	}

	byName := map[string]SkillRegistration{}
	for _, reg := range regs {
		byName[reg.Definition.Name] = reg
	}
	if _, ok := byName["user-only"]; !ok {
		t.Fatalf("user-only skill not discovered; got %d regs", len(regs))
	}
	shared, ok := byName["shared"]
	if !ok {
		t.Fatalf("shared skill missing")
	}
	if shared.Definition.Description != "project shared" {
		t.Fatalf("project skill should win over user skill, got description %q", shared.Definition.Description)
	}
}

// #25：EnableUser=false（或缺省）不扫用户级目录。
func TestLoadFromFSIgnoresUserDirWhenDisabled(t *testing.T) {
	home := t.TempDir()
	root := t.TempDir()
	mustWrite(t, filepath.Join(home, ".agents", "skills", "user-only", "SKILL.md"),
		"---\nname: user-only\ndescription: from user home\n---\nuser body")

	regs, errs := LoadFromFS(LoaderOptions{ProjectRoot: root, UserHome: home})
	if len(errs) != 0 {
		t.Fatalf("unexpected errs: %v", errs)
	}
	for _, reg := range regs {
		if reg.Definition.Name == "user-only" {
			t.Fatalf("user skill must not be loaded when EnableUser=false")
		}
	}
}
