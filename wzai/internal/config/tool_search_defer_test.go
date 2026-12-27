package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestToolSearchDeferTOML 验证 nil/显式空名单/显式核心工具三种配置语义。
func TestToolSearchDeferTOML(t *testing.T) {
	defaultCfg := DefaultConfig()
	require.Nil(t, defaultCfg.Tools.ToolSearch.Defer, "未配置名单必须保持 nil（curated 默认）")

	dir := t.TempDir()
	botPath := filepath.Join(dir, "bot_config.toml")
	modelPath := filepath.Join(dir, "model_config.toml")
	require.NoError(t, os.WriteFile(botPath, []byte(`
[bot]
nickname = "wzai"

[tools.tool_search]
defer = ["note_add", "", "tool_search"]
`), 0o644))
	require.NoError(t, writeTOML(modelPath, DefaultModelConfig()))
	cfg, err := NewManagerWithPaths(botPath, modelPath).Load()
	require.NoError(t, err)
	assert.Equal(t, []string{"note_add"}, cfg.Tools.ToolSearch.Defer,
		"空白项与 deferred 桥接名必须移除，显式名单保留")

	emptyPath := filepath.Join(dir, "empty.toml")
	require.NoError(t, os.WriteFile(emptyPath, []byte(`
[bot]
nickname = "wzai"

[tools.tool_search]
defer = []
`), 0o644))
	require.NoError(t, writeTOML(modelPath, DefaultModelConfig()))
	cfg, err = NewManagerWithPaths(emptyPath, modelPath).Load()
	require.NoError(t, err)
	require.NotNil(t, cfg.Tools.ToolSearch.Defer)
	assert.Empty(t, cfg.Tools.ToolSearch.Defer, "defer=[] 必须保留为显式空名单")
}
