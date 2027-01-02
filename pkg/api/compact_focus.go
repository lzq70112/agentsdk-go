package api

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// 票 01（对齐剩余缺口）：/compact <focus> 与 CLAUDE.md "Compact Instructions"
// 的压缩侧重控制。focus 拼入摘要 prompt 的侧重指令段（仅手动路径）；
// CompactInstructions（宿主从 CLAUDE.md "Compact Instructions" 段提取，或
// 直接构造）由 compactor 持有，手动与阈值自动两条压缩路径都注入。
// 官方语义：CLAUDE.md 的 "Compact Instructions" 段是独立段落标题（markdown H2，
// 不限大小写空白），自动参与摘要 prompt。

const (
	// compactFocusSectionHeader 是 focus/CompactInstructions 在摘要 prompt 中
	// 的侧重指令段头。
	compactFocusSectionHeader = "Compaction Focus Instructions"
	// compactExtraMaxBytes 是 focus 与 CompactInstructions 合并后注入文本的
	// 字节上限（票面风险项：摘要 prompt 长度膨胀防护）。
	compactExtraMaxBytes = 2048
	// compactInstructionsMaxSectionBytes 是单个 CompactInstructions 值的截断
	// 上限（与 focus 各自预算，避免互相挤占）。
	compactInstructionsMaxBytes = 2048
)

// withCompactInstructions 注入压缩侧重指令（来源：CLAUDE.md "Compact
// Instructions" 段或宿主直接构造）。nil/空串 = 不注入（行为与旧版一致）。
func (c *compactor) withCompactInstructions(instructions string) *compactor {
	if c != nil {
		c.compactInstructions = strings.TrimSpace(instructions)
	}
	return c
}

// compactExtraPrompt 组装侧重指令段：header + focus（仅手动路径传）+
// CompactInstructions。两者都为空返回空串，prompt 保持逐字节现状。
func buildCompactExtraPrompt(focus, instructions string) string {
	focus = strings.TrimSpace(focus)
	instructions = strings.TrimSpace(instructions)
	if focus == "" && instructions == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString(compactFocusSectionHeader)
	b.WriteString(":\n")
	if focus != "" {
		b.WriteString("The user requested this compaction to focus on:\n")
		b.WriteString(truncateCompactText(focus, compactExtraMaxBytes))
		b.WriteString("\nPrioritize preserving details related to the above focus when writing the summary; other topics may be condensed more aggressively.\n")
	}
	if instructions != "" {
		b.WriteString("Project compaction instructions (from CLAUDE.md \"Compact Instructions\"):\n")
		b.WriteString(truncateCompactText(instructions, compactInstructionsMaxBytes))
		b.WriteString("\nFollow these instructions when writing the summary.\n")
	}
	return "\n\n" + b.String()
}

// truncateCompactText 按字节预算截断且不切断 UTF-8 序列（复用 truncateUTF8）。
func truncateCompactText(s string, maxBytes int) string {
	return truncateUTF8(s, maxBytes)
}

// compactInstructionsFromClaudeMd 从 CLAUDE.md 家族拼接文本中提取
// "Compact Instructions" 段（官方语义为独立 H2 段落标题，`## Compact
// Instructions`，大小写与冒号容错，其他级标题不命中）。无该段返回空串。
// 输入是 LoadClaudeMdFamily(Rooted) 的拼接产物（每文件带 "Contents of ..."
// header）；段落在单文件内闭合于下一个标题行或下一文件的 header 行，到文本尾
// 自动闭合。
func compactInstructionsFromClaudeMd(family string) string {
	lines := strings.Split(family, "\n")
	inSection := false
	// inFence 跟踪 ``` / ~~~ 代码围栏（票 15 ③，B-DEF-11/12）：围栏内的
	// "## Compact Instructions" 是示例文本，不是段落标题，不得命中。
	inFence := false
	fenceMark := ""
	var out []string
	flush := func() string {
		text := strings.TrimSpace(strings.Join(out, "\n"))
		out = nil
		return text
	}
	for _, line := range lines {
		if mark, ok := fenceToggle(line, inFence, fenceMark); ok {
			inFence = !inFence
			if inFence {
				fenceMark = mark
			} else {
				fenceMark = ""
			}
			// 围栏开/闭行与其内容都不进段体（示例代码不是压缩指令）。
			continue
		}
		if inFence {
			continue
		}
		if strings.HasPrefix(line, "#") {
			if inSection {
				// 段内遇到下一个标题行 → 段落结束。
				return flush()
			}
			if isCompactInstructionsHeading(line) {
				inSection = true
			}
			continue
		}
		if inSection && strings.HasPrefix(line, "Contents of ") {
			// 家族拼接的文件 header 行（"Contents of <path> (scope):"，不以 # 开头）
			// 同样是段边界：否则前文件尾段会把下一文件内容吸进来。
			return flush()
		}
		if inSection {
			out = append(out, line)
		}
	}
	if inSection {
		return flush()
	}
	return ""
}

// fenceToggle 判断该行是否开启/关闭代码围栏。开启时返回分隔标记（``` 或
// ~~~，含缩进变体）；已在围栏内时只有同一标记（允许更长，CommonMark 语义）
// 才关闭。
func fenceToggle(line string, inFence bool, fenceMark string) (string, bool) {
	trimmed := strings.TrimLeft(line, " \t")
	if !strings.HasPrefix(trimmed, "```") && !strings.HasPrefix(trimmed, "~~~") {
		return "", false
	}
	mark := trimmed[:3]
	if inFence {
		if mark == fenceMark {
			return mark, true
		}
		return "", false
	}
	return mark, true
}

// isCompactInstructionsHeading 判断标题行是否为 "Compact Instructions" 段：
// 官方语义为 H2（`## Compact Instructions`，井号后必须有空格分隔——
// `##Compact` 是伪标题不命中），大小写与尾部冒号容错；其他级标题不命中。
// 尾随注释（`// …` 或 `/* … */`）剥离后再比对（票 39：`## Compact
// Instructions // note` 仍命中，注释不影响标题判定）。
func isCompactInstructionsHeading(line string) bool {
	trimmed := strings.TrimLeft(line, " ")
	if !strings.HasPrefix(trimmed, "## ") && !strings.HasPrefix(trimmed, "##\t") {
		return false
	}
	t := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(trimmed, "##"), " \t"))
	t = stripTrailingComment(t)
	// 行内 /* */ 剥除可能留下连续空白（"Compact  Instructions"），折叠后再比对。
	t = strings.Join(strings.Fields(t), " ")
	t = strings.TrimRight(t, ":：")
	return strings.EqualFold(strings.TrimSpace(t), "compact instructions")
}

// stripTrailingComment 剥离标题文本中的尾随注释段：`/* … */`（含跨内容内联）
// 与 `// …`。仅用于标题行判定，不影响段体内容。
func stripTrailingComment(s string) string {
	if i := strings.Index(s, "/*"); i >= 0 {
		if end := strings.Index(s[i+2:], "*/"); end >= 0 {
			s = s[:i] + s[i+2+end+2:]
		} else {
			s = s[:i]
		}
	}
	if i := strings.Index(s, "//"); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

// CompactSessionWithFocus 是 CompactSession 的 focus 变体：focus 拼入摘要
// prompt 的侧重指令段（仅本次手动压缩生效）。守卫、错误语义与 CompactSession
// 完全一致。focus 为空白时等价于未传（不注入侧重段）。
func (rt *Runtime) CompactSessionWithFocus(ctx context.Context, sessionID, focus string) (compacted bool, summaryChars int, err error) {
	if rt == nil || rt.compactor == nil {
		return false, 0, errors.New("api: compaction is not enabled (AutoCompact disabled)")
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return false, 0, errors.New("api: session id is empty")
	}
	release, err := rt.tryReserveCompact(sessionID)
	if err != nil {
		return false, 0, err
	}
	defer release()
	hist, ok := rt.histories.Loaded(sessionID)
	if !ok {
		return false, 0, fmt.Errorf("%w: session %s is not loaded", ErrCompactNothingToCompact, sessionID)
	}
	mdl := rt.opts.Model
	if mdl == nil {
		return false, 0, errors.New("api: compaction enabled but model is nil")
	}
	compacted, chars, err := rt.compactor.manualCompactWithFocus(ctx, hist, mdl, sessionID, strings.TrimSpace(focus))
	return compacted, chars, err
}
