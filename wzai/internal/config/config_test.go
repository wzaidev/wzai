package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestLoadCreatesDefaults 验证配置文件缺失时会写入默认配置并成功载入。
func TestLoadCreatesDefaults(t *testing.T) {
	dir := t.TempDir()
	botPath := filepath.Join(dir, "bot_config.toml")
	modelPath := filepath.Join(dir, "model_config.toml")
	m := NewManagerWithPaths(botPath, modelPath)

	cfg, err := m.Load()
	require.NoError(t, err)
	require.Equal(t, "麦麦", cfg.Bot.Nickname)
	require.FileExists(t, botPath)
	require.FileExists(t, modelPath)

	modelCfg := m.ModelConfig()
	require.NotEmpty(t, modelCfg.APIProviders)
	require.NotEmpty(t, modelCfg.Models)
	require.NoError(t, modelCfg.Validate())
}

// TestLoadRoundTrip 验证写回后再次载入的配置保持一致。
func TestLoadRoundTrip(t *testing.T) {
	dir := t.TempDir()
	botPath := filepath.Join(dir, "bot_config.toml")
	modelPath := filepath.Join(dir, "model_config.toml")
	m := NewManagerWithPaths(botPath, modelPath)
	cfg, err := m.Load()
	require.NoError(t, err)

	cfg.Bot.Nickname = "测试昵称"
	cfg.Chat.MaxContextSize = 42
	require.NoError(t, m.Save(cfg))

	m2 := NewManagerWithPaths(botPath, modelPath)
	got, err := m2.Load()
	require.NoError(t, err)
	require.Equal(t, "测试昵称", got.Bot.Nickname)
	require.Equal(t, 42, got.Chat.MaxContextSize)
}

// TestValidateRejectsBadDebounceMode 验证非法去抖模式会被拒绝。
func TestValidateRejectsBadDebounceMode(t *testing.T) {
	dir := t.TempDir()
	botPath := filepath.Join(dir, "bot_config.toml")
	modelPath := filepath.Join(dir, "model_config.toml")
	cfg := DefaultConfig()
	cfg.Chat.ReplyTiming.MessageDebounceMode = "invalid"
	require.NoError(t, writeTOML(botPath, cfg))
	require.NoError(t, writeTOML(modelPath, DefaultModelConfig()))

	m := NewManagerWithPaths(botPath, modelPath)
	_, err := m.Load()
	require.Error(t, err)
	require.Contains(t, err.Error(), "message_debounce_mode")
}

// TestModelResolveFallback 验证任务模型为空时回退到 utils 再回退到任一 llm。
func TestModelResolveFallback(t *testing.T) {
	cfg := DefaultModelConfig()
	models := cfg.Resolve("vlm")
	require.NotEmpty(t, models)

	cfg.ModelTaskConfig.Utils.ModelList = nil
	models = cfg.Resolve("vlm")
	require.NotEmpty(t, models)
	require.Equal(t, "llm", models[0].ModelType)
}

// TestActivePersonality 验证人格选择与回退逻辑。
func TestActivePersonality(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Personality.Personality = "默认人格"
	p := cfg.ActivePersonality()
	require.Equal(t, "默认人格", p.Personality)

	cfg.Personality.Profiles = []PersonalityProfile{{Name: "a", Personality: "A 人格"}, {Name: "b", Personality: "B 人格"}}
	cfg.Personality.SelectedProfile = "b"
	p = cfg.ActivePersonality()
	require.Equal(t, "B 人格", p.Personality)
}

// TestWriteTOMLIsReadable 验证默认配置能被标准 TOML 解析。
func TestWriteTOMLIsReadable(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bot_config.toml")
	require.NoError(t, writeTOML(path, DefaultConfig()))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(data), "[bot]")
	require.Contains(t, string(data), "nickname")
}
