package toolbuiltin

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

const (
	// memoryReviewMaxFiles 对齐召回扫描的容量边界（memory_store 同款 200）。
	memoryReviewMaxFiles = 200
	// memoryReviewMaxFrontmatterLines frontmatter 只读前 30 行（对齐召回扫描）。
	memoryReviewMaxFrontmatterLines = 30
	// memoryReviewMaxDesc 展示时 description 的截断长度。
	memoryReviewMaxDesc = 120

	// MemoryReviewToolName 是 memory_review 工具的注册名（builtinOrder 与
	// 宿主 EnabledBuiltinTools 白名单按此名启用）。
	MemoryReviewToolName = "memory_review"
)

// memoryReviewToolDesc 描述工具用途与边界：只读扫描，梳理动作由模型用
// read/write/edit 执行（记忆目录写守卫照常生效）。
const memoryReviewToolDesc = `
Scan the current session's memory bucket directory and list every topic memory
file with its type, modification time, size, and description, plus detected
duplicate signals (same normalized topic or identical description).
Read-only: it does not modify anything. Use it before consolidating memories,
then merge/rewrite/delete the actual files with read/write/edit following the
consolidation guide returned with the listing.
`

var memoryReviewSchema = &tool.JSONSchema{
	Type:       "object",
	Properties: map[string]interface{}{},
}

// memoryReviewGuide 是梳理指引（对齐 comate prompts/memory/dream.md 的合并纪律，
// 裁剪掉其后台子代理专属部分：MEMORY.md 索引维护、logs/与会话转录数据源、
// 跨进程锁与节流）。随清单一起返回，供模型就地执行梳理。
const memoryReviewGuide = `
## How to consolidate (memory review guide)

Fix problems using read/write/edit; writes are guarded to the memory directory.

1. Merge duplicates: when several files record the same topic, update ONE
   existing topic file instead of keeping copies, and preserve valuable detail
   that appears in only one of them.
2. Fix contradictions: if two files disagree, correct the wrong one at its
   source. If current findings disprove an old memory, rewrite it.
3. Convert relative dates ("yesterday", "last week") to absolute dates so they
   stay interpretable after time passes.
4. Keep the frontmatter contract: one topic per file with name / description /
   type (user, feedback, project, reference). description is the recall key -
   keep it specific. feedback and project bodies carry **Why:** and
   **How to apply:** lines.
5. Do not keep code structure, file paths, architecture snapshots, git history,
   debugging recipes, or temporary task state - only the surprising,
   non-obvious parts survive a review.
6. Delete a file only when it is fully superseded or wrong; when in doubt,
   merge instead of delete.

Finish with a brief report: what was merged, what was deleted, what was left
untouched. If the memories are already tight, say so - do not change files for
the sake of changing them.
`

// MemoryReviewTool 只读扫描当前会话的记忆桶目录，产出梳理所需的清单与指引。
// bucketDir 由宿主（runtime 装配侧）注入：从 ctx 解析当前会话并返回其记忆桶
// 绝对路径；Memory 禁用时为 nil，此时工具不注册。
type MemoryReviewTool struct {
	bucketDir func(ctx context.Context) (string, error)
}

// NewMemoryReviewTool 构造 memory_review 工具。bucketDir 在每次 Execute 时以
// 当前 ctx 调用（会话 ID 经 runtime 注入 ctx，由装配侧闭包解析成桶目录）。
func NewMemoryReviewTool(bucketDir func(ctx context.Context) (string, error)) *MemoryReviewTool {
	return &MemoryReviewTool{bucketDir: bucketDir}
}

func (t *MemoryReviewTool) Name() string        { return MemoryReviewToolName }
func (t *MemoryReviewTool) Description() string { return memoryReviewToolDesc }
func (t *MemoryReviewTool) Schema() *tool.JSONSchema {
	return memoryReviewSchema
}
func (t *MemoryReviewTool) Metadata() tool.Metadata {
	return tool.Metadata{IsReadOnly: true, IsConcurrencySafe: true}
}

// memoryReviewEntry 是清单里的一条记忆文件摘要。
type memoryReviewEntry struct {
	Path        string `json:"path"`
	Name        string `json:"name"`
	Type        string `json:"type"`
	Description string `json:"description"`
	ModTime     string `json:"mod_time"`
	Bytes       int64  `json:"bytes"`
	TopicKey    string `json:"-"`
}

func (t *MemoryReviewTool) Execute(ctx context.Context, params map[string]interface{}) (*tool.ToolResult, error) {
	if ctx == nil {
		return nil, errors.New("context is nil")
	}
	if t == nil || t.bucketDir == nil {
		return nil, errors.New("memory review is not available: memory is disabled")
	}
	dir, err := t.bucketDir(ctx)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("memory review: memory directory is not configured")
	}

	entries, truncated, err := scanMemoryBucket(dir)
	if err != nil {
		return nil, err
	}
	duplicates := findMemoryDuplicates(entries)

	var b strings.Builder
	if len(entries) == 0 {
		b.WriteString(fmt.Sprintf("no memory files yet in %s\n", dir))
	} else {
		fmt.Fprintf(&b, "memory bucket %s: %d file(s)%s\n\n", dir, len(entries), truncationSuffix(truncated))
		for _, e := range entries {
			fmt.Fprintf(&b, "- %s | type=%s | %s | %d bytes\n  desc: %s\n",
				e.Path, e.Type, e.ModTime, e.Bytes, e.Description)
		}
		if len(duplicates) > 0 {
			b.WriteString("\n## Duplicate signals\n")
			for _, pair := range duplicates {
				fmt.Fprintf(&b, "- %s\n", pair)
			}
		}
		b.WriteString(memoryReviewGuide)
	}

	data := map[string]interface{}{
		"dir":        dir,
		"count":      len(entries),
		"truncated":  truncated,
		"files":      entries,
		"duplicates": duplicates,
	}
	return &tool.ToolResult{Success: true, Output: b.String(), Data: data}, nil
}

// scanMemoryBucket 收集目录下 .md 主题文件（排除 MEMORY.md 索引），按 mtime
// 倒序、最多 memoryReviewMaxFiles 个；解析 frontmatter 的 name/description/type。
func scanMemoryBucket(dir string) ([]memoryReviewEntry, bool, error) {
	type candidate struct {
		path  string
		mtime int64
	}
	var files []candidate
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil // 读侧问题逐条跳过，不让整体扫描失败
		}
		if d.IsDir() || !strings.EqualFold(filepath.Ext(d.Name()), ".md") {
			return nil
		}
		if strings.EqualFold(d.Name(), "MEMORY.md") {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return nil
		}
		files = append(files, candidate{path: path, mtime: info.ModTime().UnixNano()})
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		return nil, false, fmt.Errorf("memory review: scan %s: %w", dir, err)
	}
	sort.SliceStable(files, func(i, j int) bool { return files[i].mtime > files[j].mtime })
	truncated := len(files) > memoryReviewMaxFiles
	if truncated {
		files = files[:memoryReviewMaxFiles]
	}

	entries := make([]memoryReviewEntry, 0, len(files))
	for _, f := range files {
		e := memoryReviewEntry{Path: f.path, Type: "reference"}
		if info, infoErr := os.Stat(f.path); infoErr == nil {
			e.Bytes = info.Size()
			e.ModTime = info.ModTime().Format("2006-01-02 15:04")
		}
		parseMemoryFrontmatter(f.path, &e)
		e.TopicKey = normalizeMemoryTopic(filepath.Base(f.path))
		entries = append(entries, e)
	}
	return entries, truncated, nil
}

// parseMemoryFrontmatter 读文件前 memoryReviewMaxFrontmatterLines 行，提取
// YAML frontmatter 的 name/description/type；解析失败保持默认值。
func parseMemoryFrontmatter(path string, e *memoryReviewEntry) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	lines := strings.Split(string(data), "\n")
	if len(lines) > memoryReviewMaxFrontmatterLines {
		lines = lines[:memoryReviewMaxFrontmatterLines]
	}
	inBlock := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "---" {
			if inBlock {
				break
			}
			inBlock = true
			continue
		}
		if !inBlock {
			continue
		}
		key, value, ok := strings.Cut(trimmed, ":")
		if !ok {
			continue
		}
		value = strings.TrimSpace(strings.Trim(strings.TrimSpace(value), `"'`))
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "name":
			e.Name = value
		case "description":
			e.Description = value
		case "type":
			if value != "" {
				e.Type = value
			}
		}
	}
	if len(e.Description) > memoryReviewMaxDesc {
		e.Description = e.Description[:memoryReviewMaxDesc] + "…"
	}
}

// normalizeMemoryTopic 把文件名归一成主题键：去 .md、去日期段（YYYY-MM-DD
// 分词后为 4-2-2 数字三连段 / YYYYMMDD 八位数字）、去版本后缀（v2/rewritten/
// final/copy/draft）——键相同即潜在重复。
func normalizeMemoryTopic(filename string) string {
	topic := strings.TrimSuffix(filename, filepath.Ext(filename))
	topic = strings.ToLower(topic)
	fields := strings.FieldsFunc(topic, func(r rune) bool {
		return r == '-' || r == '_' || r == ' '
	})
	kept := make([]string, 0, len(fields))
	for i := 0; i < len(fields); {
		f := fields[i]
		switch {
		case len(f) == 8 && isAllDigits(f): // 20261130
			i++
			continue
		case len(f) == 4 && isAllDigits(f) && i+2 < len(fields) &&
			len(fields[i+1]) == 2 && isAllDigits(fields[i+1]) &&
			len(fields[i+2]) == 2 && isAllDigits(fields[i+2]): // 2026-11-30
			i += 3
			continue
		case f == "v2" || f == "v3" || f == "written" || f == "rewritten" || f == "final" || f == "copy" || f == "draft":
			i++
			continue
		}
		kept = append(kept, f)
		i++
	}
	return strings.Join(kept, "-")
}

func isAllDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return len(s) > 0
}

// findMemoryDuplicates 返回人读的重复信号行：同主题键成组、description 完全
// 相同成对。
func findMemoryDuplicates(entries []memoryReviewEntry) []string {
	if len(entries) < 2 {
		return nil
	}
	byKey := make(map[string][]string)
	descSeen := make(map[string]string)
	var signals []string
	for _, e := range entries {
		name := filepath.Base(e.Path)
		if e.TopicKey != "" {
			byKey[e.TopicKey] = append(byKey[e.TopicKey], name)
		}
		if e.Description != "" {
			if prev, ok := descSeen[e.Description]; ok && prev != name {
				signals = append(signals, fmt.Sprintf("identical description: %s <-> %s", prev, name))
			} else {
				descSeen[e.Description] = name
			}
		}
	}
	keys := make([]string, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		names := byKey[k]
		if len(names) > 1 {
			sort.Strings(names)
			signals = append(signals, fmt.Sprintf("same topic %q: %s", k, strings.Join(names, ", ")))
		}
	}
	return signals
}

func truncationSuffix(truncated bool) string {
	if truncated {
		return fmt.Sprintf(" (truncated to %d)", memoryReviewMaxFiles)
	}
	return ""
}
