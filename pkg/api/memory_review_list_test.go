package api

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/message"
)

// ---- 票 15 ③（B-DEF-11 含 B-DEF-12）：Compact Instructions 提取解析面 ----

// 代码围栏内的 "## Compact Instructions" 是示例文本，不是段落标题——被注入
// 摘要 prompt 会把文档示例当项目压缩指令执行。
func TestCompactInstructionsInsideFenceNotMatched(t *testing.T) {
	family := "## Compact Instructions\nreal\n\n```markdown\n## Compact Instructions\nexample-in-fence\n```\n\ntail\n"
	got := compactInstructionsFromClaudeMd(family)
	if strings.Contains(got, "example-in-fence") {
		t.Fatalf("fenced pseudo-heading must not be captured: %q", got)
	}
	if !strings.Contains(got, "real") || !strings.Contains(got, "tail") {
		t.Fatalf("real section content must survive fence: %q", got)
	}
}

// 围栏段落标题本身在真实段内也不得截断提取：真实段落在围栏结束后继续。
func TestCompactInstructionsFenceDoesNotStartSection(t *testing.T) {
	family := "```markdown\n## Compact Instructions\nexample\n```\nplain-after-fence"
	if got := compactInstructionsFromClaudeMd(family); got != "" {
		t.Fatalf("fence-internal heading must not open a section: %q", got)
	}
}

// `##Compact`（井号后无空格）是伪标题，不命中——宽松前缀匹配会把任意
// ##Concat/##CompactXX 样式文本误当段落头。
func TestCompactInstructionsNoSpaceAfterHashesNotMatched(t *testing.T) {
	if s := compactInstructionsFromClaudeMd("##Compact Instructions\nbody\n"); s != "" {
		t.Fatalf("##Compact (no space) must not match: %q", s)
	}
	if s := compactInstructionsFromClaudeMd("##\tCompact Instructions\nbody\n"); s != "body" {
		t.Fatalf("## + tab should still match: %q", s)
	}
}

// ---- 票 15 ⑤（B-DEF-14）：MemoryReviewList 清单面 ----

func TestMemoryReviewListListsMemoriesWithBudget(t *testing.T) {
	dir := t.TempDir()
	content := "---\ntype: project\ndescription: 项目构建约定\n---\nbody"
	if err := os.WriteFile(filepath.Join(dir, "build.md"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	rt := &Runtime{memory: newTestMemoryRuntime(dir)}
	list, budget, ok := rt.MemoryReviewList("ui:abc")
	if !ok {
		t.Fatal("memory enabled with one valid memory must return ok=true")
	}
	if !strings.Contains(list, "build.md") || !strings.Contains(list, "项目构建约定") || !strings.Contains(list, "project") {
		t.Fatalf("list must carry filename/type/description, got %q", list)
	}
	if budget != memorySessionBudgetBytes {
		t.Fatalf("budget = %d, want %d", budget, memorySessionBudgetBytes)
	}
}

func TestMemoryReviewListDisabledOrEmpty(t *testing.T) {
	rt := &Runtime{}
	if _, _, ok := rt.MemoryReviewList("ui:abc"); ok {
		t.Fatal("memory disabled must be ok=false")
	}
	rt = &Runtime{memory: newTestMemoryRuntime(t.TempDir())}
	if _, _, ok := rt.MemoryReviewList("ui:abc"); ok {
		t.Fatal("empty bucket must be ok=false")
	}
	if _, _, ok := rt.MemoryReviewList(""); ok {
		t.Fatal("empty session id must be ok=false")
	}
}

// ---- 票 15 ⑤ 支撑：memorySessionUsage（既有行为锚，防清单口径漂移）----

func TestMemorySessionUsageAggregatesInjectedBytes(t *testing.T) {
	h := message.NewHistory()
	h.Append(message.Message{Role: "user", Metadata: map[string]any{
		"origin":           memoryOriginRelevantMemory,
		"memory_paths":     "a.md|b.md",
		"memory_total_bytes": float64(120),
	}})
	surfaced, consumed := memorySessionUsage(h.All())
	if consumed != 120 {
		t.Fatalf("consumed = %d, want 120", consumed)
	}
	if _, ok := surfaced["a.md"]; !ok || len(surfaced) != 2 {
		t.Fatalf("surfaced = %v", surfaced)
	}
}
