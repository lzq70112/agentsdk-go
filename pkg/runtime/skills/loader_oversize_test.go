package skills

// 票 skill-progressive-disclosure：loader 对超大 SKILL.md 打告警（含体积
// 与路径），提示用户拆分。渐进披露后正文只经 skill 工具按需加载，超大
// 正文会一次性占满 tool result——告警经 LoadFromFS 的 errs 通道流出，由
// 调用方（pkg/api agent.go New）以 warn 级别落日志。

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestLoadFromFSWarnsOnOversizeSkill 锚定 >64KB 告警：超大 SKILL.md 仍正常
// 加载（不阻断、不丢弃），但 errs 里出现含路径与拆分提示的告警条目；常规
// 体量 skill 不产生告警。
func TestLoadFromFSWarnsOnOversizeSkill(t *testing.T) {
	root := t.TempDir()
	writeSkill(t, filepath.Join(root, ".agents", "skills", "normal-skill", "SKILL.md"), "normal-skill", "normal body")
	writeSkill(t, filepath.Join(root, ".agents", "skills", "oversize-skill", "SKILL.md"), "oversize-skill", strings.Repeat("oversize body filler ", 4000))

	regs, errs := LoadFromFS(LoaderOptions{ProjectRoot: root})
	if len(regs) != 2 {
		t.Fatalf("oversize skill must still load, got %d regs (errs=%v)", len(regs), errs)
	}

	warned := false
	for _, err := range errs {
		msg := err.Error()
		if strings.Contains(msg, "oversize-skill") && strings.Contains(msg, "bytes") && strings.Contains(msg, "splitting") {
			warned = true
		}
		if strings.Contains(msg, "normal-skill") {
			t.Fatalf("normal-sized skill must not be warned: %v", err)
		}
	}
	if !warned {
		t.Fatalf("expected an oversize warning mentioning the skill path, size and splitting hint, got errs=%v", errs)
	}
}
