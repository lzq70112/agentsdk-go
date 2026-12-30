package config

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// 票 12：官方例外键整替——四键不合并，整值取最高层。
func TestMergeExceptionKeysReplace(t *testing.T) {
	lower := &Settings{ModelPicker: []string{"a"}, AvailableModels: []string{"x"}, FallbackModel: "f1",
		ModelSettings: map[string]ModelSettingsConfig{"m1": {MaxEffortLevel: "low"}}}
	higher := &Settings{ModelPicker: []string{"b"}, AvailableModels: []string{"y"}, FallbackModel: "f2",
		ModelSettings: map[string]ModelSettingsConfig{"m2": {MaxEffortLevel: "high"}}}
	out := MergeSettings(lower, higher)
	require.Equal(t, []string{"b"}, out.ModelPicker)
	require.Equal(t, []string{"y"}, out.AvailableModels)
	require.Equal(t, "f2", out.FallbackModel)
	require.Equal(t, map[string]ModelSettingsConfig{"m2": {MaxEffortLevel: "high"}}, out.ModelSettings)

	// 高层未定义时保留低层整值。
	kept := MergeSettings(lower, &Settings{})
	require.Equal(t, []string{"a"}, kept.ModelPicker)
	require.Equal(t, []string{"x"}, kept.AvailableModels)
	require.Equal(t, "f1", kept.FallbackModel)
	require.NotNil(t, kept.ModelSettings)

	// 票 12：StatusLine/OutputStyle 删键——SDK 形态无终端 UI，字段已移除。
	require.NotContains(t, settingsJSONKeys(t, lower), "statusLine")
}

func settingsJSONKeys(t *testing.T, s *Settings) []string {
	t.Helper()
	data, err := json.Marshal(s)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(data, &m))
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

func TestMergeMCPServerRules(t *testing.T) {
	lower := []MCPServerRule{{ServerName: "low"}}
	higher := []MCPServerRule{{ServerName: "high"}}

	require.Equal(t, higher, mergeMCPServerRules(lower, higher))
	require.Equal(t, lower, mergeMCPServerRules(lower, nil))
	require.Nil(t, mergeMCPServerRules(nil, nil))
}

func TestMergeMCPConfig(t *testing.T) {
	lower := &MCPConfig{Servers: map[string]MCPServerConfig{
		"base": {
			Type:               "stdio",
			Command:            "node",
			EnabledTools:       []string{"echo"},
			DisabledTools:      []string{"sum"},
			ToolTimeoutSeconds: 2,
		},
	}}
	higher := &MCPConfig{Servers: map[string]MCPServerConfig{
		"remote": {Type: "http", URL: "https://example"},
	}}

	out := mergeMCPConfig(lower, higher)
	require.Len(t, out.Servers, 2)
	require.Equal(t, "node", out.Servers["base"].Command)
	require.Equal(t, []string{"echo"}, out.Servers["base"].EnabledTools)
	require.Equal(t, []string{"sum"}, out.Servers["base"].DisabledTools)
	require.Equal(t, 2, out.Servers["base"].ToolTimeoutSeconds)
	require.Equal(t, "https://example", out.Servers["remote"].URL)

	out.Servers["base"] = MCPServerConfig{}
	require.Equal(t, "node", lower.Servers["base"].Command)

	clone := mergeMCPConfig(lower, nil)
	cloneServer := clone.Servers["base"]
	cloneServer.EnabledTools[0] = "changed"
	cloneServer.DisabledTools[0] = "changed"
	clone.Servers["base"] = cloneServer
	require.Equal(t, "echo", lower.Servers["base"].EnabledTools[0])
	require.Equal(t, "sum", lower.Servers["base"].DisabledTools[0])
}

func TestMergeHooksAndCloneHooks(t *testing.T) {
	lower := &HooksConfig{
		PreToolUse:   []HookMatcherEntry{{Matcher: "a", Hooks: []HookDefinition{{Type: "command", Command: "1"}}}},
		PostToolUse:  []HookMatcherEntry{{Matcher: "b", Hooks: []HookDefinition{{Type: "command", Command: "2"}}}},
		SessionStart: []HookMatcherEntry{{Matcher: "p", Hooks: []HookDefinition{{Type: "command", Command: "x"}}}},
	}
	higher := &HooksConfig{
		PreToolUse:   []HookMatcherEntry{{Matcher: "c", Hooks: []HookDefinition{{Type: "command", Command: "3"}}}},
		SessionStart: []HookMatcherEntry{{Matcher: "s", Hooks: []HookDefinition{{Type: "command", Command: "1"}}}},
	}

	out := mergeHooks(lower, higher)
	require.NotNil(t, out)
	// mergeHookEntries concatenates lower + higher
	require.Len(t, out.PreToolUse, 2)
	require.Equal(t, "a", out.PreToolUse[0].Matcher)
	require.Equal(t, "c", out.PreToolUse[1].Matcher)
	require.Len(t, out.PostToolUse, 1)
	require.Equal(t, "b", out.PostToolUse[0].Matcher)
	require.Len(t, out.SessionStart, 2)
	require.Equal(t, "p", out.SessionStart[0].Matcher)
	require.Equal(t, "s", out.SessionStart[1].Matcher)

	// Mutation isolation
	out.PreToolUse[0].Matcher = "changed"
	require.Equal(t, "a", lower.PreToolUse[0].Matcher)

	require.Nil(t, mergeHooks(nil, nil))
	require.NotSame(t, lower, mergeHooks(lower, nil))
	require.NotSame(t, higher, mergeHooks(nil, higher))

	cloned := cloneHooks(lower)
	require.NotNil(t, cloned)
	require.NotSame(t, lower, cloned)
	require.Equal(t, lower.PreToolUse[0].Matcher, cloned.PreToolUse[0].Matcher)
	cloned.PreToolUse[0].Matcher = "z"
	require.Equal(t, "a", lower.PreToolUse[0].Matcher)
}

func TestMergeBashOutput(t *testing.T) {
	lower := &BashOutputConfig{
		SyncThresholdBytes:  ptrInt(10),
		AsyncThresholdBytes: ptrInt(20),
	}
	higher := &BashOutputConfig{
		SyncThresholdBytes: ptrInt(99),
	}
	out := mergeBashOutput(lower, higher)
	require.NotNil(t, out)
	require.Equal(t, 99, *out.SyncThresholdBytes)
	require.Equal(t, 20, *out.AsyncThresholdBytes)

	require.Nil(t, mergeBashOutput(nil, nil))
	require.NotNil(t, mergeBashOutput(lower, nil))
	require.NotNil(t, mergeBashOutput(nil, higher))
}

func ptrInt(v int) *int { return &v }
