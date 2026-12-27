package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/pelletier/go-toml/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestConfigTemplatesLoad 验证出厂模板是真实可装载的配置，而不是只有文本展示。
// 统一模板位于仓库根的 templates/wzai/ 下，wzai 模块与根镜像模块都从仓库根自动定位。
func TestConfigTemplatesLoad(t *testing.T) {
	root := repositoryRootForTemplates(t)
	botPath := filepath.Join(root, "templates", "wzai", "bot_config.toml")

	t.Run("templates/wzai", func(t *testing.T) {
		dir := t.TempDir()
		modelPath := filepath.Join(dir, "model_config.toml")
		require.NoError(t, writeTOML(modelPath, DefaultModelConfig()))
		cfg, err := NewManagerWithPaths(botPath, modelPath).Load()
		require.NoError(t, err)
		assert.False(t, cfg.Agent.Enabled, "出厂模板的 ACP Agent 必须保持默认关闭")
		assert.False(t, cfg.Computer.Enabled, "出厂模板的电脑沙箱必须保持默认关闭")
		require.Nil(t, cfg.Tools.ToolSearch.Defer, "出厂模板不得把 defer 写成显式空数组")
		assert.Equal(t, DatabaseTypeSQLite, cfg.Database.Type, "出厂模板默认使用 SQLite")
		assert.Equal(t, "data/wzai.db", cfg.Database.SQLitePath)

		// 模板里已经有完整的 [agent] 段；enabled/command 等字段由默认值提供，
		// capabilities 结构保持与默认值相同，这里只校验关键约束。
		data, err := os.ReadFile(botPath)
		require.NoError(t, err)
		var raw map[string]any
		require.NoError(t, toml.Unmarshal(data, &raw))
		require.Contains(t, raw, "agent", "模板必须显式包含 [agent] 段")
		capabilities, ok := raw["capabilities"].(map[string]any)
		require.True(t, ok)
		assert.NotContains(t, capabilities, "enabled", "Agent 字段不能放在 capabilities 里")
		assert.NotContains(t, capabilities, "command", "Agent 字段不能放在 capabilities 里")

		// 统一模型模板同样必须存在且可解析。
		modelTemplate := filepath.Join(root, "templates", "wzai", "model_config.toml")
		modelData, err := os.ReadFile(modelTemplate)
		require.NoError(t, err)
		var rawModel map[string]any
		require.NoError(t, toml.Unmarshal(modelData, &rawModel))
		assert.Contains(t, rawModel, "api_providers")
		assert.Contains(t, rawModel, "models")
	})
}

// repositoryRootForTemplates 从测试工作目录向上定位包含统一模板的仓库根。
func repositoryRootForTemplates(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	require.NoError(t, err)
	for i := 0; i < 8; i++ {
		template := filepath.Join(dir, "templates", "wzai", "bot_config.toml")
		if _, err := os.Stat(template); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	t.Fatalf("未能从测试工作目录定位统一模板仓库根")
	return ""
}
