package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSettingsNewBehaviorKeysRoundTrip(t *testing.T) {
	goalMaxTurns := 200
	taskTimeout := "30m"
	toolApprovalTimeout := "120s"
	tempTtl := "168h"
	dreamHours := 6
	keep := 10
	maxSessions := 100
	raw := `{
		"goalMaxTurns": 200,
		"taskTimeout": "30m",
		"toolApprovalTimeout": "120s",
		"checkpointStore": true,
		"tempDir": ".tmp",
		"tempTtl": "168h",
		"memoryDreaming": true,
		"memoryDreamHours": 6,
		"resourceVersionKeep": 10,
		"vision": false,
		"pluginsDir": ".plugins",
		"historyDir": ".history",
		"subagentHistoryDir": ".subhistory",
		"memoryDir": ".memory",
		"maxSessions": 100,
		"builtinToolsMode": "whitelist",
		"builtinToolsWhitelist": ["Bash", "Read"],
		"reasoningEffort": "high"
	}`
	var s Settings
	require.NoError(t, json.Unmarshal([]byte(raw), &s))
	require.Equal(t, &goalMaxTurns, s.GoalMaxTurns)
	require.Equal(t, taskTimeout, s.TaskTimeout)
	require.Equal(t, toolApprovalTimeout, s.ToolApprovalTimeout)
	require.True(t, *s.CheckpointStore)
	require.Equal(t, ".tmp", s.TempDir)
	require.Equal(t, tempTtl, s.TempTtl)
	require.True(t, *s.MemoryDreaming)
	require.Equal(t, &dreamHours, s.MemoryDreamHours)
	require.Equal(t, &keep, s.ResourceVersionKeep)
	require.False(t, *s.Vision)
	require.Equal(t, ".plugins", s.PluginsDir)
	require.Equal(t, ".history", s.HistoryDir)
	require.Equal(t, ".subhistory", s.SubagentHistoryDir)
	require.Equal(t, ".memory", s.MemoryDir)
	require.Equal(t, &maxSessions, s.MaxSessions)
	require.Equal(t, BuiltinToolsModeWhitelist, s.BuiltinToolsMode)
	require.Equal(t, []string{"Bash", "Read"}, s.BuiltinToolsWhitelist)
	require.Equal(t, "high", s.ReasoningEffort)

	out, err := json.Marshal(&s)
	require.NoError(t, err)
	var back Settings
	require.NoError(t, json.Unmarshal(out, &back))
	require.Equal(t, &goalMaxTurns, back.GoalMaxTurns)
	require.Equal(t, "high", back.ReasoningEffort)
	require.Equal(t, BuiltinToolsModeWhitelist, back.BuiltinToolsMode)
}

func TestGetDefaultSettingsNewKeys(t *testing.T) {
	cfg := GetDefaultSettings()
	require.Equal(t, 100, *cfg.MaxSessions)
	require.Equal(t, "168h", cfg.TempTtl)
	require.Equal(t, 6, *cfg.MemoryDreamHours)
	require.Equal(t, 10, *cfg.ResourceVersionKeep)
	require.Equal(t, "30m", cfg.TaskTimeout)
	require.Equal(t, BuiltinToolsModeAll, cfg.BuiltinToolsMode)
	// 其余新键缺省 = nil/空（对齐 cmd/im-robot 未配置时走 SDK 兜底）。
	require.Nil(t, cfg.GoalMaxTurns)
	require.Nil(t, cfg.CheckpointStore)
	require.Nil(t, cfg.MemoryDreaming)
	require.Equal(t, "", cfg.ReasoningEffort)
}

func TestValidateSettingsNewKeys(t *testing.T) {
	good := &Settings{
		Model:                 "test-model",
		GoalMaxTurns:          intPtr(50),
		TaskTimeout:           "30m",
		ToolApprovalTimeout:   "90s",
		TempTtl:               "168h",
		MemoryDreamHours:      intPtr(6),
		ResourceVersionKeep:   intPtr(10),
		MaxSessions:           intPtr(100),
		BuiltinToolsMode:      BuiltinToolsModeWhitelist,
		BuiltinToolsWhitelist: []string{"Bash", "Read"},
		ReasoningEffort:       "high",
	}
	require.NoError(t, good.Validate())

	dur := &Settings{Model: "m", TaskTimeout: "not-a-duration"}
	err := dur.Validate()
	require.Error(t, err)
	require.Contains(t, err.Error(), "taskTimeout")

	threshold := &Settings{Model: "m", GoalMaxTurns: intPtr(0)}
	err = threshold.Validate()
	require.Error(t, err)
	require.Contains(t, err.Error(), "goalMaxTurns")

	enum := &Settings{Model: "m", BuiltinToolsMode: "sometimes"}
	err = enum.Validate()
	require.Error(t, err)
	require.Contains(t, err.Error(), "builtinToolsMode")

	badEffort := &Settings{Model: "m", ReasoningEffort: "ultra"}
	err = badEffort.Validate()
	require.Error(t, err)
	require.Contains(t, err.Error(), "reasoningEffort")

	whitelistModeWithEmptyList := &Settings{Model: "m", BuiltinToolsMode: BuiltinToolsModeWhitelist}
	err = whitelistModeWithEmptyList.Validate()
	require.Error(t, err)
	require.Contains(t, err.Error(), "builtinToolsWhitelist")
}

func TestMergeSettingsNewKeys(t *testing.T) {
	lower := GetDefaultSettings()
	higher := Settings{
		GoalMaxTurns:          intPtr(10),
		BuiltinToolsMode:      BuiltinToolsModeNone,
		BuiltinToolsWhitelist: []string{"Grep"},
		ReasoningEffort:       "low",
		TempDir:               "override",
	}
	merged := MergeSettings(&lower, &higher)
	require.Equal(t, intPtr(10), merged.GoalMaxTurns)
	require.Equal(t, BuiltinToolsModeNone, merged.BuiltinToolsMode)
	require.Equal(t, []string{"Grep"}, merged.BuiltinToolsWhitelist)
	require.Equal(t, "low", merged.ReasoningEffort)
	require.Equal(t, "override", merged.TempDir)
	// 默认值未被高层未设键冲掉。
	require.Equal(t, 100, *merged.MaxSessions)
	require.Equal(t, "30m", merged.TaskTimeout)

	// 列表键合并去重。
	higher2 := Settings{BuiltinToolsWhitelist: []string{"Read"}}
	merged2 := MergeSettings(&higher, &higher2)
	require.Equal(t, []string{"Grep", "Read"}, merged2.BuiltinToolsWhitelist)

	// 深拷贝隔离：改 merged 不影响输入。
	merged.BuiltinToolsWhitelist[0] = "Mutated"
	require.Equal(t, "Grep", higher.BuiltinToolsWhitelist[0])
}

func TestSettingsLoaderUnknownKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".agents", "settings.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	content := `{"model": "m", "maxSessions": 42, "bogusKey": 1, "anotherUnknown": "x"}`
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	loader := &SettingsLoader{ProjectRoot: dir, FS: &FS{}}
	s, err := loader.Load()
	require.NoError(t, err)
	require.Equal(t, []string{"anotherUnknown", "bogusKey"}, s.UnknownKeys)
	require.Equal(t, intPtr(42), s.MaxSessions)
	require.Equal(t, "m", s.Model)
}

func TestSettingsLoaderNoUnknownKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".agents", "settings.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	content := `{"model": "m", "reasoningEffort": "low"}`
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	loader := &SettingsLoader{ProjectRoot: dir, FS: &FS{}}
	s, err := loader.Load()
	require.NoError(t, err)
	require.Empty(t, s.UnknownKeys)
}

// TestValidateSettingsRuntimeParamKeys 钉住 runtime-params 五键（票 T1.5：
// spec §D1 A 组「agent.max_iterations / timeout / token_limit /
// max_tool_output_size / tool_concurrency」的目标键）。语义：空/0 放行（=
// 未配置，消费方回落 SDK 默认）；非 0 阈值必须 >0；turnTimeout 是 duration
// 字符串（非空必须可解析）。错误带键路径。
func TestValidateSettingsRuntimeParamKeys(t *testing.T) {
	good := &Settings{
		Model:             "test-model",
		MaxIterations:     intPtr(50),
		TurnTimeout:       "90s",
		TokenLimit:        intPtr(100000),
		MaxToolOutputSize: intPtr(50000),
		ToolConcurrency:   intPtr(4),
	}
	require.NoError(t, good.Validate())

	// 空/零值 = 未配置，放行（对齐 validateBehaviorKeys 其余阈值键口径）。
	empty := &Settings{Model: "m"}
	require.NoError(t, empty.Validate())

	neg := func(name string, v *Settings) {
		err := v.Validate()
		require.Error(t, err, name)
		require.Contains(t, err.Error(), name)
	}
	maxIter := &Settings{Model: "m", MaxIterations: intPtr(-1)}
	neg("maxIterations", maxIter)
	tokLim := &Settings{Model: "m", TokenLimit: intPtr(-1)}
	neg("tokenLimit", tokLim)
	maxOut := &Settings{Model: "m", MaxToolOutputSize: intPtr(-1)}
	neg("maxToolOutputSize", maxOut)
	conc := &Settings{Model: "m", ToolConcurrency: intPtr(-1)}
	neg("toolConcurrency", conc)

	badDur := &Settings{Model: "m", TurnTimeout: "not-a-duration"}
	err := badDur.Validate()
	require.Error(t, err)
	require.Contains(t, err.Error(), "turnTimeout")
}

func TestSettingsRuntimeParamKeysRoundTrip(t *testing.T) {
	raw := `{"maxIterations":33,"turnTimeout":"90s","tokenLimit":12345,"maxToolOutputSize":54321,"toolConcurrency":3}`
	var s Settings
	require.NoError(t, json.Unmarshal([]byte(raw), &s))
	require.Equal(t, intPtr(33), s.MaxIterations)
	require.Equal(t, "90s", s.TurnTimeout)
	require.Equal(t, intPtr(12345), s.TokenLimit)
	require.Equal(t, intPtr(54321), s.MaxToolOutputSize)
	require.Equal(t, intPtr(3), s.ToolConcurrency)

	out, err := json.Marshal(&s)
	require.NoError(t, err)
	var back Settings
	require.NoError(t, json.Unmarshal(out, &back))
	require.Equal(t, intPtr(33), back.MaxIterations)
	require.Equal(t, "90s", back.TurnTimeout)
	require.Equal(t, intPtr(3), back.ToolConcurrency)

	// 合并：高层非 nil 覆盖，低层默认保留。
	lower := GetDefaultSettings()
	higher := Settings{MaxIterations: intPtr(10)}
	merged := MergeSettings(&lower, &higher)
	require.Equal(t, intPtr(10), merged.MaxIterations)
	require.Nil(t, merged.TokenLimit)
}

func TestKeysAndSchemaConsistency(t *testing.T) {
	keys := Keys()
	require.NotEmpty(t, keys)
	byName := make(map[string]KeyMeta, len(keys))
	for _, k := range keys {
		byName[k.Name] = k
	}

	// 核心新键存在且元数据正确。
	require.Contains(t, byName, "reasoningEffort")
	require.Equal(t, "live", byName["reasoningEffort"].Effective)
	require.Equal(t, "enum", byName["reasoningEffort"].Type)
	require.Contains(t, byName, "maxSessions")
	require.Equal(t, "restart", byName["maxSessions"].Effective)
	require.Equal(t, 100, byName["maxSessions"].Default)
	require.Contains(t, byName, "builtinToolsMode")
	require.Equal(t, "enum", byName["builtinToolsMode"].Type)
	require.Equal(t, BuiltinToolsModeAll, byName["builtinToolsMode"].Default)

	// runtime-params 五键（票 T1.5）：在 Keys() 且 schema 同步。
	for _, name := range []string{"maxIterations", "turnTimeout", "tokenLimit", "maxToolOutputSize", "toolConcurrency"} {
		require.Contains(t, byName, name)
		require.Equal(t, "restart", byName[name].Effective)
	}

	// Schema 与 Keys() 字段集一致（schema 顶层 properties 覆盖全部键）。
	props, err := schemaTopLevelProperties(schemaJSON)
	require.NoError(t, err)
	require.Equal(t, len(keys), len(props))
	for _, k := range keys {
		require.Contains(t, props, k.Name)
	}
}

func schemaTopLevelProperties(schemaBytes []byte) (map[string]json.RawMessage, error) {
	var doc struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(schemaBytes, &doc); err != nil {
		return nil, err
	}
	return doc.Properties, nil
}
