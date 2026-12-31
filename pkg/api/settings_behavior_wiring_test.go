package api

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/config"
	"github.com/lzq70112/agentsdk-go/pkg/model"
)

// T2（spec 2026-12-31-config-system-migration）：settings.json 行为键经
// loadSettings 后真正驱动 Runtime Options。测试最高接缝 = settings.json 文件
// → New() → 生效面（工具注册 / Options 快照），不 peek 私有实现。

func writeBehaviorSettings(t *testing.T, root, json string) {
	t.Helper()
	agentsDir := filepath.Join(root, ".agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatalf("mkdir .agents: %v", err)
	}
	path := filepath.Join(agentsDir, "settings.json")
	if err := os.WriteFile(path, []byte(json), 0o600); err != nil {
		t.Fatalf("write settings.json: %v", err)
	}
}

func newBehaviorRuntime(t *testing.T, root string) *Runtime {
	t.Helper()
	rt, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       &stubModel{responses: []*model.Response{{Message: model.Message{Role: "assistant", Content: "ok"}}}},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	return rt
}

// TestRuntimeBehaviorKeysDriveOptions 集成用例（票 T2 验收点 3）：写
// settings.json behavior 键 → New 后断言对应 Options 生效。表驱动逐键。
func TestRuntimeBehaviorKeysDriveOptions(t *testing.T) {
	cases := []struct {
		name   string
		json   string
		assert func(t *testing.T, rt *Runtime)
	}{
		{
			name: "maxSessions",
			json: `{"maxSessions":7}`,
			assert: func(t *testing.T, rt *Runtime) {
				// 生效面：会话历史缓存上限经 rt 内部 histories 承载；用
				// 快照口径断言 settings 已并入，行为数值经 enabledBuiltinTools
				// 同款接线面在 New 期消费。
				s := rt.Settings()
				if s == nil || s.MaxSessions == nil || *s.MaxSessions != 7 {
					t.Fatalf("settings.MaxSessions = %+v, want 7", s)
				}
			},
		},
		{
			name: "builtinToolsWhitelist narrows tool surface",
			json: `{"builtinToolsMode":"whitelist","builtinToolsWhitelist":["read","glob"]}`,
			assert: func(t *testing.T, rt *Runtime) {
				have := map[string]bool{}
				for _, def := range rt.AvailableTools() {
					have[def.Name] = true
				}
				if !have["Read"] && !have["read"] {
					t.Fatalf("whitelist 应放行 read，工具面=%v", keys(have))
				}
				if have["Bash"] || have["bash"] || have["Write"] || have["write"] {
					t.Fatalf("whitelist 外工具不应下发，工具面=%v", keys(have))
				}
			},
		},
		{
			name: "builtinToolsNone exposes no builtin tools",
			json: `{"builtinToolsMode":"none"}`,
			assert: func(t *testing.T, rt *Runtime) {
				if defs := rt.AvailableTools(); len(defs) != 0 {
					t.Fatalf("none 模式应无内建工具，got %v", names(defs))
				}
			},
		},
		{
			name: "builtinToolsAll keeps full surface",
			json: `{"builtinToolsMode":"all"}`,
			assert: func(t *testing.T, rt *Runtime) {
				have := map[string]bool{}
				for _, def := range rt.AvailableTools() {
					have[def.Name] = true
				}
				if !have["Bash"] && !have["bash"] {
					t.Fatalf("all 模式应含 bash，工具面=%v", keys(have))
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeBehaviorSettings(t, root, tc.json)
			rt := newBehaviorRuntime(t, root)
			tc.assert(t, rt)
		})
	}
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func names(defs []model.ToolDefinition) []string {
	out := make([]string, 0, len(defs))
	for _, d := range defs {
		out = append(out, d.Name)
	}
	return out
}

// TestRuntimeBuiltinToolsLegacyEntryStillWorks 旧入口等价用例（票 T2 契约锁定
// 面：EnabledBuiltinTools 直传仍有效，兼容期）。
func TestRuntimeBuiltinToolsLegacyEntryStillWorks(t *testing.T) {
	rt, err := New(context.Background(), Options{
		ProjectRoot:         t.TempDir(),
		Model:               &stubModel{},
		EnabledBuiltinTools: []string{"read", "glob"},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	have := map[string]bool{}
	for _, def := range rt.AvailableTools() {
		have[def.Name] = true
	}
	if !have["Read"] && !have["read"] {
		t.Fatalf("旧入口白名单应放行 read，工具面=%v", keys(have))
	}
	if have["Bash"] || have["bash"] {
		t.Fatalf("旧入口白名单外不应有 bash，工具面=%v", keys(have))
	}
}

// TestRuntimeBuiltinToolsHostEntryWinsOverSettings 宿主显式传了
// EnabledBuiltinTools 时 settings 三态不覆盖（Options always win 既有契约）。
func TestRuntimeBuiltinToolsHostEntryWinsOverSettings(t *testing.T) {
	root := t.TempDir()
	writeBehaviorSettings(t, root, `{"builtinToolsMode":"none"}`)
	rt, err := New(context.Background(), Options{
		ProjectRoot:         root,
		Model:               &stubModel{},
		EnabledBuiltinTools: []string{"read"},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	have := map[string]bool{}
	for _, def := range rt.AvailableTools() {
		have[def.Name] = true
	}
	if !have["Read"] && !have["read"] {
		t.Fatalf("宿主入口应胜出（read 放行），工具面=%v", keys(have))
	}
}

// TestRuntimeDefaultsEquivalentWithoutBehaviorKeys 缺省等价性（票 T2 验收点
// 4）：settings.json 不含新键时，全部行为与现状逐字段一致——工具面全量、
// MaxSessions 走 SDK 默认（withDefaults 兜底）。
func TestRuntimeDefaultsEquivalentWithoutBehaviorKeys(t *testing.T) {
	root := t.TempDir()
	rt := newBehaviorRuntime(t, root)

	have := map[string]bool{}
	for _, def := range rt.AvailableTools() {
		have[def.Name] = true
	}
	if !have["Bash"] && !have["bash"] {
		t.Fatalf("缺省应全量工具面（含 bash），got %v", keys(have))
	}

	s := rt.Settings()
	if s == nil {
		t.Fatal("settings 快照缺失")
	}
	// GetDefaultSettings 的缺省值钉住（SDK 默认面不变）。
	def := config.GetDefaultSettings()
	if s.TempTtl != def.TempTtl || s.TaskTimeout != def.TaskTimeout {
		t.Fatalf("缺省 duration 键漂移: tempTtl=%q taskTimeout=%q", s.TempTtl, s.TaskTimeout)
	}
	if s.MaxSessions == nil || *s.MaxSessions != 100 {
		t.Fatalf("缺省 MaxSessions 应为 100，got %+v", s.MaxSessions)
	}
	if s.BuiltinToolsMode != config.BuiltinToolsModeAll {
		t.Fatalf("缺省 builtinToolsMode 应为 all，got %q", s.BuiltinToolsMode)
	}
}
