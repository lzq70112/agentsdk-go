package config

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// CLAUDE.md 家族加载（票 08，对齐官方 memory 语义）：
// managed（/etc/claude-code/CLAUDE.md，仅非 Windows）→ 用户级 ~/.claude/CLAUDE.md
// → 父目录逐级向上（最远祖先先拼）→ 项目根 CLAUDE.md / .claude/CLAUDE.md →
// CLAUDE.local.md。@import 复用既有 @include 展开器（环检测 + 深度/字节上限）。
// 参照 claude-code-go internal/memdir scope/discover 结构按本项目 loader 重写，
// 未拷码。
const (
	claudeMDFileName     = "CLAUDE.md"
	claudeLocalMDFile    = "CLAUDE.local.md"
	claudeManagedMDPath  = "/etc/claude-code/CLAUDE.md"
	claudeFamilyMaxTotal = includedMDMaxTotal
)

// ClaudeMDScope 标记家族文件所属层级（供拼接 header 与测试断言）。
type ClaudeMDScope string

const (
	ClaudeScopeManaged ClaudeMDScope = "managed"
	ClaudeScopeUser    ClaudeMDScope = "user"
	ClaudeScopeProject ClaudeMDScope = "project"
	ClaudeScopeLocal   ClaudeMDScope = "local"
)

// ClaudeMDFile 是家族中发现的一个文件。
type ClaudeMDFile struct {
	Path  string
	Scope ClaudeMDScope
}

// DiscoverClaudeMdFamily 从 startDir 向上收集家族文件，顺序即拼接顺序：
// managed → 用户级 → 祖先链（远→近）→ 项目根 CLAUDE.md/.claude/CLAUDE.md →
// local。缺失层静默跳过。root 与 stop 语义分离（票 08 缺陷修复）：
//   - root：.claude/CLAUDE.md 与 CLAUDE.local.md 的落点目录（官方语义为项目根）；
//     空时取祖先链尾。
//   - stop：祖先链向上发现的停止点（如项目根的上一级）；空时一路走到文件系统根。
//
// stop 不影响落点：root 在 stop 之外（更深处）也照常落位。
func DiscoverClaudeMdFamily(startDir, root, stop string) []ClaudeMDFile {
	dirs := ancestorDirs(startDir, stop)
	var files []ClaudeMDFile

	if runtime.GOOS != "windows" {
		if isRegularFile(claudeManagedMDPath) {
			files = append(files, ClaudeMDFile{Path: claudeManagedMDPath, Scope: ClaudeScopeManaged})
		}
	}

	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		p := filepath.Join(home, ".claude", claudeMDFileName)
		if isRegularFile(p) {
			files = append(files, ClaudeMDFile{Path: p, Scope: ClaudeScopeUser})
		}
	}

	for _, d := range dirs {
		p := filepath.Join(d, claudeMDFileName)
		if isRegularFile(p) {
			files = append(files, ClaudeMDFile{Path: p, Scope: ClaudeScopeProject})
		}
	}

	// 官方语义：祖先链上的目录只拼其 CLAUDE.md；.claude/CLAUDE.md 与
	// CLAUDE.local.md 仅在项目根（root 参数）落位。stop 只限定祖先链，
	// 不改变落点——Runtime 传 stop=父目录、root=项目根，两层不被带偏。
	rootDir := ""
	if r := strings.TrimSpace(root); r != "" {
		if abs, err := filepathAbs(r); err == nil {
			rootDir = filepath.Clean(abs)
		} else {
			rootDir = filepath.Clean(r)
		}
	} else if len(dirs) > 0 {
		rootDir = dirs[len(dirs)-1]
	}
	if rootDir != "" {
		dotClaude := filepath.Join(rootDir, ".claude", claudeMDFileName)
		if isRegularFile(dotClaude) {
			files = append(files, ClaudeMDFile{Path: dotClaude, Scope: ClaudeScopeProject})
		}
		local := filepath.Join(rootDir, claudeLocalMDFile)
		if isRegularFile(local) {
			files = append(files, ClaudeMDFile{Path: local, Scope: ClaudeScopeLocal})
		}
	}
	return files
}

// LoadClaudeMdFamily 发现并拼接 CLAUDE.md 家族为单一提示文本：每文件展开
// @import（复用 @include 机制），带 "Contents of <path>:" header；家族任一
// 文件解析失败整体报错（与 AGENTS.md 的失败语义一致），无文件返回 ("", nil)。
func LoadClaudeMdFamily(startDir string) (string, error) {
	return LoadClaudeMdFamilyRooted(startDir, "", "")
}

// LoadClaudeMdFamilyRooted 同 LoadClaudeMdFamily：root 指定 .claude/local 层
// 落点目录（项目根），stop 限定祖先链向上发现的上界（通常为项目根的上一级）。
func LoadClaudeMdFamilyRooted(startDir, root, stop string) (string, error) {
	files := DiscoverClaudeMdFamily(startDir, root, stop)
	if len(files) == 0 {
		return "", nil
	}
	var b strings.Builder
	total := int64(0)
	for _, f := range files {
		content, err := loadClaudeFamilyFile(f.Path)
		if err != nil {
			return "", err
		}
		if content == "" {
			continue
		}
		total += int64(len(content))
		if total > claudeFamilyMaxTotal {
			return "", fmt.Errorf("claude.md family: total content exceeds %d bytes limit", claudeFamilyMaxTotal)
		}
		b.WriteString("Contents of ")
		b.WriteString(filepath.ToSlash(f.Path))
		b.WriteString(" (")
		b.WriteString(string(f.Scope))
		b.WriteString("):\n")
		b.WriteString(content)
		b.WriteString("\n\n")
	}
	return strings.TrimSpace(b.String()), nil
}

// LoadClaudeMdFile 加载单个 CLAUDE.md 文件（@import 已展开）：子目录懒加载
// 用——只取该文件自身内容，不沿祖先链拼接（祖先层已由启动期家族注入，重复
// 拼接会造成重复注入）。
func LoadClaudeMdFile(path string) (string, error) {
	return loadClaudeFamilyFile(path)
}

// loadClaudeFamilyFile 以该文件自身所在目录为项目根复用 @include 展开器：
// @import 相对路径相对引用文件所在目录解析（官方语义），visited 集合天然
// 提供环检测。载入的文件本身不在项目根下时（用户级/managed），include 逃逸
// 校验以文件所在目录为界——include 目标仍受深度与字节上限约束。
func loadClaudeFamilyFile(path string) (string, error) {
	dir := filepath.Dir(path)
	loader := includedMDLoader{
		root:      dir,
		fs:        nil,
		visited:   map[string]struct{}{},
		isWindows: runtime.GOOS == "windows",
		label:     "claude.md",
	}
	// 顶层文件缺失时 loadIncludedMD 对 depth==0 的 ErrNotExist 返回 ("", nil)，
	// 即"该层无文件"；环检测/深度/字节上限均由其 visited 集合与既有上限提供。
	content, err := loader.load(path, 0)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(content), nil
}

// ancestorDirs 返回 startDir → root（含）的目录链，远者优先；root 为空时
// 一路到文件系统根。
func ancestorDirs(startDir, root string) []string {
	start := strings.TrimSpace(startDir)
	if start == "" {
		start = "."
	}
	absStart, err := filepathAbs(start)
	if err != nil {
		absStart = filepath.Clean(start)
	}
	var stop string
	if r := strings.TrimSpace(root); r != "" {
		if abs, err := filepath.Abs(r); err == nil {
			stop = filepath.Clean(abs)
		} else {
			stop = filepath.Clean(r)
		}
	}

	var dirs []string
	seen := map[string]struct{}{}
	// 官方语义父目录拼接：startDir 的祖先先拼、startDir 自身最后拼（近者
	// 优先）。祖先链生成后统一反转：cur 从 startDir 起收集，逆序输出即远→近。
	var chain []string
	cur := absStart
	for {
		if _, ok := seen[cur]; !ok {
			seen[cur] = struct{}{}
			chain = append(chain, cur)
		}
		if stop != "" && sameDir(cur, stop) {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	// root 不在 start 的祖先链上（如 root 是 start 的子目录）时忽略 root 上界，
	// 仍走全链——由调用方保证 root 是 start 的祖先。逆序输出：远祖先在前。
	for i := len(chain) - 1; i >= 0; i-- {
		dirs = append(dirs, chain[i])
	}
	return dirs
}

func sameDir(a, b string) bool {
	return filepath.Clean(a) == filepath.Clean(b)
}

func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	return info.Mode().IsRegular()
}
