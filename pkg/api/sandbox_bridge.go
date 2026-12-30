package api

import (
	"path/filepath"
	"strings"

	"github.com/lzq70112/agentsdk-go/pkg/config"
	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
)

type noopFileSystemPolicy struct {
	root string
}

func (n *noopFileSystemPolicy) Allow(string) {
	_ = n
}

func (n *noopFileSystemPolicy) Validate(string) error { return nil }

func (n *noopFileSystemPolicy) Roots() []string {
	if n == nil || strings.TrimSpace(n.root) == "" {
		return nil
	}
	return []string{n.root}
}

// buildSandboxManager wires filesystem/network/resource policies using options
// and settings.json. Respects settings.Sandbox.Enabled to allow disabling
// sandbox validation entirely. Defaults to enabled for backwards compatibility.
func buildSandboxManager(opts Options, settings *config.Settings) (*sandbox.Manager, string) {
	// Check if sandbox is explicitly disabled in settings
	if settings != nil && settings.Sandbox != nil && settings.Sandbox.Enabled != nil && !*settings.Sandbox.Enabled {
		// Skip filesystem/network/resource validation, but keep tool permission rules
		// functional (permissions live under settings.Permissions, not settings.Sandbox).
		root := opts.Sandbox.Root
		if root == "" {
			root = opts.ProjectRoot
		}
		root = filepath.Clean(root)
		return sandbox.NewManager(&noopFileSystemPolicy{root: root}, nil, nil), root
	}

	root := opts.Sandbox.Root
	if root == "" {
		root = opts.ProjectRoot
	}
	root = filepath.Clean(root)
	resolvedRoot, err := filepath.EvalSymlinks(root)

	fs := sandbox.NewFileSystemAllowList(root)
	if err == nil && strings.TrimSpace(resolvedRoot) != "" {
		fs.Allow(resolvedRoot)
		root = resolvedRoot
	}

	for _, extra := range additionalSandboxPaths(settings) {
		fs.Allow(extra)
		if r, err := filepath.EvalSymlinks(extra); err == nil && strings.TrimSpace(r) != "" {
			fs.Allow(r)
		}
	}
	for _, extra := range opts.Sandbox.AllowedPaths {
		fs.Allow(extra)
		if r, err := filepath.EvalSymlinks(extra); err == nil && strings.TrimSpace(r) != "" {
			fs.Allow(r)
		}
	}

	// auto memory：记忆目录在默认工作区之外，写入需放行（spec §5）。
	// extra 只读来源不放行——写入由 memoryWriteGuard 拒绝。
	if opts.Memory != nil && opts.Memory.enabled() {
		if memDir := strings.TrimSpace(opts.Memory.Dir); memDir != "" {
			fs.Allow(memDir)
			if r, err := filepath.EvalSymlinks(memDir); err == nil && strings.TrimSpace(r) != "" {
				fs.Allow(r)
			}
		}
	}

	netAllow := opts.Sandbox.NetworkAllow
	if len(netAllow) == 0 {
		netAllow = defaultNetworkAllowList(opts.EntryPoint)
	}

	nw := sandbox.NewDomainAllowList(netAllow...)
	return sandbox.NewManager(fs, nw, sandbox.NewResourceLimiter(opts.Sandbox.ResourceLimit)), root
}

// sandboxFileSystemPolicy 提取 Manager 内的 FS 策略（未配置时为 nil）。
// 票 06：registerTools 经它把同一份放行面（root + AllowedPaths + memory
// 目录）注入受限 bash 的写守卫，保证 bash 写边界与 Manager.CheckPath 同源。
func sandboxFileSystemPolicy(m *sandbox.Manager) sandbox.FileSystemPolicy {
	if m == nil {
		return nil
	}
	return m.FileSystemPolicy()
}

// sandboxNetworkPolicy 提取 Manager 内的网络策略（无配置时为 nil）。
func sandboxNetworkPolicy(m *sandbox.Manager) sandbox.NetworkPolicy {
	if m == nil {
		return nil
	}
	return m.NetworkPolicy()
}

func additionalSandboxPaths(settings *config.Settings) []string {
	if settings == nil || settings.Permissions == nil {
		return nil
	}
	var out []string
	seen := map[string]struct{}{}
	for _, path := range settings.Permissions.AdditionalDirectories {
		clean := strings.TrimSpace(path)
		if clean == "" {
			continue
		}
		abs, err := filepath.Abs(clean)
		if err == nil {
			clean = abs
		}
		if _, ok := seen[clean]; ok {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	return out
}
