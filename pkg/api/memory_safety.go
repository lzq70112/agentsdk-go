package api

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// memoryWriteGuard 在 PreToolUse 内部拦截对记忆目录的写操作（SafetyCheck 之后、
// 用户 hook 之前）：auto 记忆目录需通过 secret 扫描后放行（免审批）；extra 只读
// 来源一律拒绝；其余路径行为完全不变。
type memoryWriteGuard struct {
	autoDir     string
	extraDirs   []string
	sandboxRoot string // 相对 file_path 的解析基准（与工具侧 fileSandbox.root 同源）
	// strict 抽取子代理专用模式（spec §7.1 工具校验）：write/edit 只允许落
	// autoDir 内的主题 .md——拒 MEMORY.md、拒目录外、拒非 .md。
	strict bool
	// originSessionID 是溯源补写键 origin_session_id 的取值：strict 守卫（抽
	// 取/整理子代理）构造时固定父会话 ID；空 = 主对话守卫，preToolUse 时从
	// ctx 动态解析当前会话 ID。
	originSessionID string
	// noOriginStamp 禁用溯源补写：桶级整理子代理（dream）重写的文件可能来
	// 自桶内任意会话，触发会话 ID 不等于原主——无键文件宁缺勿错，不补触发
	// 者的 ID（已有键由 dream 提示词指引模型保留）。
	noOriginStamp bool
}

// memorySecretPatterns 检出即 deny；错误信息只报规则名，绝不回显密钥明文。
var memorySecretPatterns = []struct {
	name string
	re   *regexp.Regexp
}{
	{"aws_access_key_id", regexp.MustCompile(`AKIA[0-9A-Z]{16}`)},
	{"openai_api_key", regexp.MustCompile(`sk-[A-Za-z0-9_-]{20,}`)},
	{"github_token", regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{30,}`)},
	{"slack_token", regexp.MustCompile(`xox[baprs]-[A-Za-z0-9-]{10,}`)},
	{"private_key_block", regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)},
	{"credential_assignment", regexp.MustCompile(`(?i)\b(api[_-]?key|secret|token|password)\b\s*[:=]\s*["']?[A-Za-z0-9+/=_-]{32,}`)},
}

// preToolUse 对 write/edit 且目标落在记忆目录内的调用做放行/拒绝判定；
// 其余情况返回 nil（行为不变）。
func (g *memoryWriteGuard) preToolUse(ctx context.Context, toolName string, params map[string]any) error {
	if g == nil {
		return nil
	}
	switch canonicalToolName(toolName) {
	case "write", "edit":
	default:
		return nil
	}
	target, err := g.resolveTarget(params)
	if err != nil {
		return nil // 解析不了目标（缺参数等）：交由工具自身的参数校验报错
	}
	for _, dir := range g.extraDirs {
		if withinDir(dir, target) {
			return fmt.Errorf("%w: memory source directory is read-only (user-authored extra source): %s",
				ErrToolUseDenied, filepath.ToSlash(target))
		}
	}
	if !withinDir(g.autoDir, target) {
		if g.strict {
			return fmt.Errorf("%w: extraction subagent may only write topic .md files inside the memory directory: %s",
				ErrToolUseDenied, filepath.ToSlash(target))
		}
		return nil
	}
	if g.strict {
		if strings.EqualFold(filepath.Base(target), "memory.md") {
			return fmt.Errorf("%w: MEMORY.md is the index file and must not be modified by extraction: %s",
				ErrToolUseDenied, filepath.ToSlash(target))
		}
		if !strings.EqualFold(filepath.Ext(target), ".md") {
			return fmt.Errorf("%w: extraction subagent may only write topic .md files: %s",
				ErrToolUseDenied, filepath.ToSlash(target))
		}
	}
	if err := g.scanSecrets(toolName, params); err != nil {
		return err
	}
	g.stampOriginSessionID(ctx, toolName, params, target)
	return nil
}

// stampOriginSessionID 在记忆写入放行后向 write 的 .md 内容补写
// origin_session_id（frontmatter 行，对齐 ZCode「运行时补写、不由模型生成」）：
// edit 无法整文重写不做、非 .md 不做、会话 ID 解析不到或键已存在则不动。
// params 与 PreToolUse 返回值同源，直接改即随放行替换工具实参。
func (g *memoryWriteGuard) stampOriginSessionID(ctx context.Context, toolName string, params map[string]any, target string) {
	if g.noOriginStamp {
		return
	}
	if canonicalToolName(toolName) != "write" || !strings.EqualFold(filepath.Ext(target), ".md") {
		return
	}
	sessionID := strings.TrimSpace(g.originSessionID)
	if sessionID == "" && ctx != nil {
		if id, ok := ToolSessionIDFromContext(ctx); ok {
			sessionID = strings.TrimSpace(id)
		}
	}
	if sessionID == "" {
		return
	}
	content, _ := params["content"].(string)
	stamped, changed := stampMemoryOriginSessionID(content, sessionID)
	if changed {
		params["content"] = stamped
	}
}

// stampMemoryOriginSessionID 向记忆 .md 内容的 frontmatter 补写
// origin_session_id 行（纯文本处理，SDK 无 YAML 依赖）：键已存在原样返回；
// 首行 --- 起始的 frontmatter 在其闭合 --- 前插入；无 frontmatter 或畸形（无
// 闭合 ---）不动。CRLF 文件的插入行以 LF 收尾，YAML 解析按空白容忍。
func stampMemoryOriginSessionID(content, sessionID string) (string, bool) {
	nl := strings.IndexByte(content, '\n')
	if nl < 0 || strings.TrimRight(content[:nl], "\r") != "---" {
		return content, false
	}
	lines := strings.Split(content[nl+1:], "\n")
	closeIdx := -1
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "---" || trimmed == "..." {
			closeIdx = i
			break
		}
		if key, _, ok := strings.Cut(trimmed, ":"); ok && strings.EqualFold(strings.TrimSpace(key), "origin_session_id") {
			return content, false
		}
	}
	if closeIdx < 0 {
		return content, false
	}
	out := make([]string, 0, len(lines)+1)
	out = append(out, lines[:closeIdx]...)
	out = append(out, "origin_session_id: "+sessionID)
	out = append(out, lines[closeIdx:]...)
	return content[:nl+1] + strings.Join(out, "\n"), true
}

// resolveTarget 解析 write/edit 的 file_path：与工具侧一致——绝对路径直接
// Clean，相对路径相对沙箱根。
func (g *memoryWriteGuard) resolveTarget(params map[string]any) (string, error) {
	raw, ok := params["file_path"]
	if !ok {
		return "", fmt.Errorf("file_path is required")
	}
	s, ok := raw.(string)
	if !ok {
		return "", fmt.Errorf("file_path must be a string")
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return "", fmt.Errorf("file_path cannot be empty")
	}
	if !filepath.IsAbs(s) {
		root := g.sandboxRoot
		if strings.TrimSpace(root) == "" {
			root = "."
		}
		s = filepath.Join(root, s)
	}
	return filepath.Clean(s), nil
}

func (g *memoryWriteGuard) scanSecrets(toolName string, params map[string]any) error {
	var contents []string
	switch canonicalToolName(toolName) {
	case "write":
		contents = append(contents, paramString(params, "content"))
	case "edit":
		contents = append(contents, paramString(params, "new_string"))
	}
	for _, content := range contents {
		if content == "" {
			continue
		}
		for _, p := range memorySecretPatterns {
			if p.re.MatchString(content) {
				return fmt.Errorf("%w: potential secret detected in memory write (rule: %s); remove the secret before saving to memory",
					ErrToolUseDenied, p.name)
			}
		}
	}
	return nil
}

func paramString(params map[string]any, key string) string {
	if params == nil {
		return ""
	}
	if s, ok := params[key].(string); ok {
		return s
	}
	return ""
}

// withinDir 判断 path 是否落在 root 内（与 pkg/sandbox 的 within 同构：
// Clean + 分隔符后缀前缀匹配）。
func withinDir(root, path string) bool {
	if strings.TrimSpace(root) == "" {
		return false
	}
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if path == root {
		return true
	}
	sep := string(filepath.Separator)
	if !strings.HasSuffix(root, sep) {
		root += sep
	}
	return strings.HasPrefix(path+sep, root)
}
