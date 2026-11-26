package api

import (
	"path/filepath"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/middleware"
)

func TestOptionsWithDefaults(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AGENTSDK_PROJECT_ROOT", dir)

	opts := Options{}
	got := opts.withDefaults()
	if got.EntryPoint == "" {
		t.Fatalf("expected entrypoint default")
	}
	wantRoot, err := filepath.EvalSymlinks(dir)
	if err != nil || wantRoot == "" {
		wantRoot = dir
	}
	if got.ProjectRoot != filepath.Clean(wantRoot) {
		t.Fatalf("unexpected project root %q", got.ProjectRoot)
	}
	if got.Sandbox.Root != got.ProjectRoot {
		t.Fatalf("unexpected sandbox root %q", got.Sandbox.Root)
	}
	if len(got.Sandbox.NetworkAllow) == 0 {
		t.Fatalf("expected network allow defaults")
	}
	if got.MaxSessions != defaultMaxSessions {
		t.Fatalf("unexpected max sessions %d", got.MaxSessions)
	}
}

func TestOptionsFrozenCopiesSlices(t *testing.T) {
	t.Parallel()

	opts := Options{
		Middleware:          []middleware.Middleware{nil},
		EnabledBuiltinTools: []string{"bash"},
		DisallowedTools:     []string{"read"},
		Sandbox: SandboxOptions{
			AllowedPaths: []string{"/tmp"},
		},
	}
	frozen := opts.frozen()
	opts.EnabledBuiltinTools[0] = "mutated"
	if frozen.EnabledBuiltinTools[0] != "bash" {
		t.Fatalf("expected frozen copy")
	}
}

// TestFreezeSandboxOptionsBashAllowlist 白名单冻结语义：非 nil 复制并滤空白项；
// 空切片保留（= 全禁）；nil 保持 nil（= 不启用）。
func TestFreezeSandboxOptionsBashAllowlist(t *testing.T) {
	t.Parallel()

	frozen := freezeSandboxOptions(SandboxOptions{BashAllowlist: []string{"dws:*", "  ", ""}})
	if len(frozen.BashAllowlist) != 1 || frozen.BashAllowlist[0] != "dws:*" {
		t.Fatalf("blank entries must be filtered: %v", frozen.BashAllowlist)
	}

	empty := freezeSandboxOptions(SandboxOptions{BashAllowlist: []string{}})
	if empty.BashAllowlist == nil || len(empty.BashAllowlist) != 0 {
		t.Fatalf("empty allowlist (deny-all) must survive freeze: %v", empty.BashAllowlist)
	}

	nilCase := freezeSandboxOptions(SandboxOptions{})
	if nilCase.BashAllowlist != nil {
		t.Fatalf("nil allowlist (disabled) must stay nil: %v", nilCase.BashAllowlist)
	}
}

func TestRequestNormalized(t *testing.T) {
	t.Parallel()

	req := Request{Prompt: "hi", ToolWhitelist: []string{"b", "a"}}
	defaultMode := ModeContext{EntryPoint: EntryPointCLI}
	out := req.normalized(defaultMode, "sess")
	if out.SessionID != "sess" {
		t.Fatalf("expected fallback session id")
	}
	if len(out.ToolWhitelist) != 2 || out.ToolWhitelist[0] != "a" {
		t.Fatalf("expected sorted tool whitelist, got %v", out.ToolWhitelist)
	}
	if out.Tags == nil || out.Metadata == nil {
		t.Fatalf("expected tags/metadata maps initialized")
	}
}
