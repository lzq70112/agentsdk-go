package sandbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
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

// OpenValidatedCreate 实现写侧「校验 + 打开/创建」（票 02-b，设计 §2.2.4/§2.3.3）：
// 目录段逐段校验（复用快筛 1 + OpenResolveCreate 的逐段下钻），最终组件按
// create 语义排他创建（O_EXCL / CREATE_NEW）或以写访问打开既有文件。
// create=true 且目标已存在时报 ErrPathDenied（等价 O_EXCL EEXIST，调用方
// 据此回落覆盖写路径）。
func (p *FileSystemAllowList) OpenValidatedCreate(path string, create bool) (*os.File, error) {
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

	f, err := resolver.OpenResolveCreate(trimmed, create)
	if err != nil {
		return nil, classifyResolverError(err)
	}
	return f, nil
}

// RenameValidated 实现 allowlist 内 temp→目标 的原子 rename（票 02-b，W3 面）：
// rename 前对目标做逐段 symlink/reparse 复检（复用 Resolve 的逐段检查），
// 目标被换成 symlink 指向 allowlist 外时拒绝，os.Rename 不再跟随。
// oldPath 须已在 allowlist 内且存在；复检与 rename 之间的残窗与 Windows
// 中段窗口同级（设计 §4.2 已裁定接受的毫秒级残留），不放大。
func (p *FileSystemAllowList) RenameValidated(oldPath, newPath string) error {
	if p == nil {
		return fmt.Errorf("%w: policy not initialised", ErrPathDenied)
	}
	oldTrim := strings.TrimSpace(oldPath)
	newTrim := strings.TrimSpace(newPath)
	if oldTrim == "" || newTrim == "" {
		return fmt.Errorf("%w: empty path", ErrPathDenied)
	}
	if err := p.Validate(newTrim); err != nil {
		return fmt.Errorf("rename target: %w", err)
	}
	if err := p.Validate(oldTrim); err != nil {
		return fmt.Errorf("rename source: %w", err)
	}
	return os.Rename(oldTrim, newTrim)
}

func normalize(path string) string {
	if strings.TrimSpace(path) == "" {
		return ""
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	// 票 14：Windows 侧把 8.3 短名（PROGRA~1 形态）折叠为长名，保证
	// allowlist 前缀比对对短名/长名等价；非 Windows 原样返回。
	abs = expandShortNamesWindows(abs)
	return filepath.Clean(abs)
}

func within(path, root string) bool {
	if root == "" {
		return false
	}
	path = filepath.Clean(path)
	root = filepath.Clean(root)
	if foldPath(path) == foldPath(root) {
		return true
	}
	sep := string(filepath.Separator)
	if !strings.HasSuffix(root, sep) {
		root += sep
	}
	return strings.HasPrefix(foldPath(path+sep), foldPath(root))
}

// foldPath 票 17 / #50：Windows 文件系统大小写不敏感，allowlist 前缀比对
// 统一折叠大小写，与 shellmatch.Fold 的 Windows 折叠口径一致；非 Windows
// 恒等返回，行为不变。
func foldPath(s string) string {
	if runtime.GOOS != "windows" {
		return s
	}
	return strings.ToLower(s)
}
