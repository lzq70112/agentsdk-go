package toolbuiltin

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"sync"
	"sync/atomic"

	"github.com/lzq70112/agentsdk-go/pkg/gitignore"
	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

const (
	grepResultLimit = 100
	grepMaxDepth    = 8
	grepMaxContext  = 5
	grepToolDesc    = `Search file contents using Go regexp (RE2 semantics).

Notes:
  - Prefer this tool over running grep via bash.
  - Supports regex patterns and file filtering via glob/type.
  - output_mode: files_with_matches (default), content, count.
  - Context: context_lines or -A/-B/-C; line numbers via -n (default true).
  - Pattern syntax: RE2 (Go regexp); escape literal braces (e.g. interface\{\}).
  - RE2 does NOT support backreferences (\1) or lookaround (?=...) / (?<=...).
    Rewrite such patterns with capture groups and post-filtering instead.`
)

var (
	grepSchema = &tool.JSONSchema{
		Type: "object",
		Properties: map[string]interface{}{
			"pattern": map[string]interface{}{
				"type":        "string",
				"description": "The regular expression pattern to search for in file contents",
			},
			"path": map[string]interface{}{
				"type":        "string",
				"description": "File or directory to search (relative to workspace root).",
				// 票 11：path 必填（官方 grep 的 path 可选、默认 cwd，本仓从严
				// 选必填，以免漏传静默变成全仓扫描）——schema 与运行时行为
				// 保持一致，按 schema 合法构造的调用不再必失败。
			},
			"output_mode": map[string]interface{}{
				"type":        "string",
				"description": "Output format: content | files_with_matches | count.",
				"enum":        []interface{}{"content", "files_with_matches", "count"},
				"default":     "files_with_matches",
			},
			"glob": map[string]interface{}{
				"type":        "string",
				"description": "File glob filter (e.g., *.js, **/*.tsx).",
			},
			"type": map[string]interface{}{
				"type":        "string",
				"description": "File type filter (e.g., js, py, rust, go).",
			},
			"-A": map[string]interface{}{
				"type":        "integer",
				"description": "Show N lines after each match.",
			},
			"-B": map[string]interface{}{
				"type":        "integer",
				"description": "Show N lines before each match.",
			},
			"-C": map[string]interface{}{
				"type":        "integer",
				"description": "Show N lines before and after each match.",
			},
			"context_lines": map[string]interface{}{
				"type":        "integer",
				"description": fmt.Sprintf("Lines of context to show before/after (0-%d).", grepMaxContext),
			},
			"-n": map[string]interface{}{
				"type":        "boolean",
				"description": "Show line numbers.",
				"default":     true,
			},
			"-i": map[string]interface{}{
				"type":        "boolean",
				"description": "Case-insensitive search.",
			},
			"head_limit": map[string]interface{}{
				"type":        "integer",
				"description": fmt.Sprintf("Limit output to first N results (0-%d).", grepResultLimit),
			},
			"offset": map[string]interface{}{
				"type":        "integer",
				"description": "Skip first N results before outputting matches.",
			},
			"multiline": map[string]interface{}{
				"type":        "boolean",
				"description": "Enable multiline regex mode for cross-line patterns.",
			},
		},
		Required: []string{"pattern", "path"},
	}
	errGrepLimitReached = errors.New("grep: result limit reached")
)

// GrepMatch captures a single match along with optional context.
type GrepMatch struct {
	File   string   `json:"file"`
	Line   int      `json:"line"`
	Match  string   `json:"match"`
	Before []string `json:"before,omitempty"`
	After  []string `json:"after,omitempty"`
}

// GrepTool enables scoped code searches.
type GrepTool struct {
	policy           sandbox.FileSystemPolicy
	root             string
	maxResults       int
	maxDepth         int
	maxContext       int
	respectGitignore atomic.Bool
	gitignoreMatcher *gitignore.Matcher
	// gitignoreOnce 序列化 matcher 惰性初始化（票 11）：SetRespectGitignore
	// 与并发 Execute 的双写路径曾无锁竞态。
	gitignoreOnce sync.Once
	// workdirOverride 会话工作目录覆盖层（票 08，nil = 未接线）：进树后默认
	// 搜索目录与相对 path 基准切到树根。
	workdirOverride *SessionWorkdirOverrides
	// lastMetrics 最近一次目录搜索的跳过/剪枝计数（票 13 GA-S3-04/05），
	// searchDirectory 写入、Execute 读取透出到 data（单线程工具执行面，无锁）。
	lastMetrics *grepDirSearchMetrics
}

// SetSessionWorkdirOverride 注入会话工作目录覆盖层（票 08）。
func (g *GrepTool) SetSessionWorkdirOverride(o *SessionWorkdirOverrides) {
	if g != nil {
		g.workdirOverride = o
	}
}

// NewGrepTool builds a GrepTool rooted at the current directory.
func NewGrepTool() *GrepTool { return NewGrepToolWithRoot("") }

// NewGrepToolWithRoot builds a GrepTool rooted at the provided directory.
func NewGrepToolWithRoot(root string) *GrepTool {
	resolved := resolveRoot(root)
	t := &GrepTool{
		policy:     sandbox.NewFileSystemAllowList(resolved),
		root:       resolved,
		maxResults: grepResultLimit,
		maxDepth:   grepMaxDepth,
		maxContext: grepMaxContext,
	}
	// Default to respecting .gitignore
	t.respectGitignore.Store(true)
	return t
}

// NewGrepToolWithSandbox builds a GrepTool using a custom sandbox.
func NewGrepToolWithSandbox(root string, policy sandbox.FileSystemPolicy) *GrepTool {
	resolved := resolveRoot(root)
	t := &GrepTool{
		policy:     policy,
		root:       resolved,
		maxResults: grepResultLimit,
		maxDepth:   grepMaxDepth,
		maxContext: grepMaxContext,
	}
	// Default to respecting .gitignore
	t.respectGitignore.Store(true)
	return t
}

// SetRespectGitignore configures whether the tool should respect .gitignore patterns.
func (g *GrepTool) SetRespectGitignore(respect bool) {
	g.respectGitignore.Store(respect)
	if respect {
		g.ensureGitignoreMatcher()
	}
}

// ensureGitignoreMatcher 一次性初始化 matcher（并发安全，票 11）。
func (g *GrepTool) ensureGitignoreMatcher() {
	g.gitignoreOnce.Do(func() {
		g.gitignoreMatcher, _ = gitignore.NewMatcher(g.root) //nolint:errcheck // best-effort gitignore
	})
}

func (g *GrepTool) Name() string { return "grep" }

func (g *GrepTool) Description() string { return grepToolDesc }

func (g *GrepTool) Schema() *tool.JSONSchema { return grepSchema }

func (g *GrepTool) Metadata() tool.Metadata {
	return tool.Metadata{IsReadOnly: true, IsConcurrencySafe: true}
}

func (g *GrepTool) Execute(ctx context.Context, params map[string]interface{}) (*tool.ToolResult, error) {
	if ctx == nil {
		return nil, errors.New("context is nil")
	}
	if g == nil {
		return nil, errors.New("grep tool is not initialised")
	}

	pattern, err := parseGrepPattern(params)
	if err != nil {
		return nil, err
	}
	outputMode, err := parseOutputMode(params)
	if err != nil {
		return nil, err
	}
	glob, err := parseGlobFilter(params)
	if err != nil {
		return nil, err
	}
	fileType, err := parseFileTypeFilter(params)
	if err != nil {
		return nil, err
	}
	headLimit, err := parseHeadLimit(params)
	if err != nil {
		return nil, err
	}
	if headLimit > g.maxResults {
		headLimit = g.maxResults
	}
	offset, err := parseOffset(params)
	if err != nil {
		return nil, err
	}
	beforeCtx, afterCtx, err := parseContextParams(params, g.maxContext)
	if err != nil {
		return nil, err
	}
	contextLines, err := parseContextLines(params, g.maxContext)
	if err != nil {
		return nil, err
	}
	if beforeCtx == 0 && afterCtx == 0 {
		beforeCtx = contextLines
		afterCtx = contextLines
	}
	caseInsensitive, _, err := parseBoolParam(params, "-i")
	if err != nil {
		return nil, err
	}
	showLineNumbers, providedLineNumbers, err := parseBoolParam(params, "-n")
	if err != nil {
		return nil, err
	}
	if !providedLineNumbers {
		showLineNumbers = true
	}
	multiline, _, err := parseBoolParam(params, "multiline")
	if err != nil {
		return nil, err
	}

	targetPath, info, err := g.resolveSearchPath(ctx, params)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	patternWithFlags := applyRegexFlags(pattern, caseInsensitive, multiline)

	re, err := regexp.Compile(patternWithFlags)
	if err != nil {
		return nil, fmt.Errorf("compile pattern %q: %w (grep uses RE2: backreferences (\\1) and lookaround (?=)/(?<=) 不支持，改用 capture groups + 逐文件过滤)", pattern, err)
	}

	matches := make([]GrepMatch, 0, minInt(8, g.maxResults))
	searchRoot := targetPath
	if !info.IsDir() {
		searchRoot = filepath.Dir(targetPath)
	}

	// Initialize gitignore matcher lazily if needed (并发安全，票 11)。
	if g.respectGitignore.Load() {
		g.ensureGitignoreMatcher()
	}

	options := grepSearchOptions{
		before:           beforeCtx,
		after:            afterCtx,
		glob:             glob,
		typeGlobs:        resolveTypeGlobs(fileType),
		root:             searchRoot,
		multiline:        multiline,
		gitignoreMatcher: g.gitignoreMatcher,
	}

	var truncated bool
	if info.IsDir() {
		truncated, err = g.searchDirectory(ctx, targetPath, re, options, &matches)
	} else {
		var skipBinary, sizeCapped bool
		skipBinary, sizeCapped, err = g.searchFile(ctx, targetPath, re, options, &matches)
		if err == nil && !skipBinary {
			// 单文件路径也透出限幅标记（票 13 GA-S3-03）。
			g.lastMetrics = &grepDirSearchMetrics{skippedTooBig: boolToInt(sizeCapped)}
		}
	}
	if err != nil {
		return nil, err
	}

	data := map[string]interface{}{
		"pattern":          pattern,
		"compiled_pattern": patternWithFlags,
		"path":             displayPath(targetPath, g.root),
		"matches":          nil,
		"count":            len(matches),
		"display_count":    0,
		"total_matches":    len(matches),
		"output_mode":      outputMode,
		"head_limit":       headLimit,
		"offset":           offset,
		"before_context":   beforeCtx,
		"after_context":    afterCtx,
		"line_numbers":     showLineNumbers,
		"case_insensitive": caseInsensitive,
		"multiline":        multiline,
		"glob":             glob,
		"type":             fileType,
		"truncated":        false,
	}
	formatted := formatGrepOutput(outputMode, matches, showLineNumbers, headLimit, offset, truncated)
	data["matches"] = formatted.matches
	data["display_count"] = formatted.displayCount
	data["truncated"] = formatted.truncated
	if len(formatted.files) > 0 {
		data["files"] = formatted.files
	}
	if len(formatted.counts) > 0 {
		data["counts"] = formatted.counts
	}
	// 票 13 GA-S3-04/05：跳过与剪枝计数透出——模型才能区分「真的没有」与
	// 「搜得不完整」（无权限文件被 skip、深度剪枝、二进制跳过、限幅文件）。
	if m := g.lastMetrics; m != nil {
		if m.skippedErrors > 0 {
			data["skipped_files"] = m.skippedErrors
		}
		if m.depthTruncated {
			data["depth_truncated"] = true
		}
		if m.skippedBinary > 0 {
			data["skipped_binary"] = m.skippedBinary
		}
		if m.skippedTooBig > 0 {
			data["size_capped_files"] = m.skippedTooBig
			// 票 T18/#29：截尾信息在结果正文内联可感知，不只依赖 data 通道。
			formatted.output = fmt.Sprintf("%s\n%d file(s) skipped (too large, searched first %d bytes only)",
				formatted.output, m.skippedTooBig, grepFileReadCap)
		}
	}

	return &tool.ToolResult{
		Success: true,
		Output:  formatted.output,
		Data:    data,
	}, nil
}
