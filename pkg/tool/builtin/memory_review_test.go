package toolbuiltin

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeMemoryTestFile 在目录下写一个记忆主题文件，模拟抽取链路的产物格式。
func writeMemoryTestFile(t *testing.T, dir, name, frontmatter, body string) {
	t.Helper()
	path := filepath.Join(dir, name)
	content := "---\n" + frontmatter + "\n---\n\n" + body
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

// TestMemoryReviewListsBucketFiles 固化清单路径：扫描当前会话桶目录，主题
// .md 逐条列出（路径/type/description），MEMORY.md 索引与非 .md 文件不参与。
func TestMemoryReviewListsBucketFiles(t *testing.T) {
	dir := t.TempDir()
	writeMemoryTestFile(t, dir, "user-profile.md",
		"name: user-profile\ndescription: 用户沈志强，运维工程师\ntype: user",
		"正文")
	writeMemoryTestFile(t, dir, "feedback-grilling.md",
		"name: grilling\ndescription: 一次只问一题\ntype: feedback",
		"**Why:** ...")
	// MEMORY.md 是召回侧的索引文件，不是主题记忆；txt 是无关产物。
	if err := os.WriteFile(filepath.Join(dir, "MEMORY.md"), []byte("# index"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".memory_state.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}

	impl := NewMemoryReviewTool(func(context.Context) (string, error) { return dir, nil })
	result, err := impl.Execute(context.Background(), nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !result.Success {
		t.Fatalf("expected success: %+v", result)
	}
	for _, want := range []string{"user-profile.md", "feedback-grilling.md", "用户沈志强，运维工程师", "type=user"} {
		if !strings.Contains(result.Output, want) {
			t.Errorf("output missing %q:\n%s", want, result.Output)
		}
	}
	if strings.Contains(result.Output, "MEMORY.md") {
		t.Errorf("MEMORY.md should be excluded:\n%s", result.Output)
	}
}

// TestMemoryReviewDuplicateSignals 固化重复信号：同主题键（文件名仅差日期与
// written/rewritten 噪声段）与 description 完全相同都要被点名——这是梳理的
// 核心输入，漏报会让模型以为没有重复可合并。
func TestMemoryReviewDuplicateSignals(t *testing.T) {
	dir := t.TempDir()
	writeMemoryTestFile(t, dir, "media-generation-spec-written-2026-11-30.md",
		"name: spec-a\ndescription: 媒体生成 spec 评审结论\ntype: project",
		"A")
	writeMemoryTestFile(t, dir, "media-generation-spec-tospec-rewritten-2026-11-30.md",
		"name: spec-b\ndescription: 媒体生成 spec 评审结论\ntype: project",
		"B")
	writeMemoryTestFile(t, dir, "unrelated.md",
		"name: un\ndescription: 无关主题\ntype: reference",
		"C")

	impl := NewMemoryReviewTool(func(context.Context) (string, error) { return dir, nil })
	result, err := impl.Execute(context.Background(), nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(result.Output, "## Duplicate signals") {
		t.Fatalf("duplicate signals missing:\n%s", result.Output)
	}
	if !strings.Contains(result.Output, "same topic") {
		t.Errorf("same-topic signal missing:\n%s", result.Output)
	}
	if !strings.Contains(result.Output, "identical description") {
		t.Errorf("identical-description signal missing:\n%s", result.Output)
	}
}

// TestMemoryReviewEmptyBucket 固化空桶路径：新会话还没有沉淀时返回友好提示
// 而非报错——PerSession 下每个新会话首轮调用都会走到这里。
func TestMemoryReviewEmptyBucket(t *testing.T) {
	dir := t.TempDir()
	impl := NewMemoryReviewTool(func(context.Context) (string, error) { return dir, nil })
	result, err := impl.Execute(context.Background(), nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(result.Output, "no memory files yet") {
		t.Fatalf("empty-bucket hint missing:\n%s", result.Output)
	}
}

// TestMemoryReviewResolverUnavailable 固化禁用路径：Memory 禁用时装配侧传
// nil resolver，调用即报错而非静默空结果——模型需要明确知道工具不可用。
func TestMemoryReviewResolverUnavailable(t *testing.T) {
	impl := NewMemoryReviewTool(nil)
	if _, err := impl.Execute(context.Background(), nil); err == nil {
		t.Fatal("expected error for nil resolver")
	}
	boom := errors.New("no session")
	impl2 := NewMemoryReviewTool(func(context.Context) (string, error) { return "", boom })
	if _, err := impl2.Execute(context.Background(), nil); !errors.Is(err, boom) {
		t.Fatalf("resolver error should propagate, got %v", err)
	}
}

// TestMemoryReviewReadOnly 固化只读语义：工具自身不落任何写副作用，梳理的
// 写操作全部由模型经守卫过的 write/edit 执行。
func TestMemoryReviewReadOnly(t *testing.T) {
	impl := NewMemoryReviewTool(nil)
	if !impl.Metadata().IsReadOnly {
		t.Fatal("memory_review must be read-only")
	}
}

// TestNormalizeMemoryTopic 固化主题键归一：日期段与版本噪声（written/
// rewritten/final 等）剥离后同主题收敛到同键；日期是过滤条件而非主题内容，
// 剥不掉会让 29090 桶里 written 与 rewritten 两份 spec 漏判为不同主题。
func TestNormalizeMemoryTopic(t *testing.T) {
	cases := []struct {
		name string
		want string
	}{
		{"media-generation-spec-written-2026-11-30.md", "media-generation-spec"},
		{"media-generation-spec-tospec-rewritten-2026-11-30.md", "media-generation-spec-tospec"},
		{"image-channel-personal-decision-2026-11-28.md", "image-channel-personal-decision"},
		{"IMAGE-CHANNEL-FINAL-DECISION.md", "image-channel-decision"},
		{"mureka-music-final-selection-20261130.md", "mureka-music-selection"},
	}
	for _, tc := range cases {
		if got := normalizeMemoryTopic(tc.name); got != tc.want {
			t.Errorf("normalizeMemoryTopic(%s) = %q, want %q", tc.name, got, tc.want)
		}
	}
}
