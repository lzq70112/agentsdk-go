package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	iofs "io/fs"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
)

var filepathAbs = filepath.Abs

// userHomeDirFunc 是 os.UserHomeDir 的可注入缝（票 36 #110 测试用）。
var userHomeDirFunc = os.UserHomeDir

// errHomeUnavailable 模拟 home 解析失败（票 36 #110 测试用）。
var errHomeUnavailable = errors.New("home unavailable")

// SettingsLoader composes settings using the simplified precedence model.
// Higher-priority layers override lower ones while preserving unspecified fields.
// Order (low -> high): defaults < project < local < runtime overrides.
type SettingsLoader struct {
	ProjectRoot      string
	RuntimeOverrides *Settings
	FS               *FS
	// Verbose 控制 layer 解析过程的 info 级日志（applying/skipped/not
	// found）。加载每次 New 都会发生且命中失败属常态，默认关闭防刷屏；
	// 真正的加载错误不受此开关影响，始终经 error 返回。
	Verbose bool
}

// Load resolves and merges settings across all layers.
func (l *SettingsLoader) Load() (*Settings, error) {
	if strings.TrimSpace(l.ProjectRoot) == "" {
		return nil, errors.New("project root is required for settings loading")
	}

	root := l.ProjectRoot
	abs, err := filepathAbs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve project root: %w", err)
	}
	root = abs

	merged := GetDefaultSettings()

	home := strings.TrimSpace(os.Getenv("HOME"))
	if home == "" {
		var homeErr error
		home, homeErr = userHomeDirFunc()
		if homeErr != nil {
			home = ""
		}
	}
	if home == "" {
		// 票 36 #110：home 解析失败会让 global/global-local 两层静默跳过，
		// 用户级 settings 丢失无感知。跳层行为不变（降级条目最小修复），
		// 但以非 verbose 级别 warn 说明跳过了哪层与原因。
		log.Printf("settings: [warn] global layer skipped: user home directory unavailable (HOME unset and os.UserHomeDir failed); user-level ~/.agents/settings.json and settings.local.json are NOT applied")
	}

	layers := []struct {
		name  string
		paths []string
	}{
		{
			name:  "global",
			paths: []string{getGlobalSettingsPath(home)},
		},
		{
			name:  "global-local",
			paths: []string{getGlobalLocalSettingsPath(home)},
		},
		{
			name:  "project",
			paths: []string{getProjectSettingsPath(root)},
		},
		{
			name:  "local",
			paths: []string{getLocalSettingsPath(root)},
		},
	}

	for _, layer := range layers {
		if err := applySettingsLayerCandidates(&merged, layer.name, layer.paths, l.FS, l.Verbose); err != nil {
			return nil, err
		}
	}

	if l.RuntimeOverrides != nil {
		if l.Verbose {
			log.Printf("settings: applying runtime overrides")
		}
		if next := MergeSettings(&merged, l.RuntimeOverrides); next != nil {
			merged = *next
		}
	}

	return &merged, nil
}

// getProjectSettingsPath returns the tracked project settings path.
func getProjectSettingsPath(root string) string {
	if strings.TrimSpace(root) == "" {
		return ""
	}
	return filepath.Join(root, ".agents", "settings.json")
}

// getLocalSettingsPath returns the untracked project-local settings path.
func getLocalSettingsPath(root string) string {
	if strings.TrimSpace(root) == "" {
		return ""
	}
	return filepath.Join(root, ".agents", "settings.local.json")
}

func getGlobalSettingsPath(home string) string {
	if strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(home, ".agents", "settings.json")
}

func getGlobalLocalSettingsPath(home string) string {
	if strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(home, ".agents", "settings.local.json")
}

// loadJSONFile decodes a settings JSON file. Missing files return (nil, nil).
func loadJSONFile(path string, filesystem *FS) (*Settings, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	var (
		data []byte
		err  error
	)
	if filesystem != nil {
		data, err = filesystem.ReadFile(path)
	} else {
		data, err = os.ReadFile(path)
	}
	if err != nil {
		if errors.Is(err, iofs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var s Settings
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	s.UnknownKeys = detectUnknownKeys(data)
	for _, key := range s.UnknownKeys {
		log.Printf("settings: unknown key %q in %s (ignored)", key, path)
	}
	return &s, nil
}

// detectUnknownKeys 解码到 map[string]json.RawMessage 对比已知键集，返回未知
// 键（排序去重）。不用 DisallowUnknownFields：它会连嵌套结构与历史合法键一起
// 拒（spec D2）。$schema 等 "jsonschema" 前缀元键豁免。
func detectUnknownKeys(data []byte) []string {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil
	}
	known := knownSettingKeys()
	var out []string
	for k := range raw {
		if strings.HasPrefix(k, "jsonschema") {
			continue
		}
		if _, ok := known[k]; !ok {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// knownSettingKeys 返回 settings.json 顶层已知键集（含历史别名）。嵌套段
// （permissions/hooks/mcp/sandbox/bashOutput/toolOutput/streamStall/modelSettings）
// 的内部键由各自 validator 校验，不在本清单。
func knownSettingKeys() map[string]struct{} {
	s := Settings{}
	t := reflect.TypeOf(s)
	known := make(map[string]struct{}, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		tag := t.Field(i).Tag.Get("json")
		if tag == "-" {
			continue
		}
		name := strings.Split(tag, ",")[0]
		if name != "" {
			known[name] = struct{}{}
		}
	}
	// 附加元键：JSON Schema 声明。
	known["$schema"] = struct{}{}
	return known
}

func applySettingsLayerCandidates(dst *Settings, name string, paths []string, filesystem *FS, verbose bool) error {
	nonEmpty := 0
	for _, path := range paths {
		if strings.TrimSpace(path) == "" {
			continue
		}
		nonEmpty++
		cfg, err := loadJSONFile(path, filesystem)
		if err != nil {
			return fmt.Errorf("load %s settings: %w", name, err)
		}
		if cfg == nil {
			continue
		}

		if verbose {
			log.Printf("settings: applying %s layer from %s", name, path)
		}
		if next := MergeSettings(dst, cfg); next != nil {
			*dst = *next
		}
		return nil
	}

	if nonEmpty == 0 {
		if verbose {
			log.Printf("settings: %s layer skipped (no path)", name)
		}
		return nil
	}

	if verbose {
		log.Printf("settings: %s layer not found", name)
	}
	return nil
}

// applySettingsLayer is kept for internal tests that target edge branches.
func applySettingsLayer(dst *Settings, name, path string, filesystem *FS) error {
	return applySettingsLayerCandidates(dst, name, []string{path}, filesystem, true)
}

// captureStdlog 捕获标准 log 输出（票 36 #110 测试辅助：assert warn 日志）。
func captureStdlog(fn func()) string {
	var buf bytes.Buffer
	flags := log.Flags()
	out := log.Writer()
	log.SetOutput(&buf)
	log.SetFlags(0)
	defer func() {
		log.SetOutput(out)
		log.SetFlags(flags)
	}()
	fn()
	return buf.String()
}
