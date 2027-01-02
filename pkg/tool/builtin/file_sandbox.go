package toolbuiltin

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/lzq70112/agentsdk-go/pkg/media"
	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
)

const defaultMaxFileBytes = 1 << 20 // 1 MiB

// fileSandbox enforces sandboxed filesystem operations shared by file tools.
type fileSandbox struct {
	policy   sandbox.FileSystemPolicy
	root     string
	maxBytes int64
	// writeExemptMaxBytes 票 23 #66：写路径豁免 maxBytes 上限（官方 Write 无
	// 1MiB 限；读路径上限不受影响）。仅 Write 工具置位。
	writeExemptMaxBytes bool
	// workdirOverride 是会话工作目录覆盖层（票 08，nil = 未接线）：
	// EnterWorktree 进树后相对路径基准切到树根（绝对路径不受影响）。
	workdirOverride *SessionWorkdirOverrides
}

func newFileSandbox(root string) *fileSandbox {
	resolved := resolveRoot(root)
	return newFileSandboxWithSandbox(resolved, sandbox.NewFileSystemAllowList(resolved))
}

func newFileSandboxWithSandbox(root string, policy sandbox.FileSystemPolicy) *fileSandbox {
	return &fileSandbox{
		policy:   policy,
		root:     resolveRoot(root),
		maxBytes: defaultMaxFileBytes,
	}
}

// newWriteFileSandbox 构造 Write 工具专用 fileSandbox（票 23 #66）：写路径
// 豁免 maxBytes 上限（官方 Write 无 1MiB 限；读路径上限保留）。
func newWriteFileSandbox(root string) *fileSandbox {
	base := newFileSandbox(root)
	base.writeExemptMaxBytes = true
	return base
}

// SandboxPolicy 返回内置 FS 策略（票 02：api 层把 additionalDirectories
// Allow 进同一策略面，与沙箱 Manager 同源；无策略返回 nil）。
func (f *fileSandbox) SandboxPolicy() sandbox.FileSystemPolicy {
	if f == nil {
		return nil
	}
	return f.policy
}

func (f *fileSandbox) resolvePath(ctx context.Context, raw interface{}) (string, error) {
	if f == nil {
		return "", errors.New("file sandbox is not initialised")
	}
	if raw == nil {
		return "", errors.New("path is required")
	}
	pathStr, err := coerceString(raw)
	if err != nil {
		return "", fmt.Errorf("path must be string: %w", err)
	}
	trimmed := strings.TrimSpace(pathStr)
	if trimmed == "" {
		return "", errors.New("path cannot be empty")
	}
	// Windows 下 / 开头的 POSIX 风格绝对路径无法定位（filepath.IsAbs 返回
	// false），会被误当相对路径拼进沙箱根（如 /tmp/x → <root>\tmp\x），静默
	// 在项目内创建目录污染工作区。显式拒绝并引导改用相对路径；// 开头的
	// UNC 路径与 Linux/macOS 的原生绝对路径不受影响。
	if runtime.GOOS == "windows" && strings.HasPrefix(trimmed, "/") && !strings.HasPrefix(trimmed, "//") {
		return "", fmt.Errorf(
			"POSIX-style absolute path %q cannot be resolved on Windows; use a path relative to the sandbox root (e.g. %q) or a Windows absolute path (C:\\...)",
			trimmed, strings.TrimPrefix(trimmed, "/"))
	}
	candidate := trimmed
	if !filepath.IsAbs(candidate) {
		// 票 08：会话进 worktree 后相对路径基准切到树根（ctx 无会话 ID 时
		// BaseDir 恒回落 f.root，旧行为不变）。
		candidate = filepath.Join(f.workdirOverride.BaseDir(ctx, f.root), candidate)
	}
	candidate = filepath.Clean(candidate)
	if f.policy != nil {
		if err := f.policy.Validate(candidate); err != nil {
			return "", err
		}
	}
	return candidate, nil
}

func (f *fileSandbox) readFile(path string) (string, error) {
	if f == nil {
		return "", errors.New("file sandbox is not initialised")
	}
	// 票 02-b：句柄化读取——策略支持 OpenValidatedPolicy 时走原子打开句柄
	//（Validate→Open 合一，W1/W2 窗口消除），io.ReadAll 读句柄；旧策略/测试
	// 桩回落路径级 os.ReadFile（行为不劣于现状，设计 §2.5）。
	if op, ok := f.policy.(sandbox.OpenValidatedPolicy); ok {
		return f.readFileHandle(op, path)
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("stat file: %w", err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("%s is a directory", path)
	}
	if f.maxBytes > 0 && info.Size() > f.maxBytes {
		return "", fmt.Errorf("file exceeds %d bytes limit", f.maxBytes)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read file: %w", err)
	}
	return f.postProcessRead(path, data)
}

// readFileHandle 经 OpenValidated 句柄读取（票 02-b）：size 上限用 f.Stat()，
// 目录拒绝、二进制/大小防呆口径与路径级读取一致。
func (f *fileSandbox) readFileHandle(op sandbox.OpenValidatedPolicy, path string) (string, error) {
	// 预检目录/大小（错误文案与旧路径级读取一致；Windows 无 BACKUP_SEMANTICS
	// 打不开目录句柄，句柄面错误会变成 Access denied——仅为文案保真，安全
	// 判定仍由 OpenValidated 原子打开承担）。
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		return "", fmt.Errorf("%s is a directory", path)
	}
	fh, err := op.OpenValidated(path, false)
	if err != nil {
		return "", err
	}
	defer fh.Close()
	info, err := fh.Stat()
	if err != nil {
		return "", fmt.Errorf("stat file: %w", err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("%s is a directory", path)
	}
	if f.maxBytes > 0 && info.Size() > f.maxBytes {
		return "", fmt.Errorf("file exceeds %d bytes limit", f.maxBytes)
	}
	data, err := io.ReadAll(fh)
	if err != nil {
		return "", fmt.Errorf("read file: %w", err)
	}
	return f.postProcessRead(path, data)
}

// postProcessRead 二进制扩展名黑名单与 NUL/图片嗅探（票 05 子项 4，读取路径
// 两分支共用）。开头 UTF-8 BOM 剥离（票 #30）：BOM 不属于文件内容，残留会污
// 染首行与 JSON 解析；只剥文件开头 EF BB BF，中段字节不动。
func (f *fileSandbox) postProcessRead(path string, data []byte) (string, error) {
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	// 票 05 子项 4：官方显式二进制扩展名黑名单（与下方内容探测取并集，
	// 宁严）——扩展名命中即拒，不做内容校验（伪装成文本的二进制也不进
	// 文本管道）。多模态直读扩展名（图片/PDF）不在黑名单，由 read 分支处理。
	if isBinaryExtension(path) {
		return "", fmt.Errorf("binary file %s is not supported as text (%s is a known binary format)", path, filepath.Ext(path))
	}
	if bytes.IndexByte(data, 0) >= 0 {
		// 图片字节必含 NUL，先嗅探：命中时把模型引向 read 的图片直读（票 04
		// 起 read 支持 .png/.jpg/.jpeg/.gif/.webp 直读注入），而不是让它对着
		// "binary not supported" 反复重试。
		if mediaType, ok := media.Sniff(data); ok {
			return "", fmt.Errorf("binary file %s is not supported as text; it looks like an image (%s) — use the read tool on the image file to view it", path, mediaType)
		}
		return "", fmt.Errorf("binary file %s is not supported", path)
	}
	return string(data), nil
}

// binaryDenylistExts 是官方 Read 工具的显式二进制扩展名黑名单（票 05 子项
// 4，对齐 Claude Code）：命中即按二进制拒入文本管道，与 NUL/内容探测取并集
// （宁严）。图片直读扩展名与 PDF 不在此列——它们走 read 的多模态/PDF 分支。
var binaryDenylistExts = map[string]struct{}{
	".7z": {}, ".a": {}, ".avi": {}, ".bin": {}, ".bmp": {}, ".bz2": {},
	".class": {}, ".dll": {}, ".dylib": {}, ".elf": {}, ".eot": {},
	".exe": {}, ".flac": {}, ".gz": {}, ".ico": {}, ".iso": {}, ".jar": {}, ".lzma": {},
	".m4a": {}, ".mkv": {}, ".mov": {}, ".mp3": {}, ".mp4": {}, ".mpeg": {},
	".o": {}, ".ogg": {}, ".psd": {}, ".pyc": {}, ".rar": {}, ".rpm": {},
	".so": {}, ".sqlite": {}, ".sqlite3": {}, ".tar": {}, ".tif": {},
	".tiff": {}, ".ttf": {}, ".wav": {}, ".webm": {}, ".woff": {},
	// 票 23 #68：OOXML 三件套补入黑名单（内容 NUL 嗅探原本可兜底，显式列出）。
	".woff2": {}, ".xlsx": {}, ".docx": {}, ".pptx": {}, ".xz": {}, ".zip": {},
}

// isBinaryExtension 判定路径扩展名是否命中黑名单（大小写不敏感）。
func isBinaryExtension(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	_, hit := binaryDenylistExts[ext]
	return hit
}

// writeFile 原子写入文件：先写同目录 temp 再 rename 到位，进程崩溃不会留下
// 半截文件。mode 非 0 表示覆盖已存在文件并保留其权限（rename 后显式 chmod，
// 不受 umask 影响）；mode 为 0 表示新建，权限取 0666 经 umask 修剪。
func (f *fileSandbox) writeFile(path string, content string, mode os.FileMode) error {
	if f == nil {
		return errors.New("file sandbox is not initialised")
	}
	data := []byte(content)
	if f.maxBytes > 0 && int64(len(data)) > f.maxBytes {
		// 票 23 #66：Write 路径豁免上限（官方 Write 无 1MiB 限；读路径上限保留
		// ——fileSandbox.readFile 的 maxBytes 检查不动）。Edit/notebook_edit 沿用
		// 上限由各自调用点的 maxBytes 检查承担，写底层不再拦截。
		if !f.writeExemptMaxBytes {
			return fmt.Errorf("content exceeds %d bytes limit", f.maxBytes)
		}
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("ensure directory: %w", err)
	}
	// 票 02-b：写侧句柄化 + W3 收口——策略支持 CreateValidatedPolicy 时走
	// RenameValidated（rename 前对目标逐段 symlink/reparse 复检，os.Rename
	// 不再跟随被换出的 symlink，W3 窗口消除）；旧策略/测试桩回落既有
	// writeFileAtomicRaw（行为不劣于现状，设计 §2.5）。
	if cp, ok := f.policy.(sandbox.CreateValidatedPolicy); ok {
		return f.writeFileValidated(cp, path, data, mode)
	}
	if err := writeFileAtomicRaw(path, data, mode); err != nil {
		return fmt.Errorf("write file: %w", err)
	}
	return nil
}

// writeFileValidated 经 CreateValidatedPolicy 完成一次句柄化原子写（票 02-b）：
// temp 以 OpenValidatedCreate(create=true) 排他创建（目录段逐段校验，杜绝
// 路径级 Create 跟随 symlink），写完经 RenameValidated 复检后发布；mode!=0
// 时 rename 后按原权限 chmod（与 writeFileAtomicRaw 口径一致）。
func (f *fileSandbox) writeFileValidated(cp sandbox.CreateValidatedPolicy, path string, data []byte, mode os.FileMode) error {
	tmpName, err := uniqueTempName(path)
	if err != nil {
		return err
	}
	fh, err := cp.OpenValidatedCreate(tmpName, true)
	if err != nil {
		return fmt.Errorf("create temp handle: %w", err)
	}
	success := false
	defer func() {
		if !success {
			_ = fh.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := fh.Write(data); err != nil {
		return err
	}
	if err := fh.Sync(); err != nil {
		return err
	}
	if err := fh.Close(); err != nil {
		return err
	}
	if err := cp.RenameValidated(tmpName, path); err != nil {
		return err
	}
	if mode != 0 {
		if err := os.Chmod(path, mode); err != nil {
			return err
		}
	}
	success = true
	return nil
}

// writeFileAtomicRaw 执行 temp+rename 原子发布（os.Rename 在 Windows 走
// MoveFileEx REPLACE_EXISTING，可覆盖已存在目标）。
func writeFileAtomicRaw(path string, data []byte, mode os.FileMode) error {
	tmpName, err := uniqueTempName(path)
	if err != nil {
		return err
	}
	perm := mode
	if perm == 0 {
		perm = 0o666 //nolint:gosec // respect umask for created files
	}
	fh, err := os.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	success := false
	defer func() {
		if !success {
			_ = fh.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := fh.Write(data); err != nil {
		return err
	}
	if err := fh.Sync(); err != nil {
		return err
	}
	if err := fh.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	if mode != 0 {
		return os.Chmod(path, mode)
	}
	success = true
	return nil
}

// uniqueTempName 生成与目标同目录的唯一 temp 名（O_EXCL 创建防碰撞）。
func uniqueTempName(path string) (string, error) {
	var rnd [4]byte
	if _, err := crand.Read(rnd[:]); err != nil {
		return "", err
	}
	base := fmt.Sprintf(".%s.%x.tmp", filepath.Base(path), rnd)
	return filepath.Join(filepath.Dir(path), base), nil
}
