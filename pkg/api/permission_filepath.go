package api

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
)

// 票 03（对齐官方 permissions.md）：`Read(path)`/`Edit(path)` 等 file-path
// selector 规则按路径模式匹配文件工具调用；`!` 前缀否定（gitignore 式挖除）、
// `~` 家目录展开、`**` 递归 glob（doublestar，与 Glob 工具同一实现）。

// filePathTools 是支持路径模式规则的文件工具（canonical 小写）。read/write/
// edit 主参数 file_path；notebookedit 参数 notebook_path；glob/grep 参数 path
// 为目标目录。
var filePathTools = map[string]string{
	"read":         "file_path",
	"write":        "file_path",
	"edit":         "file_path",
	"notebookedit": "notebook_path",
	"glob":         "path",
	"grep":         "path",
	"view_image":   "file_path",
}

// isFilePathTool 报告工具是否支持 file-path selector 规则。
func isFilePathTool(canon string) bool {
	_, ok := filePathTools[canon]
	return ok
}

// expandHomePath 展开 pattern 前导 `~`：HOME 优先、os.UserHomeDir 兜底（与
// memory_store.go memoryHomeDir 同口径，保证测试的 HOME 隔离在 Windows 生效）。
func expandHomePath(pattern string) (string, bool) {
	if pattern != "~" && !strings.HasPrefix(pattern, "~/") && !strings.HasPrefix(pattern, `~\`) {
		return pattern, true
	}
	home := strings.TrimSpace(os.Getenv("HOME"))
	if home == "" {
		if h, err := os.UserHomeDir(); err == nil {
			home = strings.TrimSpace(h)
		}
	}
	if home == "" {
		return "", false
	}
	return filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(pattern, "~"), "~/")), true
}

// parseFilePathPattern 解析 `Tool(target)` 的路径 target：`!` 前缀 = 否定
// 规则。返回模式（已展开 ~）与是否否定。空 target / 展开失败 / 绝对化失败
// 返回 false（由调用方归 unenforceable 告警）。
func parseFilePathPattern(target string) (pattern string, negate bool, ok bool) {
	target = strings.TrimSpace(target)
	if strings.HasPrefix(target, "!") {
		negate = true
		target = strings.TrimSpace(target[1:])
	}
	if target == "" {
		return "", false, false
	}
	expanded, ok := expandHomePath(target)
	if !ok {
		return "", false, false
	}
	return expanded, negate, true
}

// matchFilePathPattern 判断路径是否命中单条模式（相对模式锚定 workdir）。
// 无分隔符的模式（如 ".env"）按 gitignore 语义匹配任意层级的文件名；
// 目录形态模式（"src/**"）同时命中目录本身与目录内任意文件。
func matchFilePathPattern(workdir, pattern, path string) bool {
	// 无分隔符的模式（如 ".env"）按 gitignore 语义匹配任意层级的文件名：
	// 该判定必须基于原始模式（join workdir 后绝对路径必含 /，判定会失效）。
	basenameOnly := !filepath.IsAbs(pattern) && !strings.ContainsAny(pattern, `/\`)
	if !filepath.IsAbs(pattern) {
		if workdir == "" {
			return false
		}
		pattern = filepath.Join(workdir, pattern)
	}
	pattern = filepath.ToSlash(filepath.Clean(pattern))
	path = filepath.ToSlash(filepath.Clean(path))
	candidates := []string{pattern}
	if basenameOnly {
		// join workdir 后绝对模式与深层路径不在同一层级，用 basename 匹配
		// 任意层级（gitignore 语义：".env" 命中任意目录下的 .env）。
		candidates = append(candidates, "**/"+filepath.Base(pattern))
	} else if suffix, ok := strings.CutSuffix(pattern, "/**"); ok {
		candidates = append(candidates, suffix, suffix+"/**")
	}
	for _, candidate := range candidates {
		if ok, err := doublestar.Match(candidate, path); err == nil && ok {
			return true
		}
	}
	return false
}

// filePathMatchesRules 汇总评估一组路径模式：先按顺序聚合（后面的否定挖除
// 前面的命中，gitignore 语义），最终命中返回 true。任意正模式与否定模式
// 都无法解析时跳过该条（编译期已告警，此处信任编译结果）。
func filePathMatchesRules(workdir string, patterns []filePathPattern, path string) bool {
	positive := false
	for _, p := range patterns {
		hit := matchFilePathPattern(workdir, p.pattern, path)
		if p.negate && hit {
			positive = false
		} else if hit {
			positive = true
		}
	}
	return positive
}

// filePathPattern 是一条已解析的路径模式（编译产物）。
type filePathPattern struct {
	pattern string
	negate  bool
}

// fileToolCallPath 提取文件工具调用的目标路径参数（取不到返回空串，按不匹配
// 处理——与 bash selector 取不到 command 同口径）。
func fileToolCallPath(canon string, params map[string]any) string {
	key, ok := filePathTools[canon]
	if !ok {
		return ""
	}
	raw, _ := params[key].(string)
	return strings.TrimSpace(raw)
}
