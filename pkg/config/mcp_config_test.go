package config

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateSettingsRejectsLegacyMCPServers(t *testing.T) {
	settings := GetDefaultSettings()
	settings.Model = "dummy"
	settings.LegacyMCPServers = []string{"stdio://old"}

	err := settings.Validate()
	require.Error(t, err)
	require.Contains(t, err.Error(), "deprecated")
}

func TestValidateSettingsMCPMissingFields(t *testing.T) {
	settings := GetDefaultSettings()
	settings.Model = "dummy"
	settings.MCP = &MCPConfig{Servers: map[string]MCPServerConfig{
		"http":  {Type: "http"},
		"stdio": {Type: "stdio"},
	}}

	err := settings.Validate()
	require.Error(t, err)
	require.Contains(t, err.Error(), "command is required")
	require.Contains(t, err.Error(), "url is required")
}

func TestValidateSettingsMCPHappyPath(t *testing.T) {
	settings := GetDefaultSettings()
	settings.Model = "dummy"
	settings.MCP = &MCPConfig{Servers: map[string]MCPServerConfig{
		"api": {
			Type:               "http",
			URL:                "https://api.example",
			Headers:            map[string]string{"Authorization": "Bearer x"},
			TimeoutSeconds:     2,
			EnabledTools:       []string{"tool_a"},
			DisabledTools:      []string{"tool_b"},
			ToolTimeoutSeconds: 3,
		},
	}}

	require.NoError(t, settings.Validate())
}

func TestValidateSettingsMCPHeaderAndTimeoutErrors(t *testing.T) {
	settings := GetDefaultSettings()
	settings.Model = "dummy"
	settings.MCP = &MCPConfig{Servers: map[string]MCPServerConfig{
		"bad": {
			Type:               "http",
			URL:                "https://example",
			TimeoutSeconds:     -1,
			ToolTimeoutSeconds: -1,
			Headers:            map[string]string{"": "value"},
			EnabledTools:       []string{"echo", "", "echo"},
			DisabledTools:      []string{"sum", "   ", "sum"},
		},
	}}

	err := settings.Validate()
	require.Error(t, err)
	require.Contains(t, err.Error(), "timeoutSeconds")
	require.Contains(t, err.Error(), "toolTimeoutSeconds")
	require.Contains(t, err.Error(), "headers")
	require.Contains(t, err.Error(), "enabledTools")
	require.Contains(t, err.Error(), "disabledTools")
}

// MCPServerConfig.Deferred（票11）是宿主按 server 粒度做工具瘦身的配置入口，
// 落盘格式锁定为 "deferred"：true 显式序列化，false 走 omitempty 缺省——
// 未标记的存量配置文件字节不变。
func TestMCPServerConfigDeferredJSONRoundTrip(t *testing.T) {
	data, err := json.Marshal(MCPServerConfig{Type: "stdio", Command: "stub", Deferred: true})
	require.NoError(t, err)
	require.True(t, strings.Contains(string(data), `"deferred":true`))

	data, err = json.Marshal(MCPServerConfig{Type: "stdio", Command: "stub"})
	require.NoError(t, err)
	require.False(t, strings.Contains(string(data), "deferred"))

	var cfg MCPServerConfig
	require.NoError(t, json.Unmarshal([]byte(`{"type":"stdio","command":"stub","deferred":true}`), &cfg))
	require.True(t, cfg.Deferred)
}
