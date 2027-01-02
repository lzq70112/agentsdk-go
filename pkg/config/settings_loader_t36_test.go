package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// T36 #110: global 路径解析失败（home 为空 → getGlobalSettingsPath 返回 ""）
// 时以非 verbose 级别记 warn 日志，说明跳过了哪一层与原因；跳层行为不变。
func TestLoadGlobalLayerSkippedLogsWarn(t *testing.T) {
	// home 为空时 global 与 global-local 两层路径为空 → 层被跳过。
	t.Setenv("HOME", "")
	origUserHome := userHomeDirFunc
	userHomeDirFunc = func() (string, error) { return "", errHomeUnavailable }
	defer func() { userHomeDirFunc = origUserHome }()

	logs := captureStdlog(func() {
		l := &SettingsLoader{ProjectRoot: t.TempDir()}
		if _, err := l.Load(); err != nil {
			t.Fatalf("load must not fail: %v", err)
		}
	})
	if !strings.Contains(logs, "[warn]") || !strings.Contains(logs, "global") {
		t.Fatalf("expected non-verbose warn log about skipped global layer, got: %q", logs)
	}
}

// 对照：global 层正常解析（home 存在）时不产生跳层 warn。
func TestLoadGlobalLayerPresentNoWarn(t *testing.T) {
	home := t.TempDir()
	os.MkdirAll(filepath.Join(home, ".agents"), 0o755)
	os.WriteFile(filepath.Join(home, ".agents", "settings.json"), []byte(`{"model":"x"}`), 0o644)
	t.Setenv("HOME", home)
	origUserHome := userHomeDirFunc
	userHomeDirFunc = func() (string, error) { return home, nil }
	defer func() { userHomeDirFunc = origUserHome }()

	logs := captureStdlog(func() {
		l := &SettingsLoader{ProjectRoot: t.TempDir()}
		if _, err := l.Load(); err != nil {
			t.Fatalf("load must not fail: %v", err)
		}
	})
	if strings.Contains(logs, "[warn]") && strings.Contains(logs, "global layer skipped") {
		t.Fatalf("global layer present must not warn, got: %q", logs)
	}
}

// T36 #120: mcpServers 值为 null/数组/标量时错误信息含两种形态提示与当前类型。
func TestLoadProjectMCPIllegalFormsHint(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name string
		json string
	}{
		{"null", `{"mcpServers": null}`},
		{"array", `{"mcpServers": ["a"]}`},
		{"scalar", `{"mcpServers": 42}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(dir, "case-"+tc.name)
			os.MkdirAll(path, 0o755)
			os.WriteFile(filepath.Join(path, ".mcp.json"), []byte(tc.json), 0o644)
			_, err := LoadProjectMCP(path)
			if err == nil {
				t.Fatalf("case %s must error", tc.name)
			}
			if !strings.Contains(err.Error(), "object") || !strings.Contains(err.Error(), "array") {
				t.Fatalf("error must hint both accepted forms, got: %v", err)
			}
		})
	}
}
