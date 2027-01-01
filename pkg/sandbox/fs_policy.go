package sandbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// FileSystemAllowList enforces path boundaries using PathResolver to block traversal and symlinks.
type FileSystemAllowList struct {
	mu       sync.RWMutex
	allow    []string
	resolver *PathResolver
}

// NewFileSystemAllowList initialises a policy rooted at root with optional extra allowed prefixes.
func NewFileSystemAllowList(root string, allow ...string) *FileSystemAllowList {
	resolver := NewPathResolver()
	p := &FileSystemAllowList{
		resolver: resolver,
	}
	p.Allow(root)
	for _, path := range allow {
		p.Allow(path)
	}
	return p
}

// Allow registers an additional allowed absolute path prefix.
func (p *FileSystemAllowList) Allow(path string) {
	if p == nil {
		return
	}
	clean := normalize(path)
	if clean == "" {
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	for _, existing := range p.allow {
		if existing == clean {
			return
		}
	}
	p.allow = append(p.allow, clean)
}

// Roots returns a copy of the allowlist.
func (p *FileSystemAllowList) Roots() []string {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]string, len(p.allow))
	copy(out, p.allow)
	return out
}

// Validate ensures the provided path resolves inside the allowlist without crossing symlinks.
func (p *FileSystemAllowList) Validate(path string) error {
	if p == nil {
		return fmt.Errorf("%w: policy not initialised", ErrPathDenied)
	}
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return fmt.Errorf("%w: empty path", ErrPathDenied)
	}
	resolver := p.resolver
	if resolver == nil {
		resolver = NewPathResolver()
	}

	resolved, err := resolver.Resolve(trimmed)
	if err != nil {
		return classifyResolverError(err)
	}

	clean := normalize(resolved)
	p.mu.RLock()
	roots := append([]string(nil), p.allow...)
	p.mu.RUnlock()
	for _, root := range roots {
		if within(clean, root) {
			return nil
		}
	}
	return fmt.Errorf("%w: %s", ErrPathDenied, clean)
}

// OpenValidated 在一次系统调用序列内完成「校验 + 打开」，返回的 *os.File
// 已绑定真实 inode，调用方必须通过该句柄读写，不得再用路径二次打开
// （票 02-a / GB-102 阶段 2 第一步）。dir=true 时返回目录句柄。
// 先走 normalize/allowlist 快筛（拒绝 ".." 与 allowlist 外前缀），再委托
// resolver 的逐段下钻（openat/O_NOFOLLOW 或 CreateFile/reparse 拒绝）。
func (p *FileSystemAllowList) OpenValidated(path string, dir bool) (*os.File, error) {
	if p == nil {
		return nil, fmt.Errorf("%w: policy not initialised", ErrPathDenied)
	}
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: empty path", ErrPathDenied)
	}
	resolver := p.resolver
	if resolver == nil {
		resolver = NewPathResolver()
	}

	// 快筛 1：allowlist 前缀必须命中（复用 Allow 逃生门语义——用户注册的
	// 真实目标路径前缀内才继续下钻）。
	clean := normalize(trimmed)
	p.mu.RLock()
	roots := append([]string(nil), p.allow...)
	p.mu.RUnlock()
	prefixOK := false
	for _, root := range roots {
		if within(clean, root) {
			prefixOK = true
			break
		}
	}
	if !prefixOK {
		return nil, fmt.Errorf("%w: %s", ErrPathDenied, clean)
	}

	// 快筛 2 + 最终防线：resolver 逐段下钻并原子打开。
	f, err := resolver.OpenResolve(trimmed, dir)
	if err != nil {
		return nil, classifyResolverError(err)
	}
	return f, nil
}

// classifyResolverError 把 resolver/平台实现的错误统一分类到 sentinel 链：
// ErrSymlinkDetected / ErrPathDenied（票 02-b 低危残留 2：取代字符串匹配，
// 平台实现的错误已自带 sentinel 包装，errors.Is 直接判定）。
func classifyResolverError(err error) error {
	if errors.Is(err, ErrSymlinkDetected) {
		return err
	}
	if errors.Is(err, ErrPathDenied) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrPathDenied, err)
}



func normalize(path string) string {
	if strings.TrimSpace(path) == "" {
		return ""
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	return filepath.Clean(abs)
}

func within(path, root string) bool {
	if root == "" {
		return false
	}
	path = filepath.Clean(path)
	root = filepath.Clean(root)
	if path == root {
		return true
	}
	sep := string(filepath.Separator)
	if !strings.HasSuffix(root, sep) {
		root += sep
	}
	return strings.HasPrefix(path+sep, root)
}
