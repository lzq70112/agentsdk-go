package plugin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ---- 票 10（B-DEF-05 / 矩阵 B-32）：allowed-tools YAML list 形式收口 ----
// 意图：allowed-tools 是用户显式的工具面收窄声明。旧实现只认单行逗号/空白
// 形式，YAML 列表形式（allowed-tools: 换行 - item）解析为空 → 零收窄且无
// 告警——用户写了收窄声明实际没有生效（虚假完成）。修后：
// ① list 形式与逗号形式等效收窄；② 真正无法识别的值必须落 load 错误告警，
//    不再静默。

func TestParseCommandAllowedToolsYAMLListForm(t *testing.T) {
	cmd, err := parseCommandFile("---\ndescription: git\nallowed-tools:\n  - Bash(git:*)\n  - Read\n---\nrun git $1")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(cmd.AllowedTools) != 2 || cmd.AllowedTools[0] != "Bash(git:*)" || cmd.AllowedTools[1] != "Read" {
		t.Fatalf("YAML list form allowed-tools must narrow like comma form, got %+v", cmd.AllowedTools)
	}
	if cmd.Template != "run git $1" {
		t.Fatalf("list lines must not leak into template body, got %q", cmd.Template)
	}
}

// 无缩进的 `- item` 形态（手写 YAML 常见）同样生效。
func TestParseCommandAllowedToolsYAMLListNoIndent(t *testing.T) {
	cmd, err := parseCommandFile("---\nallowed-tools:\n- Bash\n- Read\n---\nbody")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(cmd.AllowedTools) != 2 || cmd.AllowedTools[0] != "Bash" || cmd.AllowedTools[1] != "Read" {
		t.Fatalf("unindented list items must parse, got %+v", cmd.AllowedTools)
	}
}

// 其它键（如 model）的空值语义不受影响：空值 = 不收窄/不切模型。
func TestParseCommandAllowedToolsEmptyStillMeansNoNarrowing(t *testing.T) {
	cmd, err := parseCommandFile("---\nallowed-tools:\nmodel:\n---\nx")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if cmd.AllowedTools != nil || cmd.Model != "" {
		t.Fatalf("empty scalar values must still mean no narrowing, got %+v", cmd)
	}
}

// 端到端：经文件加载路径（loadPluginCommands 同一 parseCommandFile）确认
// list 形式收窄声明进入 Command——这是宿主消费（RenderCommandReport →
// ToolWhitelist）的唯一数据源。
func TestLoadStandaloneCommandsAllowedToolsYAMLList(t *testing.T) {
	dir := t.TempDir()
	content := "---\ndescription: narrow\nallowed-tools:\n  - Bash(git:*)\n  - Read\n---\ngo"
	if err := os.WriteFile(filepath.Join(dir, "narrow.md"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	cmds, err := LoadStandaloneCommands(dir)
	if err != nil || len(cmds) != 1 {
		t.Fatalf("load: %v cmds=%d", err, len(cmds))
	}
	if len(cmds[0].AllowedTools) != 2 {
		t.Fatalf("loaded command must carry list-form allowed-tools, got %+v", cmds[0].AllowedTools)
	}
}

// 无法识别的 allowed-tools 值必须告警不静默：结构化 list 元素之外的非法
// 标量（如 flow 序列 [[a]] 拆不出版本）落错误，经 Load/LoadStandaloneCommands
// 返回给调用方（agent.go 装配处 warnf 落告警），不再零收窄静默通过。
func TestParseCommandAllowedToolsMalformedValueIsReported(t *testing.T) {
	_, err := parseCommandFile("---\nallowed-tools:\n  - [Bash(git:*),\n---\nbody")
	if err == nil {
		t.Fatal("malformed allowed-tools list must be reported, not silently yield zero narrowing")
	}
	if !strings.Contains(err.Error(), "allowed-tools") {
		t.Fatalf("error must name the offending key, got %v", err)
	}
}
