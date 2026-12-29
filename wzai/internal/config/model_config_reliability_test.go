package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAPIProviderMergedAPIKeys(t *testing.T) {
	p := APIProvider{
		APIKey:  "  k1 ",
		APIKeys: []string{"", "k2", "k1", " ", "k3", "k2"},
	}
	assert.Equal(t, []string{"k1", "k2", "k3"}, p.MergedAPIKeys())

	p2 := APIProvider{APIKeys: []string{"a", "a"}}
	assert.Equal(t, []string{"a"}, p2.MergedAPIKeys())

	raw, err := json.Marshal(APIProvider{Name: "p", APIKey: "secret-1", APIKeys: []string{"secret-2"}})
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "secret-1")
	assert.NotContains(t, string(raw), "secret-2")
}

func TestAPIProviderValidateWithAPIKeysAndAnthropic(t *testing.T) {
	okp := APIProvider{
		Name: "p", BaseURL: "https://example.test", AuthType: AuthBearer,
		APIKeys: []string{"k1", "k2"},
	}
	require.NoError(t, okp.Validate())

	empty := APIProvider{Name: "p", BaseURL: "https://example.test", AuthType: AuthBearer, APIKeys: []string{"", " "}}
	require.Error(t, empty.Validate())

	noAuth := APIProvider{Name: "p", BaseURL: "https://example.test", AuthType: AuthNone}
	require.NoError(t, noAuth.Validate())

	anth := APIProvider{Name: "a", ClientType: "anthropic", AuthType: AuthHeader, AuthHeaderName: "x-api-key", APIKey: "k"}
	require.NoError(t, anth.Validate(), "anthropic 允许省略 base_url 使用默认地址")
}

func TestApplyModelDefaultsReliabilityFields(t *testing.T) {
	cfg := &ModelConfig{
		APIProviders: []APIProvider{
			{Name: "openai-p", BaseURL: "https://example.test", APIKey: "k"},
			{Name: "anth", ClientType: "anthropic", APIKey: "k"},
		},
		Models: []ModelInfo{{Name: "m", ModelIdentifier: "m", APIProvider: "openai-p"}},
		ModelTaskConfig: ModelTaskConfig{
			Planner: TaskConfig{ModelList: []string{"m"}},
		},
	}
	applyModelDefaults(cfg)
	p := cfg.APIProviders[0]
	assert.Equal(t, "openai", p.ClientType)
	assert.Equal(t, AuthBearer, p.AuthType)
	assert.Equal(t, 60, p.KeyCooldown)
	assert.Equal(t, 60, p.RetryMaxInterval)
	assert.Equal(t, 60, p.StreamIdleTimeout)

	a := cfg.APIProviders[1]
	assert.Equal(t, "https://api.anthropic.com", a.BaseURL)
	assert.Equal(t, AuthHeader, a.AuthType)
	assert.Equal(t, "x-api-key", a.AuthHeaderName)
	assert.Equal(t, "", a.AuthHeaderPrefix)
	assert.Equal(t, 60, a.KeyCooldown)
	assert.Equal(t, 240.0, cfg.ModelTaskConfig.Planner.HardTimeout)
	assert.Equal(t, 0.0, cfg.ModelTaskConfig.Planner.FirstTokenTimeout)
}

func TestLoadModelConfigAPIKeysOnlyAndFirstTokenTimeout(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "model_config.toml")
	content := `
[[api_providers]]
name = "anthropic"
base_url = "https://api.anthropic.com"
api_keys = ["fake-k1", "fake-k2"]
client_type = "anthropic"

[[models]]
model_type = "llm"
model_identifier = "claude-test"
name = "claude-test"
api_provider = "anthropic"

[[models]]
model_type = "llm"
model_identifier = "deepseek-chat"
name = "deepseek-chat"
api_provider = "anthropic"

[model_task_config.replyer]
model_list = ["claude-test"]
first_token_timeout = 1.5
`
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	cfg, err := loadModelConfig(path)
	require.NoError(t, err)
	p, ok := cfg.Provider("anthropic")
	require.True(t, ok)
	assert.Equal(t, []string{"fake-k1", "fake-k2"}, p.MergedAPIKeys())
	assert.Equal(t, 60, p.KeyCooldown)
	assert.Equal(t, AuthHeader, p.AuthType)
	assert.Equal(t, "x-api-key", p.AuthHeaderName)
	assert.Equal(t, 1.5, cfg.ModelTaskConfig.Replyer.FirstTokenTimeout)
}

func TestDefaultModelConfigReliabilityDefaults(t *testing.T) {
	cfg := DefaultModelConfig()
	require.NotEmpty(t, cfg.APIProviders)
	p := cfg.APIProviders[0]
	assert.Equal(t, 60, p.KeyCooldown)
	assert.Equal(t, 60, p.RetryMaxInterval)
	assert.Equal(t, 60, p.StreamIdleTimeout)
	require.NoError(t, cfg.Validate())
}

func TestAPIProviderJSONDoesNotExposeKeys(t *testing.T) {
	p := APIProvider{Name: "p", APIKey: "super-secret", APIKeys: []string{"another-secret"}}
	raw, err := json.Marshal(p)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "super-secret")
	assert.NotContains(t, string(raw), "another-secret")
}
