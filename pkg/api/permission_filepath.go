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
// edit 主参数 file_path；notebookedit 参数 notebook_path；glob/grep/view_image
// 参数 path（view_image schema 键为 "path"——票 04 #1，此前误写 file_path
// 导致规则永不命中）。
var filePathTools = map[string]string{
	"read":         "file_path",
	"write":        "file_path",
	"edit":         "file_path",
	"notebookedit": "notebook_path",
	"glob":         "path",
	"grep":         "path",
	"view_image":   "path",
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
// 票 14 / GB-302：折出锚定根的 `..` 模式拒绝——相对模式 join workdir 后
// Clean 折掉 `..` 会把匹配面抬到锚点之外（"../.env" 匹配 workdir 外路径），
// 配置面可写 out-of-root 匹配。绝对模式只拒绝逃出文件系统根的 `..`
// （Clean 后 ".." 前缀即畸形），锚点相对性由调用方 workdir 语义决定。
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
	if escapesPatternRoot(expanded) {
		return "", false, false
	}
	return expanded, negate, true
}

// escapesPatternRoot 报告模式是否含折出锚定根的 `..`：相对模式（无卷符且
// 非绝对）原始段里出现 `..` 即可能把匹配面抬出 workdir 锚点（"../.env"
// join workdir 后命中锚点外）；绝对模式原始段里出现 `..` 是越根引用（Windows
// Clean 会把根外 `..` 静默折掉，必须在 Clean 前的原始段判定），同为畸形。
// 折回锚点内的相对形态（"src/../.env"）Clean 后 `..` 消失、语义等价单段，
// 不受影响。glob 通配段（**、*）不参与判定——`..` 与通配混写的形态按字面段
// 逐段检查。
func escapesPatternRoot(pattern string) bool {
	if strings.HasPrefix(pattern, `~`) {
		return false // 已由 expandHomePath 展开为家目录绝对路径
	}
	vol := filepath.VolumeName(pattern)
	rest := strings.TrimPrefix(pattern, vol)
	isRel := vol == "" && !strings.HasPrefix(rest, `/`) && !strings.HasPrefix(rest, `\`)
	if isRel {
		// 相对模式：Clean 折回锚点内的 `..`（"src/../.env"）不逃逸——按 Clean
		// 后语义判；Clean 后仍出现的 `..` 段即折出锚点，拒绝。
		clean := filepath.Clean(pattern)
		for _, seg := range strings.FieldsFunc(clean, func(r rune) bool { return r == '/' || r == '\\' }) {
			if seg == ".." {
				return true
			}
		}
		return false
	}
	// 绝对模式：原始段（Clean 前）出现 `..` 即越根引用，一律按畸形拒绝
	//（宁严勿松；Windows Clean 会静默折掉根外 `..`，丢失逃逸信号）。
	for _, seg := range strings.FieldsFunc(rest, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return true
		}
	}
	return false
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
