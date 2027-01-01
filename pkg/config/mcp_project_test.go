package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// 票 03：项目级 .mcp.json 加载。官方标准形 {"mcpServers": {...}} 与插件
// flat form {"server": {...}} 双兼容；缺文件返回空 map 不报错；坏条目报错。
func TestLoadProjectMCPStandardForm(t *testing.T) {
	dir := t.TempDir()
	data := `{"mcpServers":{"fs":{"type":"stdio","command":"npx","args":["-y","mcp-fs"]},"api":{"type":"http","url":"https://api.example","headers":{"Authorization":"Bearer x"}}}}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".mcp.json"), []byte(data), 0o644))

	servers, err := LoadProjectMCP(dir)
	require.NoError(t, err)
	require.Len(t, servers, 2)
	require.Equal(t, "npx", servers["fs"].Command)
	require.Equal(t, []string{"-y", "mcp-fs"}, servers["fs"].Args)
	require.Equal(t, "https://api.example", servers["api"].URL)
	require.Equal(t, "Bearer x", servers["api"].Headers["Authorization"])
}

func TestLoadProjectMCPFlatForm(t *testing.T) {
	dir := t.TempDir()
	data := `{"local":{"type":"stdio","command":"uvx","args":["mcp-local"]}}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".mcp.json"), []byte(data), 0o644))

	servers, err := LoadProjectMCP(dir)
	require.NoError(t, err)
	require.Len(t, servers, 1)
	require.Equal(t, "uvx", servers["local"].Command)
}

func TestLoadProjectMCPMissingFile(t *testing.T) {
	servers, err := LoadProjectMCP(t.TempDir())
	require.NoError(t, err)
	require.Empty(t, servers)
}

func TestLoadProjectMCPEmptyWorkdir(t *testing.T) {
	servers, err := LoadProjectMCP("")
	require.NoError(t, err)
	require.Empty(t, servers)
}

func TestLoadProjectMCPRejectsBadEntry(t *testing.T) {
	dir := t.TempDir()
	data := `{"mcpServers":{"bad":{"type":"stdio"}}}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".mcp.json"), []byte(data), 0o644))

	_, err := LoadProjectMCP(dir)
	require.Error(t, err)
	require.Contains(t, err.Error(), "command is required")
}

func TestLoadProjectMCPRejectsUnknownType(t *testing.T) {
	dir := t.TempDir()
	data := `{"mcpServers":{"weird":{"type":"websocket","url":"wss://x"}}}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".mcp.json"), []byte(data), 0o644))

	_, err := LoadProjectMCP(dir)
	require.Error(t, err)
	require.Contains(t, err.Error(), "not supported")
}

func TestLoadProjectMCPRejectsBadJSON(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".mcp.json"), []byte("{nope"), 0o644))

	_, err := LoadProjectMCP(dir)
	require.Error(t, err)
}
