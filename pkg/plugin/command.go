package plugin

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
	"unicode"

	"github.com/lzq70112/agentsdk-go/pkg/hooks"
	"github.com/lzq70112/agentsdk-go/pkg/sysproc"
)

// bashExecTimeout 是 !command 内联执行的超时上限（票 03 风险条款）。
const bashExecTimeout = 30 * time.Second

// Command is one commands/<name>.md definition: YAML frontmatter metadata plus
// a prompt template body. The SDK only stores and renders commands; deciding
// when to turn one into a prompt is up to the host (e.g. IM slash messages).
type Command struct {
	Name         string // file name without extension, lowercased
	Description  string
	ArgumentHint string
	Template     string
	// AllowedTools 与 Model 对齐官方 frontmatter：allowed-tools 在命令回合
	// 内收窄工具面，model 指定命令回合使用的模型。解析为逗号分隔清单/裸名，
	// 空串 = 不收窄/不切模型（由宿主消费，SDK 只存取）。
	AllowedTools []string
	Model        string
	// Source 记录命令来源目录（plugin root / 项目 .claude / 用户 home），
	// 供宿主展示与优先级排查；SDK 侧仅透传。
	Source string
}

// Render substitutes $ARGUMENTS (whole argument string) and $1..$9 (positional
// arguments split on whitespace; out-of-range becomes empty) in the template.
// It never executes `!cmd` or reads `@file` — callers with execution semantics
// use RenderContext.
func (c Command) Render(args string) string {
	out := strings.ReplaceAll(c.Template, "$ARGUMENTS", args)
	fields := strings.Fields(args)
	for i := 0; i < 9; i++ {
		token := "$" + fmt.Sprint(i+1)
		val := ""
		if i < len(fields) {
			val = fields[i]
		}
		out = strings.ReplaceAll(out, token, val)
	}
	return out
}

// RenderContext renders the template with argument substitution plus `!cmd`
// inline execution (SafetyCheck guarded, 30s timeout, run in projectRoot cwd;
// refused commands render as an inline error marker, never silently dropped)
// and `@path` file reads (relative to projectRoot; paths escaping the root are
// refused). projectRoot 为空时 @file 相对当前工作目录、!cmd 在当前目录执行。
func (c Command) RenderContext(args, projectRoot, cwd string) string {
	out := strings.ReplaceAll(c.Template, "$ARGUMENTS", args)
	fields := strings.Fields(args)
	for i := 0; i < 9; i++ {
		token := "$" + fmt.Sprint(i+1)
		val := ""
		if i < len(fields) {
			val = fields[i]
		}
		out = strings.ReplaceAll(out, token, val)
	}
	out = expandBashRefs(out, projectRoot, cwd)
	out = expandFileRefs(out, projectRoot)
	return out
}

var bashRefRe = regexp.MustCompile(`!\{([^}]+)\}|` + "`" + `!([^` + "`" + `]+)` + "`")

// escapedBashRefRe 匹配转义形态 \!{...}（票 15 ⑧，B-DEF-17）：反斜杠保护的
// 花括号引用不执行，渲染时只剥掉转义反斜杠保留原文，正文写「注意 \!{xxx}
// 格式」这类讲解文本不再误触发命令执行。反引号形态由 markdown 自身代码
// span 天然隔离，无需另设转义。
var escapedBashRefRe = regexp.MustCompile(`\\(!\{[^}]+\})`)

// expandBashRefs replaces !{cmd} / `!cmd` inline bash invocations with their
// stdout.官方文档口径是 `` !`cmd` `` 内联执行；这里同时接受 !{cmd} 花括号形态
// 以避免反引号在 markdown 模板中的转义负担。需要字面输出 !{...} 的场景写
// \!{...}（转义形态见 escapedBashRefRe）。
func expandBashRefs(template, projectRoot, cwd string) string {
	if !strings.Contains(template, "!") {
		return template
	}
	out := template
	// 转义形态先摘出为占位符（占位符不含 "!{"，不会再被 bashRefRe 命中），
	// 展开完再还原字面文本——直接剥反斜杠会让 !{...} 立刻被下一跳执行。
	var restore []struct{ ph, lit string }
	matches := escapedBashRefRe.FindAllStringSubmatch(out, -1)
	if len(matches) > 0 {
		idx := 0
		out = escapedBashRefRe.ReplaceAllStringFunc(out, func(m string) string {
			ph := "\x00escBashRef" + itoa(idx) + "\x00"
			restore = append(restore, struct{ ph, lit string }{ph, matches[idx][1]})
			idx++
			return ph
		})
	}
	out = bashRefRe.ReplaceAllStringFunc(out, func(m string) string {
		var cmd string
		if groups := bashRefRe.FindStringSubmatch(m); len(groups) == 3 {
			if groups[1] != "" {
				cmd = groups[1]
			} else {
				cmd = groups[2]
			}
		}
		result, err := execBashCommand(cmd, projectRoot, cwd)
		if err != nil {
			return fmt.Sprintf("[!cmd 执行失败: %v]", err)
		}
		return result
	})
	for _, r := range restore {
		out = strings.ReplaceAll(out, r.ph, r.lit)
	}
	return out
}

func itoa(n int) string {
	return fmt.Sprint(n)
}

// maxInlineStdout 限制 !{cmd} 内联执行取回 prompt 的 stdout 大小（票 35 #105/#116）：
// 无上限的命令输出会无限膨胀进 prompt；超限截断并附标记保留纠因信息。
const maxInlineStdout = 256 << 10 // 256 KiB

// truncateInlineStdout 把超限 stdout 截到 maxInlineStdout 并追加截断标记。
func truncateInlineStdout(s string) string {
	if len(s) <= maxInlineStdout {
		return s
	}
	return s[:maxInlineStdout] + "\n[stdout 截断: 超过 256KiB 上限]"
}

// execBashCommand 运行一条内联命令取 stdout：先过 hooks.SafetyCheck（危险
// 命令拒绝，复用既有守卫不另造轮子），30s 超时，工作目录优先 cwd（会话 cwd）
// 回落 projectRoot。平台 shell 选择复用 hooks.newShellCommand 的口径。
func execBashCommand(command, projectRoot, cwd string) (string, error) {
	command = strings.TrimSpace(command)
	if command == "" {
		return "", fmt.Errorf("empty command")
	}
	if err := hooks.SafetyCheck("bash", map[string]any{"command": command}); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), bashExecTimeout)
	defer cancel()
	cmd := newPluginShellCommand(ctx, command)
	dir := strings.TrimSpace(cwd)
	if dir == "" {
		dir = strings.TrimSpace(projectRoot)
	}
	if dir != "" {
		cmd.Dir = dir
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr // 票 35 #105：失败时并入 stderr，丢 stderr 会让失败无纠因信息
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return "", fmt.Errorf("%v: %s", err, truncateInlineStdout(msg))
		}
		return "", err
	}
	return truncateInlineStdout(strings.TrimRight(stdout.String(), "\n")), nil
}

// expandFileRefs replaces @path references with file contents read relative to
// projectRoot. Paths that escape the root (absolute paths, `..` traversal) are
// refused with an inline marker rather than silently dropped.
func expandFileRefs(template, projectRoot string) string {
	if !strings.Contains(template, "@") {
		return template
	}
	// 票 35 #116：email 形态先摘为占位符，防止其含点段被 fileRefRe 误当
	// 文件引用读取（与 escapedBashRefRe 同款摘出-还原机制）。
	var restore []struct{ ph, lit string }
	out := emailRefRe.ReplaceAllStringFunc(template, func(m string) string {
		ph := "\x00escEmailRef" + itoa(len(restore)) + "\x00"
		restore = append(restore, struct{ ph, lit string }{ph, m})
		return ph
	})
	out = fileRefRe.ReplaceAllStringFunc(out, func(m string) string {
		path := strings.TrimSpace(fileRefRe.FindStringSubmatch(m)[1])
		if path == "" {
			return m
		}
		content, err := readCommandFileRef(path, projectRoot)
		if err != nil {
			return fmt.Sprintf("[@%s 读取失败: %v]", path, err)
		}
		return content
	})
	for _, r := range restore {
		out = strings.ReplaceAll(out, r.ph, r.lit)
	}
	return out
}

// fileRefRe 按票面口径要求路径形 token（含 / 或 .，或以 ./ 开头）；纯 @word
// 不当文件引用。email 地址（user@example.com）的 @ 后 token 含点无法与
// @README.md 形态区分，由 expandFileRefs 先摘出为占位符保护（票 35 #116）。
var fileRefRe = regexp.MustCompile(`@([^\s@]+)`)

// emailRefRe 识别 email 形态：@ 前紧邻 word/./+- 字符。命中处不作文件引用，
// 展开期摘为占位符，展开后原样还原。
var emailRefRe = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[^\s@]+`)

// readCommandFileRef reads one @file reference: relative to projectRoot,
// absolute paths and any resolution escaping the root are rejected so a command
// template cannot pull arbitrary host files. projectRoot 为空时相对 @file 引用
// 直接拒绝（票 15 ⑦，B-DEF-16）：回落进程 CWD 会让校验基准随启动目录漂移，
// 同一模板时而放行时而拒绝；直连 SDK 的调用方必须显式传稳定根。
func readCommandFileRef(path, projectRoot string) (string, error) {
	if filepath.IsAbs(path) {
		return "", fmt.Errorf("absolute path not allowed")
	}
	base := strings.TrimSpace(projectRoot)
	if base == "" {
		return "", fmt.Errorf("project root is empty: relative @file reference is not allowed")
	}
	absBase, err := filepath.Abs(base)
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(filepath.Join(absBase, path))
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(absBase, abs)
	if err != nil {
		return "", err
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("path escapes project root")
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(data), "\n"), nil
}

// parseCommandFile splits a commands/*.md file into frontmatter metadata and
// template body. Frontmatter is optional for commands; description,
// argument-hint, allowed-tools and model keys are consumed.
func parseCommandFile(content string) (Command, error) {
	trimmed := strings.TrimPrefix(content, "\uFEFF")
	if !strings.HasPrefix(strings.TrimSpace(trimmed), "---") {
		return Command{Template: strings.TrimSpace(trimmed)}, nil
	}
	lines := strings.Split(trimmed, "\n")
	end := -1
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "---" {
			end = i
			break
		}
	}
	if end == -1 {
		return Command{}, fmt.Errorf("plugin: command frontmatter not closed")
	}
	meta := map[string]string{}
	lists := map[string][]string{}
	// 票 10（B-DEF-05）：allowed-tools 支持 YAML 列表形式（`allowed-tools:`
	// 换行 `- item`）——旧实现只认单行逗号/空白形式，列表形式解析为空导致
	// 用户收窄声明静默零收窄（矩阵 B-32 虚假完成）。列表值优先于单行值。
	var listKey string
	for _, line := range lines[1:end] {
		if item, ok := yamlListItem(line); ok {
			if listKey != "" {
				lists[listKey] = append(lists[listKey], item)
			}
			continue
		}
		listKey = ""
		key, val, ok := splitYAMLSimple(line)
		if !ok {
			continue
		}
		meta[key] = val
		if val == "" && key == "allowed-tools" {
			listKey = key // 后续 `- item` 行归入该键的列表
		}
	}
	body := strings.TrimSpace(strings.Join(lines[end+1:], "\n"))
	allowedTools, err := commandAllowedTools(meta, lists)
	if err != nil {
		return Command{}, err
	}
	return Command{
		Description:  meta["description"],
		ArgumentHint: meta["argument-hint"],
		AllowedTools: allowedTools,
		Model:        meta["model"],
		Template:     body,
	}, nil
}

// commandAllowedTools 解析 allowed-tools 最终值：YAML 列表形式优先（票 10），
// 单行逗号/空白形式回退。列表元素必须是可识别的裸工具名/规则（非空、不含
// flow 序列记号）——无法识别的值返回错误让加载方（Load → Discover →
// agent.go 装配处 warnf）告警，不再静默产出零收窄清单。
func commandAllowedTools(meta map[string]string, lists map[string][]string) ([]string, error) {
	if items, ok := lists["allowed-tools"]; ok && len(items) > 0 {
		out := make([]string, 0, len(items))
		for _, item := range items {
			if item == "" || strings.ContainsAny(item, "[]") {
				return nil, fmt.Errorf("plugin: command frontmatter allowed-tools: unrecognized list entry %q", item)
			}
			out = append(out, item)
		}
		return out, nil
	}
	if v := meta["allowed-tools"]; strings.Contains(v, "[") {
		return nil, fmt.Errorf("plugin: command frontmatter allowed-tools: unrecognized value %q", v)
	}
	return splitCommandToolList(meta["allowed-tools"]), nil
}

// yamlListItem 识别 frontmatter 列表行（可选缩进 + `- value`）。
func yamlListItem(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "- ") && trimmed != "-" {
		return "", false
	}
	return strings.Trim(strings.TrimSpace(strings.TrimPrefix(trimmed, "-")), `"'`), true
}

// splitCommandToolList parses allowed-tools frontmatter single-line value:
// comma or whitespace separated tool names. YAML list form is handled upstream
// by parseCommandFile (票 10). Empty value yields nil.
func splitCommandToolList(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" {
		return nil
	}
	raw = strings.Trim(raw, "[]")
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || unicode.IsSpace(r)
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		f = strings.TrimSpace(f)
		if f != "" {
			out = append(out, f)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func newPluginShellCommand(ctx context.Context, command string) *exec.Cmd {
	trimmed := strings.TrimSpace(command)
	if runtime.GOOS == "windows" {
		cmd := exec.CommandContext(ctx, "cmd", "/C", trimmed)
		sysproc.HideConsole(cmd)
		return cmd
	}
	return exec.CommandContext(ctx, "/bin/sh", "-c", trimmed)
}

// splitYAMLSimple parses "key: value" / "key:" lines without pulling in a YAML
// dependency for the string keys commands use.
func splitYAMLSimple(line string) (string, string, bool) {
	idx := strings.Index(line, ":")
	if idx <= 0 {
		return "", "", false
	}
	key := strings.ToLower(strings.TrimSpace(line[:idx]))
	val := strings.TrimSpace(line[idx+1:])
	val = strings.Trim(val, `"'`)
	if !isSimpleKey(key) {
		return "", "", false
	}
	return key, val, true
}

func isSimpleKey(key string) bool {
	for _, r := range key {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' && r != '_' {
			return false
		}
	}
	return key != ""
}
