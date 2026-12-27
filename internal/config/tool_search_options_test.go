package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestToolSearchOptionsTOML 验证 enabled/limit/listing 字段能解析、归一化并容错。
func TestToolSearchOptionsTOML(t *testing.T) {
	defaults := DefaultToolSearchConfig()
	assert.Equal(t, "auto", defaults.Enabled)
	assert.Equal(t, 5, defaults.SearchDefaultLimit)
	assert.Equal(t, 25, defaults.MaxSearchLimit)
	assert.Equal(t, "auto", defaults.Listing)
	assert.Equal(t, 4000, defaults.ListingMaxTokens)
	assert.Equal(t, 5.0, defaults.ThresholdPct)

	dir := t.TempDir()
	botPath := filepath.Join(dir, "bot_config.toml")
	modelPath := filepath.Join(dir, "model_config.toml")
	require.NoError(t, os.WriteFile(botPath, []byte(`
[bot]
nickname = "wzai"

[tools.tool_search]
enabled = "on"
search_default_limit = 2
max_search_limit = 3
listing = "on"
listing_max_tokens = 4000
threshold_pct = 1.5
defer = ["wait"]
`), 0o644))
	require.NoError(t, writeTOML(modelPath, DefaultModelConfig()))
	cfg, err := NewManagerWithPaths(botPath, modelPath).Load()
	require.NoError(t, err)
	assert.Equal(t, "on", cfg.Tools.ToolSearch.Enabled)
	assert.Equal(t, 2, cfg.Tools.ToolSearch.SearchDefaultLimit)
	assert.Equal(t, 3, cfg.Tools.ToolSearch.MaxSearchLimit)
	assert.Equal(t, "on", cfg.Tools.ToolSearch.Listing)
	assert.Equal(t, 4000, cfg.Tools.ToolSearch.ListingMaxTokens)
	assert.Equal(t, 1.5, cfg.Tools.ToolSearch.ThresholdPct)
	assert.Equal(t, []string{"wait"}, cfg.Tools.ToolSearch.Defer)

	// 配置 typo 不应破坏 agent：enabled/listing 回 auto，limit 夹回有效边界。
	require.NoError(t, os.WriteFile(botPath, []byte(`
[bot]
nickname = "wzai"

[tools.tool_search]
enabled = "maybe"
search_default_limit = 999
max_search_limit = 0
listing = "sometimes"
listing_max_tokens = 1
threshold_pct = -1
`), 0o644))
	cfg, err = NewManagerWithPaths(botPath, modelPath).Load()
	require.NoError(t, err)
	assert.Equal(t, "auto", cfg.Tools.ToolSearch.Enabled)
	assert.Equal(t, 25, cfg.Tools.ToolSearch.SearchDefaultLimit)
	assert.Equal(t, 25, cfg.Tools.ToolSearch.MaxSearchLimit)
	assert.Equal(t, "auto", cfg.Tools.ToolSearch.Listing)
	assert.Equal(t, 4000, cfg.Tools.ToolSearch.ListingMaxTokens)
	assert.Equal(t, 5.0, cfg.Tools.ToolSearch.ThresholdPct)
}
