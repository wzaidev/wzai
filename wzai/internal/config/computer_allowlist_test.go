package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestComputerAllowlistTOML 验证生产 TOML 字段可解析，且默认空列表不启用新限制。
func TestComputerAllowlistTOML(t *testing.T) {
	assert.Empty(t, DefaultConfig().Computer.Allowlist)

	dir := t.TempDir()
	botPath := filepath.Join(dir, "bot_config.toml")
	modelPath := filepath.Join(dir, "model_config.toml")
	require.NoError(t, os.WriteFile(botPath, []byte(`
[bot]
nickname = "wzai"

[computer]
allowlist = ["cmd", "powershell", "/bin/echo"]
`), 0o644))
	require.NoError(t, writeTOML(modelPath, DefaultModelConfig()))

	cfg, err := NewManagerWithPaths(botPath, modelPath).Load()
	require.NoError(t, err)
	assert.Equal(t, []string{"cmd", "powershell", "/bin/echo"}, cfg.Computer.Allowlist)
}
