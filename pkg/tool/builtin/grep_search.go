package toolbuiltin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/lzq70112/agentsdk-go/pkg/gitignore"
	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
)

type grepSearchOptions struct {
	before           int
	after            int
	glob             string
	typeGlobs        []string
	root             string
	multiline        bool
	gitignoreMatcher *gitignore.Matcher
}

// grepFileReadCap 单文件读入上限（票 13 GA-S3-03）：超过只读前缀进内存，
// 不发生全量 ReadFile。
const grepFileReadCap = 4 << 20 // 4 MiB

// grepDirSearchMetrics 一次目录搜索的跳过/剪枝计数（票 13 GA-S3-04/05）：
// 透出到结果 data，模型才能区分「真的没有」与「搜得不完整」。
type grepDirSearchMetrics struct {
	skippedErrors  int
	skippedBinary  int
	skippedTooBig  int
	depthTruncated bool
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

type fileCount struct {
	File  string `json:"file"`
	Count int    `json:"count"`
}

type formattedGrepResult struct {
	output       string
	matches      []GrepMatch
	files        []string
	counts       map[string]int
	displayCount int
	truncated    bool
}

func (g *GrepTool) searchDirectory(ctx context.Context, root string, re *regexp.Regexp, opts grepSearchOptions, matches *[]GrepMatch) (bool, error) {
	root = filepath.Clean(root)
	opts.root = root
	metrics := &grepDirSearchMetrics{}
	g.lastMetrics = metrics
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			// 非根入口的遍历错误（无权限目录等）记 skip 继续（票 13 GA-S3-04）：
			// 一个坏条目毁掉整目录搜索比漏掉它伤害大；根目录自身仍报错。
			if path != root {
				metrics.skippedErrors++
				return nil
			}
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}

		// Filter out gitignored paths
		if opts.gitignoreMatcher != nil {
			relPath := displayPath(path, root)
			if opts.gitignoreMatcher.Match(relPath, d.IsDir()) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
		}

		if d.IsDir() {
			// VCS 元数据目录硬剪枝（票 18 GA-S4-08）：对齐 glob 的
			// vcsPruningFS——.git 等体量巨大且无搜索价值，无论是否 respect
			// gitignore 都不进入。根目录本身是 VCS 目录时不剪（显式指定即信任）。
			if path != root {
				if _, banned := excludedVCSDirsSet[d.Name()]; banned {
					return filepath.SkipDir
				}
			}
			if relativeDepth(root, path) > g.maxDepth {
				// 深度剪枝标记（票 13 GA-S3-05）：静默 SkipDir 会让模型把
				// 不完整结果当完整结果。
				metrics.depthTruncated = true
				return filepath.SkipDir
			}
			return nil
		}
		skip, sizeCapped, err := g.searchFile(ctx, path, re, opts, matches)
		switch {
		case err != nil:
			if path == root {
				return err
			}
			// 单文件错误不终止整目录搜索（票 13 GA-S3-04）。
			metrics.skippedErrors++
			return nil
		case skip:
			metrics.skippedBinary++
			return nil
		case sizeCapped:
			metrics.skippedTooBig++
		}
		return nil
	})
	if errors.Is(err, errGrepLimitReached) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, nil
}

// searchFile 单文件匹配。返回值：(binarySkip, sizeCapped, error)——binarySkip
// 表示文件经 NUL 嗅探判定为二进制已跳过（票 13 GA-S3-03）；sizeCapped 表示
// 文件超 grepFileReadCap，只读了前缀（大文本限幅，不整文件进内存）。
func (g *GrepTool) searchFile(ctx context.Context, path string, re *regexp.Regexp, opts grepSearchOptions, matches *[]GrepMatch) (bool, bool, error) {
	if err := ctx.Err(); err != nil {
		return false, false, err
	}
	if g.policy != nil {
		if err := g.policy.Validate(path); err != nil {
			return false, false, err
		}
	}
	allowed, err := opts.allow(path)
	if err != nil {
		return false, false, err
	}
	if !allowed {
		return false, false, nil
	}
	// 票 02-b：读取侧句柄化——策略支持 OpenValidatedPolicy 时以原子打开句柄
	// 替代 os.Open（Validate→Open 合一，列出后文件被换的窗口在读时刻拒绝）；
	// 旧策略/测试桩回落 os.Open（行为不劣于现状，设计 §3 grep 行「实现成本
	// 低则一并做」）。
	var f *os.File
	if op, ok := g.policy.(sandbox.OpenValidatedPolicy); ok {
		h, herr := op.OpenValidated(path, false)
		if herr != nil {
			return false, false, herr
		}
		f = h
	} else {
		h, herr := os.Open(path)
		if herr != nil {
			return false, false, fmt.Errorf("read file: %w", herr)
		}
		f = h
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return false, false, fmt.Errorf("read file: %w", err)
	}
	if info.IsDir() {
		return true, false, nil
	}
	// 大文本限幅（票 13 GA-S3-03）：只读前缀，不整文件进内存。
	capped := info.Size() > grepFileReadCap
	data, err := io.ReadAll(io.LimitReader(f, grepFileReadCap))
	if err != nil {
		return false, false, fmt.Errorf("read file: %w", err)
	}
	// 二进制嗅探（票 13 GA-S3-03）：命中 NUL 即跳过，二进制乱码不进文本管道、
	// 大二进制不进内存管道。
	if bytes.IndexByte(data, 0) >= 0 {
		return true, false, nil
	}
	contents := string(data)
	if capped {
		contents = strings.TrimRight(contents, "\r\n")
	}
	lines := splitGrepLines(contents)
	display := displayPath(path, g.root)

	if opts.multiline {
		cursor := 0
		lineNumber := 1
		for _, loc := range re.FindAllStringIndex(contents, -1) {
			start := loc[0]
			lineNumber += strings.Count(contents[cursor:start], "\n")
			cursor = start
			match := GrepMatch{
				File:  display,
				Line:  lineNumber,
				Match: strings.TrimRight(contents[loc[0]:loc[1]], "\r\n"),
			}
			if before, after := surroundingLines(lines, lineNumber-1, opts.before, opts.after); len(before) > 0 || len(after) > 0 {
				if len(before) > 0 {
					match.Before = before
				}
				if len(after) > 0 {
					match.After = after
				}
			}
			*matches = append(*matches, match)
			if len(*matches) >= g.maxResults {
				return false, false, nil
			}
		}
		return false, capped, nil
	}

	for idx, line := range lines {
		if !re.MatchString(line) {
			continue
		}
		match := GrepMatch{
			File:  display,
			Line:  idx + 1,
			Match: line,
		}
		if before, after := surroundingLines(lines, idx, opts.before, opts.after); len(before) > 0 || len(after) > 0 {
			if len(before) > 0 {
				match.Before = before
			}
			if len(after) > 0 {
				match.After = after
			}
		}
		*matches = append(*matches, match)
		if len(*matches) >= g.maxResults {
			return false, false, nil
		}
	}
	return false, capped, nil
}

func (opts grepSearchOptions) allow(path string) (bool, error) {
	rel := path
	if opts.root != "" {
		if r, err := filepath.Rel(opts.root, path); err == nil {
			clean := filepath.Clean(r)
			if !strings.HasPrefix(clean, "..") {
				rel = clean
			}
		}
	}
	if opts.glob != "" {
		ok, err := filepath.Match(opts.glob, rel)
		if err != nil {
			return false, fmt.Errorf("invalid glob %q: %w", opts.glob, err)
		}
		if !ok {
			return false, nil
		}
	}
	if len(opts.typeGlobs) > 0 {
		base := filepath.Base(path)
		matched := false
		for _, pattern := range opts.typeGlobs {
			ok, err := filepath.Match(pattern, base)
			if err != nil {
				return false, fmt.Errorf("invalid type pattern %q: %w", pattern, err)
			}
			if ok {
				matched = true
				break
			}
		}
		if !matched {
			return false, nil
		}
	}
	return true, nil
}

func relativeDepth(base, target string) int {
	if base == target {
		return 0
	}
	rel, _ := filepath.Rel(base, target)
	rel = filepath.Clean(rel)
	if rel == "." || strings.HasPrefix(rel, "..") {
		return 0
	}
	return len(strings.Split(rel, string(filepath.Separator)))
}

func splitGrepLines(contents string) []string {
	if contents == "" {
		return nil
	}
	lines := strings.Split(contents, "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], "\r")
	}
	return lines
}

func surroundingLines(lines []string, idx, before, after int) ([]string, []string) {
	if before <= 0 && after <= 0 {
		return nil, nil
	}
	start := idx - before
	if start < 0 {
		start = 0
	}
	beforeLines := append([]string(nil), lines[start:idx]...)

	end := idx + after + 1
	if end > len(lines) {
		end = len(lines)
	}
	afterLines := append([]string(nil), lines[idx+1:end]...)
	return beforeLines, afterLines
}

func applyWindow[T any](items []T, offset, head int) ([]T, bool, bool) {
	if len(items) == 0 {
		return nil, false, false
	}
	if offset >= len(items) {
		// offset 越界（纯翻页超尾）不标 truncated（票 18 GA-S4-07）：结果集
		// 完整（为空），标 truncated 会误导模型以为还有更多命中。
		return nil, false, true
	}
	end := len(items)
	if head > 0 && offset+head < end {
		end = offset + head
	}
	truncated := offset > 0 || end < len(items)
	return items[offset:end], truncated, false
}

const grepNoMoreResultsNote = "no more results (offset beyond available matches)"

func uniqueFiles(matches []GrepMatch) []string {
	seen := make(map[string]struct{})
	files := make([]string, 0, len(matches))
	for _, match := range matches {
		if _, ok := seen[match.File]; ok {
			continue
		}
		seen[match.File] = struct{}{}
		files = append(files, match.File)
	}
	return files
}

func collectFileCounts(matches []GrepMatch) []fileCount {
	if len(matches) == 0 {
		return nil
	}
	counter := make(map[string]int)
	ordered := make([]fileCount, 0, len(matches))
	for _, match := range matches {
		if counter[match.File] == 0 {
			ordered = append(ordered, fileCount{File: match.File})
		}
		counter[match.File]++
	}
	for i := range ordered {
		ordered[i].Count = counter[ordered[i].File]
	}
	return ordered
}

func countsToMap(entries []fileCount) map[string]int {
	if len(entries) == 0 {
		return nil
	}
	out := make(map[string]int, len(entries))
	for _, entry := range entries {
		out[entry.File] = entry.Count
	}
	return out
}

func formatContentOutput(matches []GrepMatch, lineNumbers bool) string {
	if len(matches) == 0 {
		return "no matches"
	}
	var b strings.Builder
	for i, match := range matches {
		if i > 0 {
			b.WriteByte('\n')
		}
		if lineNumbers {
			fmt.Fprintf(&b, "%s:%d: %s", match.File, match.Line, match.Match)
		} else {
			fmt.Fprintf(&b, "%s: %s", match.File, match.Match)
		}
		if len(match.Before) > 0 || len(match.After) > 0 {
			if len(match.Before) > 0 {
				for idx, line := range match.Before {
					fmt.Fprintf(&b, "\n  -%d: %s", len(match.Before)-idx, line)
				}
			}
			if len(match.After) > 0 {
				for idx, line := range match.After {
					fmt.Fprintf(&b, "\n  +%d: %s", idx+1, line)
				}
			}
		}
	}
	return b.String()
}

func formatFilesOutput(files []string) string {
	if len(files) == 0 {
		return "no matches"
	}
	return strings.Join(files, "\n")
}

func formatCountOutput(counts []fileCount) string {
	if len(counts) == 0 {
		return "no matches"
	}
	var b strings.Builder
	for i, entry := range counts {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%s: %d", entry.File, entry.Count)
	}
	return b.String()
}

func appendTruncatedNote(output string, truncated bool, shown int) string {
	if !truncated {
		return output
	}
	if output == "" {
		return fmt.Sprintf("... truncated to %d results", shown)
	}
	return fmt.Sprintf("%s\n... truncated to %d results", output, shown)
}

func formatGrepOutput(mode string, matches []GrepMatch, lineNumbers bool, headLimit, offset int, searchTruncated bool) formattedGrepResult {
	// pastEnd：offset 越界（纯翻页超尾）——结果完整为空，输出「无更多结果」
	// 提示且不标 truncated（票 18 GA-S4-07）；正常窗口内翻页仍标 truncated。
	pastEnd := len(matches) > 0 && offset >= len(matches)
	truncated := searchTruncated
	switch mode {
	case "content":
		window, paginated, _ := applyWindow(matches, offset, headLimit)
		truncated = truncated || paginated
		return formattedGrepResult{
			output:       formatPagedOutput(formatContentOutput(window, lineNumbers), truncated, pastEnd, len(window)),
			matches:      window,
			displayCount: len(window),
			truncated:    truncated,
		}
	case "count":
		counts := collectFileCounts(matches)
		window, paginated, _ := applyWindow(counts, offset, headLimit)
		truncated = truncated || paginated
		return formattedGrepResult{
			output:       formatPagedOutput(formatCountOutput(window), truncated, pastEnd, len(window)),
			counts:       countsToMap(window),
			displayCount: len(window),
			truncated:    truncated,
		}
	default:
		files := uniqueFiles(matches)
		window, paginated, _ := applyWindow(files, offset, headLimit)
		truncated = truncated || paginated
		return formattedGrepResult{
			output:       formatPagedOutput(formatFilesOutput(window), truncated, pastEnd, len(window)),
			files:        window,
			displayCount: len(window),
			truncated:    truncated,
		}
	}
}

// formatPagedOutput 统一翻页输出：越界给「无更多结果」，窗口内裁剪给
// truncated 注记，其余原样。
func formatPagedOutput(output string, truncated, pastEnd bool, shown int) string {
	if pastEnd {
		return grepNoMoreResultsNote
	}
	return appendTruncatedNote(output, truncated, shown)
}
