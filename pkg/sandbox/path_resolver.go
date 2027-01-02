package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const defaultMaxDepth = 128

// PathResolver rejects parent traversal and symlinks along the path.
type PathResolver struct {
	maxDepth int
}

// NewPathResolver creates a resolver that forbids excessive nesting and symlinks.
func NewPathResolver() *PathResolver {
	return &PathResolver{maxDepth: defaultMaxDepth}
}

// Resolve canonicalises a path and rejects symlinks along the way.
//
// Deprecated（票 32 / GAP #86）：字符串级校验天然是「校验→使用」两段式
// TOCTOU——Resolve 返回后、调用方以路径打开前，路径任一段可被替换为
// symlink/junction，本函数无法关闭该窗口（窗口不随实现收窄，属接口形态
// 固有缺陷）。主要消费面已迁移到句柄化的 OpenValidated/OpenResolve（fs_policy.go，
// 「校验对象=使用对象」同一句柄）；新代码禁止调用本函数，既有调用方应
// 逐步迁移。保留仅为兼容第三方实现与 FileSystemAllowList.Validate 兼容面。
func (r *PathResolver) Resolve(path string) (string, error) {
	cleanInput := strings.TrimSpace(path)
	if cleanInput == "" {
		return "", fmt.Errorf("sandbox: empty path")
	}
	// Keep separator-only input as root for compatibility across platforms/tests.
	if cleanInput == string(filepath.Separator) {
		return cleanInput, nil
	}

	abs, err := filepath.Abs(cleanInput)
	if err != nil {
		return "", fmt.Errorf("sandbox: abs path failed: %w", err)
	}
	clean := filepath.Clean(abs)
	if clean == string(filepath.Separator) {
		return clean, nil
	}

	current, parts := splitPathForWalk(clean)

	depth := 0
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			return "", fmt.Errorf("sandbox: parent traversal detected in %q", path)
		}
		depth++
		if r.maxDepth > 0 && depth > r.maxDepth {
			return "", fmt.Errorf("sandbox: path exceeds max depth %d", r.maxDepth)
		}

		current = filepath.Join(current, part)

		if err := ensureNoSymlink(current); err != nil {
			return "", err
		}
	}

	if current == "" {
		current = clean
	}
	return current, nil
}

// OpenResolve 在逐段下钻的同时原子打开：任一段是 symlink/reparse point 或
// 缺失即拒绝（错误同 Resolve 分类）；成功时返回绑定真实 inode 的句柄
// （票 02-a）。".."/空段先拒；非绝对路径先转绝对。
func (r *PathResolver) OpenResolve(path string, dir bool) (*os.File, error) {
	cleanInput := strings.TrimSpace(path)
	if cleanInput == "" {
		return nil, fmt.Errorf("sandbox: empty path")
	}
	abs, err := filepath.Abs(cleanInput)
	if err != nil {
		return nil, fmt.Errorf("sandbox: abs path failed: %w", err)
	}
	clean := filepath.Clean(abs)

	depth := 0
	_, parts := splitPathForWalk(clean)
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			return nil, fmt.Errorf("sandbox: parent traversal detected in %q", path)
		}
		depth++
		if r.maxDepth > 0 && depth > r.maxDepth {
			return nil, fmt.Errorf("sandbox: path exceeds max depth %d", r.maxDepth)
		}
	}
	return openResolved(clean, dir)
}

// OpenResolveCreate 在逐段下钻后以写访问打开/排他创建最终组件（票 02-b，
// 设计 §2.2.4/§2.3.3）。深度上限与 ".." 拒绝同 OpenResolve；create=true 时
// 目标必须不存在（O_EXCL/CREATE_NEW），已存在报 ErrPathDenied（EEXIST 包装）。
func (r *PathResolver) OpenResolveCreate(path string, create bool) (*os.File, error) {
	cleanInput := strings.TrimSpace(path)
	if cleanInput == "" {
		return nil, fmt.Errorf("sandbox: empty path")
	}
	abs, err := filepath.Abs(cleanInput)
	if err != nil {
		return nil, fmt.Errorf("sandbox: abs path failed: %w", err)
	}
	clean := filepath.Clean(abs)

	depth := 0
	_, parts := splitPathForWalk(clean)
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			return nil, fmt.Errorf("sandbox: parent traversal detected in %q", path)
		}
		depth++
		if r.maxDepth > 0 && depth > r.maxDepth {
			return nil, fmt.Errorf("sandbox: path exceeds max depth %d", r.maxDepth)
		}
	}
	return openResolvedCreate(clean, create)
}

// testAfterValidateHook 是设计 §5.2 的竞态测试注入点（仅测试构建内赋值，
// 生产代码恒 nil、零开销）：快筛成功后、真实打开前调用。票 02-b 落地，供
// 工具消费面与票 14 竞态用例复用。
var testAfterValidateHook func(path string)

func runAfterValidateHook(path string) {
	if testAfterValidateHook != nil {
		testAfterValidateHook(path)
	}
}

func ensureNoSymlink(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			// 票 32 / GAP #86：不存在段放行保留（缺失由后续段或最终使用报错），
			// 但本函数与调用方「以路径二次打开」之间仍是两段式 TOCTOU——见
			// Resolve 的 Deprecated 说明，句柄化路径不走这里。
			return nil
		}
		return fmt.Errorf("sandbox: lstat failed for %s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("sandbox: symlink rejected %s: %w", path, ErrSymlinkDetected)
	}
	return openNoFollow(path)
}

func splitPathForWalk(clean string) (string, []string) {
	sep := string(filepath.Separator)
	if !filepath.IsAbs(clean) {
		return "", strings.Split(clean, sep)
	}

	volume := filepath.VolumeName(clean)
	remainder := clean
	current := sep

	if volume != "" {
		remainder = strings.TrimPrefix(remainder, volume)
		current = volume + sep
	}
	remainder = strings.TrimPrefix(remainder, sep)
	if remainder == "" {
		return current, nil
	}
	return current, strings.Split(remainder, sep)
}
