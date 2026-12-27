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
// 根模板与 human 模板都从仓库根相对定位；wzai 模块测试与根模块测试都落在同一份根模板上。
func TestConfigTemplatesLoad(t *testing.T) {
	root := repositoryRootForTemplates(t)
	paths := []string{
		filepath.Join(root, "config", "bot_config.toml"),
		filepath.Join(root, "wzai", "human", "config", "bot_config.toml"),
	}
	for _, botPath := range paths {
		t.Run(filepath.ToSlash(filepath.Join(filepath.Base(filepath.Dir(filepath.Dir(botPath))), filepath.Base(botPath))), func(t *testing.T) {
			dir := t.TempDir()
			modelPath := filepath.Join(dir, "model_config.toml")
			require.NoError(t, writeTOML(modelPath, DefaultModelConfig()))
			cfg, err := NewManagerWithPaths(botPath, modelPath).Load()
			require.NoError(t, err)
			assert.False(t, cfg.Agent.Enabled, "出厂模板的 ACP Agent 必须保持默认关闭")
			assert.False(t, cfg.Computer.Enabled, "出厂模板的电脑沙盒必须保持默认关闭")
			require.Nil(t, cfg.Tools.ToolSearch.Defer, "出厂模板不得把 defer 写成显式空名单")

			// 单独钉住表归属：若 [agent] 标头缺失，enabled/command 等会落进
			// capabilities，结构体解码可能因默认值相同而看不出来。
			data, err := os.ReadFile(botPath)
			require.NoError(t, err)
			var raw map[string]any
			require.NoError(t, toml.Unmarshal(data, &raw))
			require.Contains(t, raw, "agent", "模板必须显式声明 [agent] 表")
			capabilities, ok := raw["capabilities"].(map[string]any)
			require.True(t, ok)
			assert.NotContains(t, capabilities, "enabled", "Agent 字段不得落进 capabilities 表")
			assert.NotContains(t, capabilities, "command", "Agent 字段不得落进 capabilities 表")
		})
	}
}

// repositoryRootForTemplates 从模块内测试目录向上定位同时含根模板和 human 模板的仓库根。
func repositoryRootForTemplates(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	require.NoError(t, err)
	for i := 0; i < 8; i++ {
		rootTemplate := filepath.Join(dir, "config", "bot_config.toml")
		humanTemplate := filepath.Join(dir, "wzai", "human", "config", "bot_config.toml")
		if _, err := os.Stat(rootTemplate); err == nil {
			if _, err := os.Stat(humanTemplate); err == nil {
				return dir
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	t.Fatalf("未能从测试工作目录定位配置模板仓库根")
	return ""
}
