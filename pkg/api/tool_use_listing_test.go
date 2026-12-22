package api

import (
	"context"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

type toolUseStubTool struct{ name string }

func (s toolUseStubTool) Name() string             { return s.name }
func (s toolUseStubTool) Description() string      { return "" }
func (s toolUseStubTool) Schema() *tool.JSONSchema { return nil }
func (s toolUseStubTool) Metadata() tool.Metadata  { return tool.Metadata{} }
func (s toolUseStubTool) Execute(ctx context.Context, params map[string]interface{}) (*tool.ToolResult, error) {
	return &tool.ToolResult{}, nil
}

func toolUseRegistry(t *testing.T, names ...string) *tool.Registry {
	t.Helper()
	reg := tool.NewRegistry()
	for _, n := range names {
		if err := reg.Register(toolUseStubTool{name: n}); err != nil {
			t.Fatalf("register %s: %v", n, err)
		}
	}
	return reg
}

func TestBuildToolUseListing(t *testing.T) {
	cases := []struct {
		name   string
		tools  []string
		wantIn bool
	}{
		{"bash+read 注入", []string{"bash", "read"}, true},
		{"bash+grep 注入", []string{"bash", "grep", "skill"}, true},
		{"无 bash 不注入", []string{"read", "grep", "skill"}, false},
		{"仅 bash 无专用工具不注入", []string{"bash", "skill", "subagent"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := buildToolUseListing(toolUseRegistry(t, tc.tools...))
			if tc.wantIn && got == "" {
				t.Fatalf("期望注入 tool-use 段，实际为空（tools=%v）", tc.tools)
			}
			if !tc.wantIn && got != "" {
				t.Fatalf("期望不注入，实际返回 %d 字节（tools=%v）", len(got), tc.tools)
			}
		})
	}

	if got := buildToolUseListing(nil); got != "" {
		t.Fatalf("nil registry 应返回空串，实际 %d 字节", len(got))
	}
}

func TestBuildToolUseListingContent(t *testing.T) {
	got := buildToolUseListing(toolUseRegistry(t, "bash", "read", "edit", "write", "glob", "grep"))
	for _, want := range []string{
		"# Using your tools",
		"Do NOT use the Bash to run commands when a relevant dedicated tool is provided",
		"To read files use Read instead of cat, head, tail, or sed",
		"To edit files use Edit instead of sed or awk",
		"To create files use Write instead of cat with heredoc or echo redirection",
		"To search for files use Glob instead of find or ls",
		"To search the content of files, use Grep instead of grep or rg",
		"Reserve using the Bash exclusively for system commands and terminal operations",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("tool-use 段缺少关键句: %q", want)
		}
	}
}

func TestToolUseSectionAddedToPrompt(t *testing.T) {
	b := NewSystemPromptBuilder()
	registry := toolUseRegistry(t, "bash", "read")
	if listing := buildToolUseListing(registry); listing != "" {
		b.AddSection(SystemPromptSectionToolUse, listing, SystemPromptPriorityToolUse)
	}
	prompt := b.Build()
	if !strings.Contains(prompt, "# Using your tools") {
		t.Fatalf("组装后的 system prompt 应包含 tool-use 段")
	}
	// 排序：tool-use(31) 应排在 skills(20)/subagents(25) 之后、memory(40) 之前
	b.AddSection(SystemPromptSectionSkills, "# Available skills", SystemPromptPrioritySkills)
	b.AddSection(SystemPromptSectionMemory, "# Memory", SystemPromptPriorityMemory)
	prompt = b.Build()
	skillsIdx := strings.Index(prompt, "# Available skills")
	toolIdx := strings.Index(prompt, "# Using your tools")
	memIdx := strings.Index(prompt, "# Memory")
	if skillsIdx >= toolIdx || toolIdx >= memIdx {
		t.Fatalf("tool-use 段排序错误: skills=%d tool-use=%d memory=%d", skillsIdx, toolIdx, memIdx)
	}
}
