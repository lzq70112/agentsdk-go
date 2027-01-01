package api

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/model"
)

// 票 01（对齐剩余缺口）：/compact <focus> + CLAUDE.md "Compact Instructions"。
// 意图：手动 /compact 的 focus 参数与 CLAUDE.md Compact Instructions 段都要
// 进入摘要 prompt 的侧重指令段——否则压缩摘要丢掉用户关心的主题，压缩等于
// 失忆。未配置时 prompt 必须与现状逐字节一致（回归护栏）。

func focusTestRuntime(t *testing.T, mdl *compactStubModel) *Runtime {
	t.Helper()
	rt := newTestRuntime(t, mdl, CompactConfig{Enabled: true, Threshold: 0.8, PreserveCount: 1})
	hist, err := rt.histories.Get("s")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	for i := 0; i < 5; i++ {
		hist.Append(msgWithTokens("user", 5))
		hist.Append(msgWithTokens("assistant", 5))
	}
	return rt
}

func TestCompactSessionWithFocusInjectsPrompt(t *testing.T) {
	mdl := &compactStubModel{resp: "<summary>ok</summary>"}
	rt := focusTestRuntime(t, mdl)

	ok, chars, err := rt.CompactSessionWithFocus(context.Background(), "s", "侧重保留 X 主题相关决策")
	if err != nil || !ok {
		t.Fatalf("CompactSessionWithFocus: ok=%v err=%v", ok, err)
	}
	if chars <= 0 {
		t.Fatalf("expected summary chars > 0, got %d", chars)
	}
	sys := mdl.last.System
	if !strings.Contains(sys, "侧重保留 X 主题相关决策") {
		t.Fatalf("focus text missing from summary prompt: %.200q", sys)
	}
	if !strings.Contains(sys, compactFocusSectionHeader) {
		t.Fatalf("focus section header missing from summary prompt: %.200q", sys)
	}
	// focus 只影响摘要 prompt，不改摘要消息形态。
	hist, _ := rt.histories.Get("s")
	got := hist.All()
	if len(got) != 2 || got[0].Role != "assistant" {
		t.Fatalf("unexpected compacted history: %+v", got)
	}
}

func TestCompactSessionWithoutFocusKeepsPromptByteIdentical(t *testing.T) {
	mdl := &compactStubModel{resp: "<summary>ok</summary>"}
	rt := focusTestRuntime(t, mdl)

	if _, _, err := rt.CompactSession(context.Background(), "s"); err != nil {
		t.Fatalf("CompactSession: %v", err)
	}
	if mdl.last.System != compactSummaryPrompt {
		t.Fatalf("prompt changed without focus/instructions:\n got=%.120q\nwant=%.120q", mdl.last.System, compactSummaryPrompt)
	}
}

func TestThresholdCompactInjectsCompactInstructions(t *testing.T) {
	// 阈值自动压缩路径同样带 CompactInstructions（focus 仅手动路径）。
	rt := newTestRuntime(t, &compactStubModel{resp: "<summary>ok</summary>"}, CompactConfig{Enabled: true, Threshold: 0.8, PreserveCount: 1})
	rt.compactor = rt.compactor.withCompactInstructions("压缩时优先保留数据库迁移决策")
	mdl := rt.opts.Model.(*compactStubModel)
	hist, err := rt.histories.Get("s")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	for i := 0; i < 8; i++ {
		hist.Append(msgWithTokens("user", 50))
		hist.Append(msgWithTokens("assistant", 50))
	}
	ok, err := rt.compactor.maybeCompact(context.Background(), hist, mdl, "", nil, "s")
	if err != nil || !ok {
		t.Fatalf("maybeCompact: ok=%v err=%v", ok, err)
	}
	if !strings.Contains(mdl.last.System, "压缩时优先保留数据库迁移决策") {
		t.Fatalf("CompactInstructions missing from threshold summary prompt: %.200q", mdl.last.System)
	}
}

func TestCompactExtraTruncated(t *testing.T) {
	long := strings.Repeat("字", 3000) // 9000 bytes，超过 2048 预算
	got := buildCompactExtraPrompt(long, "")
	// focus 本体必须被截断到预算内（整段=脚手架文案+预算截断），且不切断 UTF-8。
	if strings.Contains(got, long) {
		t.Fatalf("focus not truncated")
	}
	if len(got) > 512+compactExtraMaxBytes {
		t.Fatalf("extra exceeds scaffold+budget: len=%d", len(got))
	}
	for _, r := range got {
		if r == 0xFFFD {
			t.Fatalf("truncation cut a UTF-8 rune")
		}
	}
}

// focus 传空白等价于未传：不得注入空侧重段。
func TestCompactSessionWithFocusBlankIgnored(t *testing.T) {
	mdl := &compactStubModel{resp: "<summary>ok</summary>"}
	rt := focusTestRuntime(t, mdl)
	if _, _, err := rt.CompactSessionWithFocus(context.Background(), "s", "   "); err != nil {
		t.Fatalf("CompactSessionWithFocus: %v", err)
	}
	if mdl.last.System != compactSummaryPrompt {
		t.Fatalf("blank focus changed prompt: %.120q", mdl.last.System)
	}
}

// 票 01：CLAUDE.md "Compact Instructions" 段解析 + 端到端注入。
// 意图：项目在 CLAUDE.md 写的压缩侧则必须自动参与每次摘要——这是官方
// /compact 语义，缺了它项目无法定制压缩保留策略。
func TestCompactInstructionsFromClaudeMdParsing(t *testing.T) {
	family := "Contents of /p/CLAUDE.md (project):\n## General\nsome rules\n\n## Compact Instructions\n压缩时优先保留数据库迁移决策。\n保留错误与修复记录。\n\n## Other\nother\n"
	got := compactInstructionsFromClaudeMd(family)
	want := "压缩时优先保留数据库迁移决策。\n保留错误与修复记录。"
	if got != want {
		t.Fatalf("got=%q want=%q", got, want)
	}
	// 无该段 → 空串（不注入）。
	if s := compactInstructionsFromClaudeMd("## A\nx\n"); s != "" {
		t.Fatalf("expected empty, got %q", s)
	}
	// 段到文件尾（无下一个标题）也要闭合。
	s := compactInstructionsFromClaudeMd("## Compact Instructions\nonly section")
	if s != "only section" {
		t.Fatalf("tail section: got %q", s)
	}
	// 大小写/冒号容错。
	s = compactInstructionsFromClaudeMd("## compact instructions:\ncase ok")
	if s != "case ok" {
		t.Fatalf("case-insensitive: got %q", s)
	}
	// 代码块里的伪标题不算段头（## 在 fence 内仍以行前缀 # 判定——官方也是
	// 行级解析，此处守住：非标题行内的 "## Compact Instructions" 文本不算）。
	s = compactInstructionsFromClaudeMd("text with ## Compact Instructions inline\nno section")
	if s != "" {
		t.Fatalf("inline pseudo-heading matched: got %q", s)
	}
}

// 端到端：New() 装配时从项目根 CLAUDE.md 家族自动提取 Compact Instructions
// 注入 compactor（守生产链路，不允许宿主手工接线才生效）；手动压缩摘要 prompt
// 携带该段。
func TestNewWiresCompactInstructionsFromClaudeMd(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "CLAUDE.md"), []byte("# P\n\n## Compact Instructions\n保留 X 主题相关决策\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mdl := &compactStubModel{resp: "<summary>ok</summary>"}
	rt, err := New(context.Background(), Options{
		ProjectRoot:         root,
		Model:               mdl,
		EnabledBuiltinTools: []string{},
		RulesEnabled:        boolPtr(false),
		AutoCompact:         CompactConfig{Enabled: true, PreserveCount: 1},
		TokenLimit:          50,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	if rt.compactor == nil || rt.compactor.compactInstructions != "保留 X 主题相关决策" {
		got := ""
		if rt.compactor != nil {
			got = rt.compactor.compactInstructions
		}
		t.Fatalf("New did not wire Compact Instructions from CLAUDE.md: got %q", got)
	}
	hist, _ := rt.histories.Get("s")
	for i := 0; i < 5; i++ {
		hist.Append(msgWithTokens("user", 5))
		hist.Append(msgWithTokens("assistant", 5))
	}
	if _, _, err := rt.CompactSession(context.Background(), "s"); err != nil {
		t.Fatalf("CompactSession: %v", err)
	}
	if !strings.Contains(mdl.last.System, "保留 X 主题相关决策") {
		t.Fatalf("instructions missing from summary prompt: %.200q", mdl.last.System)
	}
}

// 重试路径必须保留侧重指令段（票 01 对抗性审查问题 2）：第一次尝试的 prompt
// 已注入 extra，模型不听话触发加严重试时 extra 不能丢。
func TestCompactSummaryRetryKeepsExtra(t *testing.T) {
	mdl := &seqCompactModel{resps: []string{
		"no summary block here",
		"<summary>ok</summary>",
	}}
	if _, err := compressMessagesWithExtra(context.Background(), mdl, []message.Message{{Role: "user", Content: "u"}}, "\n\nCompaction Focus Instructions:\nfocus text"); err != nil {
		t.Fatalf("compressMessagesWithExtra: %v", err)
	}
	if !strings.Contains(mdl.lastReq.System, "focus text") {
		t.Fatalf("retry request lost extra: %.200q", mdl.lastReq.System)
	}
	if !strings.Contains(mdl.lastReq.System, compactSummaryOnlyRetryTrailer) {
		t.Fatalf("retry trailer missing: %.200q", mdl.lastReq.System)
	}
}

// seqCompactModel 按序返回响应，记录每次请求。
type seqCompactModel struct {
	resps   []string
	i       int
	lastReq model.Request
}

func (s *seqCompactModel) Complete(_ context.Context, req model.Request) (*model.Response, error) {
	s.lastReq = req
	if s.i >= len(s.resps) {
		return nil, errors.New("no more responses")
	}
	r := s.resps[s.i]
	s.i++
	return &model.Response{Message: model.Message{Content: r}}, nil
}

func (s *seqCompactModel) CompleteStream(ctx context.Context, req model.Request, cb model.StreamHandler) error {
	resp, err := s.Complete(ctx, req)
	if err != nil {
		return err
	}
	return cb(model.StreamResult{Final: true, Response: resp})
}

// 跨文件边界：前文件尾段（无后续标题）不得吸入下一文件内容（对抗性审查
// 问题 3）。
func TestCompactInstructionsSectionStopsAtNextFileHeader(t *testing.T) {
	family := "Contents of /home/u/.claude/CLAUDE.md (user):\n## Compact Instructions\nkeep this\n" +
		"Contents of /p/CLAUDE.md (project):\nother file content\n"
	got := compactInstructionsFromClaudeMd(family)
	if got != "keep this" {
		t.Fatalf("section leaked into next file: %q", got)
	}
}

// L1（验收后小修）：reactiveCompact（prompt-too-long 兜底）同样注入
// CompactInstructions——兜底 compactor 携带了该字段，消费入口不能漏。
func TestReactiveCompactInjectsCompactInstructions(t *testing.T) {
	mdl := &compactStubModel{resp: "<summary>ok</summary>"}
	comp := newCompactor(CompactConfig{Enabled: true, PreserveCount: 2, Threshold: 0.1}, 1).
		withCompactInstructions("兜底压缩也要保留 X 主题")
	hist := message.NewHistory()
	for i := 0; i < 6; i++ {
		hist.Append(msgWithTokens("user", 300))
	}
	ok, err := comp.reactiveCompact(context.Background(), hist, mdl, "s1")
	if err != nil || !ok {
		t.Fatalf("reactiveCompact ok=%v err=%v", ok, err)
	}
	if !strings.Contains(mdl.last.System, "兜底压缩也要保留 X 主题") {
		t.Fatalf("instructions missing from reactive summary prompt: %.200q", mdl.last.System)
	}
}

// L1 回归护栏：无 instructions 时 reactiveCompact 的 prompt 与现状逐字节一致。
func TestReactiveCompactWithoutInstructionsKeepsPromptByteIdentical(t *testing.T) {
	mdl := &compactStubModel{resp: "<summary>ok</summary>"}
	comp := newCompactor(CompactConfig{Enabled: true, PreserveCount: 2, Threshold: 0.1}, 1)
	hist := message.NewHistory()
	for i := 0; i < 6; i++ {
		hist.Append(msgWithTokens("user", 300))
	}
	if _, err := comp.reactiveCompact(context.Background(), hist, mdl, "s1"); err != nil {
		t.Fatalf("reactiveCompact: %v", err)
	}
	if mdl.last.System != compactSummaryPrompt {
		t.Fatalf("reactive prompt changed without instructions:\n got=%.120q", mdl.last.System)
	}
}

// H2 收紧（验收后小修 O1）：仅 `## Compact Instructions` 命中，#/### 级不命中
// （贴官方语义，缩窄 fence 内伪标题误命中面）。
func TestCompactInstructionsHeadingLevelRestriction(t *testing.T) {
	if s := compactInstructionsFromClaudeMd("# Compact Instructions\nh1"); s != "" {
		t.Fatalf("H1 matched: %q", s)
	}
	if s := compactInstructionsFromClaudeMd("### Compact Instructions\nh3"); s != "" {
		t.Fatalf("H3 matched: %q", s)
	}
	if s := compactInstructionsFromClaudeMd("## Compact Instructions\nh2"); s != "h2" {
		t.Fatalf("H2 should match: got %q", s)
	}
}
