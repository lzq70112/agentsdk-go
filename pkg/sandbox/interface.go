package sandbox

import (
	"errors"
	"fmt"
	"os"
)

var (
	// ErrPathDenied indicates the path escapes the configured filesystem allowlist.
	ErrPathDenied = errors.New("sandbox: path denied")
	// ErrSymlinkDetected is returned when validation encounters a symlink hop.
	ErrSymlinkDetected = errors.New("sandbox: symlink detected")
	// ErrDomainDenied indicates outbound traffic targets a host outside the allowlist.
	ErrDomainDenied = errors.New("sandbox: domain denied")
	// ErrResourceExceeded signals a resource budget violation.
	ErrResourceExceeded = errors.New("sandbox: resource limit exceeded")
)

// FileSystemPolicy guards filesystem access.
type FileSystemPolicy interface {
	Allow(path string)
	Validate(path string) error
	Roots() []string
}

// OpenValidatedPolicy 是 FileSystemPolicy 的可选能力扩展（票 02-a）：实现方
// 支持在一次系统调用序列内完成「校验 + 打开」，返回的 *os.File 已绑定真实
// inode，调用方必须通过该句柄读写，不得再用路径二次打开。未实现该接口的
// 策略（第三方/noop/测试桩）继续走旧 Validate 路径，行为不劣于现状。
type OpenValidatedPolicy interface {
	FileSystemPolicy
	OpenValidated(path string, dir bool) (*os.File, error)
}

// CreateValidatedPolicy 是 OpenValidatedPolicy 的可选能力扩展（票 02-b）：
// 实现方支持「校验 + 创建」合一的写侧句柄打开——目录段逐段校验后，最终组件
// 以 O_CREATE|O_EXCL（Unix）/CREATE_NEW（Windows）创建，杜绝路径级 Create
// 跟随 symlink（设计 §2.2.4/§2.3.3）。目标已存在时报 ErrPathDenied 包装的
// EEXIST/ERROR_FILE_EXISTS（调用方据此回落 OpenValidated 覆盖写）。
type CreateValidatedPolicy interface {
	OpenValidatedPolicy
	// OpenValidatedCreate 以校验+排他创建语义打开（或创建）path 的写句柄。
	// create=true 时目标必须不存在（等价 O_EXCL）；create=false 等价
	// OpenValidated(path, false) 但句柄以写访问打开。
	OpenValidatedCreate(path string, create bool) (*os.File, error)
	// RenameValidated 在 allowlist 内完成 temp→目标 的原子 rename，rename 前
	// 对目标做逐段 reparse/symlink 复检（W3 面：目标在 Validate 后被换成
	// symlink 时拒绝，os.Rename 不再跟随），复检与 rename 之间残窗记为已接受
	// 残留（设计 §4.2 同级口径）。目标不在 allowlist 内直接拒绝。
	RenameValidated(oldPath, newPath string) error
}

// NetworkPolicy guards outbound connections.
type NetworkPolicy interface {
	Allow(domain string)
	Validate(host string) error
	Allowed() []string
}

// ResourceUsage captures measured resource consumption.
type ResourceUsage struct {
	CPUPercent  float64
	MemoryBytes uint64
	DiskBytes   uint64
	// Processes 是当前在跑的进程数（受限会话的 bash 并发命令数计入）。
	Processes int
}

// ResourceLimits constrains runtime consumption.
type ResourceLimits struct {
	MaxCPUPercent  float64
	MaxMemoryBytes uint64
	MaxDiskBytes   uint64
	// MaxProcesses 是进程数上限（0 = 不约束）。
	MaxProcesses int
}

// ResourcePolicy enforces resource ceilings.
type ResourcePolicy interface {
	Limits() ResourceLimits
	Validate(usage ResourceUsage) error
}

// ResourceLimiter is a minimal implementation of ResourcePolicy.
type ResourceLimiter struct {
	limits ResourceLimits
}

// NewResourceLimiter builds a limiter with the provided ceilings.
func NewResourceLimiter(limits ResourceLimits) *ResourceLimiter {
	return &ResourceLimiter{limits: limits}
}

// Limits reports the configured ceilings.
func (r *ResourceLimiter) Limits() ResourceLimits {
	if r == nil {
		return ResourceLimits{}
	}
	return r.limits
}

// Validate checks the supplied usage against configured ceilings.
func (r *ResourceLimiter) Validate(usage ResourceUsage) error {
	if r == nil {
		return nil
	}
	limits := r.limits

	if limits.MaxCPUPercent > 0 && usage.CPUPercent > limits.MaxCPUPercent {
		return fmt.Errorf("%w: cpu %.2f > %.2f", ErrResourceExceeded, usage.CPUPercent, limits.MaxCPUPercent)
	}
	if limits.MaxMemoryBytes > 0 && usage.MemoryBytes > limits.MaxMemoryBytes {
		return fmt.Errorf("%w: memory %d > %d", ErrResourceExceeded, usage.MemoryBytes, limits.MaxMemoryBytes)
	}
	if limits.MaxDiskBytes > 0 && usage.DiskBytes > limits.MaxDiskBytes {
		return fmt.Errorf("%w: disk %d > %d", ErrResourceExceeded, usage.DiskBytes, limits.MaxDiskBytes)
	}
	if limits.MaxProcesses > 0 && usage.Processes > limits.MaxProcesses {
		return fmt.Errorf("%w: processes %d > %d", ErrResourceExceeded, usage.Processes, limits.MaxProcesses)
	}
	return nil
}

// Manager bundles fs/net/resource policies for callers that only need a single entrypoint.
type Manager struct {
	fs FileSystemPolicy
	nw NetworkPolicy
	rp ResourcePolicy
}

// NewManager wires a sandbox manager using the provided policies.
func NewManager(fs FileSystemPolicy, nw NetworkPolicy, rp ResourcePolicy) *Manager {
	return &Manager{fs: fs, nw: nw, rp: rp}
}

// CheckPath validates filesystem access against the configured policy.
func (m *Manager) CheckPath(path string) error {
	if m == nil || m.fs == nil {
		return nil
	}
	return m.fs.Validate(path)
}

// CheckNetwork validates an outbound hostname.
func (m *Manager) CheckNetwork(host string) error {
	if m == nil || m.nw == nil {
		return nil
	}
	return m.nw.Validate(host)
}

// CheckUsage validates resource consumption.
func (m *Manager) CheckUsage(usage ResourceUsage) error {
	if m == nil || m.rp == nil {
		return nil
	}
	return m.rp.Validate(usage)
}

// Enforce executes every configured guard in order.
func (m *Manager) Enforce(path string, host string, usage ResourceUsage) error {
	if err := m.CheckPath(path); err != nil {
		return err
	}
	if err := m.CheckNetwork(host); err != nil {
		return err
	}
	return m.CheckUsage(usage)
}

// Limits reports the resource ceilings when configured.
func (m *Manager) Limits() ResourceLimits {
	if m == nil || m.rp == nil {
		return ResourceLimits{}
	}
	return m.rp.Limits()
}

// NetworkPolicy exposes the configured network policy (nil when unset).
func (m *Manager) NetworkPolicy() NetworkPolicy {
	if m == nil {
		return nil
	}
	return m.nw
}

// FileSystemPolicy exposes the configured filesystem policy (nil when unset).
func (m *Manager) FileSystemPolicy() FileSystemPolicy {
	if m == nil {
		return nil
	}
	return m.fs
}
