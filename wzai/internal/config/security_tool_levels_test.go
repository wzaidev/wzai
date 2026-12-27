package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// insertSecurityToolLevels 在默认配置的 [security.tool_levels] 区块里插入覆盖键。
// 直接追加 [security] 或子表会撞上默认生成的空区块，因此这里插入到子表头下一行。
func insertSecurityToolLevels(t *testing.T, path, text string) {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	content := string(data)
	marker := "[security.tool_levels]\n"
	require.Contains(t, content, marker, "默认配置必须包含 [security.tool_levels] 区块")
	content = strings.Replace(content, marker, marker+text+"\n", 1)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

// TestSecurityToolLevelsParseAndNormalize 验证 TOML map 能装载、级别归一化。
func TestSecurityToolLevelsParseAndNormalize(t *testing.T) {
	dir := t.TempDir()
	botPath := filepath.Join(dir, "bot_config.toml")
	modelPath := filepath.Join(dir, "model_config.toml")
	require.NoError(t, writeTOML(botPath, DefaultConfig()))
	require.NoError(t, writeTOML(modelPath, DefaultModelConfig()))

	insertSecurityToolLevels(t, botPath,
		`"server_a__reply" = "ADMIN"`+"\n"+`"note_add" = " operator "`)

	m := NewManagerWithPaths(botPath, modelPath)
	cfg, err := m.Load()
	require.NoError(t, err)
	assert.Equal(t, "admin", cfg.Security.ToolLevels["server_a__reply"])
	assert.Equal(t, "operator", cfg.Security.ToolLevels["note_add"])
}

// TestSecurityToolLevelsRejectInvalidLevel 验证坏级别在启动前失败，不静默变成 open。
func TestSecurityToolLevelsRejectInvalidLevel(t *testing.T) {
	dir := t.TempDir()
	botPath := filepath.Join(dir, "bot_config.toml")
	modelPath := filepath.Join(dir, "model_config.toml")
	require.NoError(t, writeTOML(botPath, DefaultConfig()))
	require.NoError(t, writeTOML(modelPath, DefaultModelConfig()))

	insertSecurityToolLevels(t, botPath, `"server_a__reply" = "superuser"`)

	m := NewManagerWithPaths(botPath, modelPath)
	_, err := m.Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "security.tool_levels")
}
