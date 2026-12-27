package config

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func loadAgentTestConfig(t *testing.T, mutate func(*Config)) (*Config, error) {
	t.Helper()
	dir := t.TempDir()
	botPath := filepath.Join(dir, "bot_config.toml")
	modelPath := filepath.Join(dir, "model_config.toml")
	require.NoError(t, writeTOML(modelPath, DefaultModelConfig()))
	cfg := DefaultConfig()
	if mutate != nil {
		mutate(cfg)
	}
	require.NoError(t, writeTOML(botPath, cfg))
	return NewManagerWithPaths(botPath, modelPath).Load()
}

func TestAgentConfigLoadNormalizesAndMapsLegacy(t *testing.T) {
	// 默认配置加载后仍保持新字段默认值。
	cfg, err := loadAgentTestConfig(t, nil)
	require.NoError(t, err)
	assert.Equal(t, DefaultAgentConfig(), cfg.Agent)

	// 旧别名在加载阶段归一化为规范值。
	cfg, err = loadAgentTestConfig(t, func(c *Config) {
		c.Agent.ACPPermissionPolicy = " ask "
	})
	require.NoError(t, err)
	assert.Equal(t, PermissionPolicyApprovalRequired, cfg.Agent.ACPPermissionPolicy)

	cfg, err = loadAgentTestConfig(t, func(c *Config) {
		c.Agent.ACPPermissionPolicy = "auto"
	})
	require.NoError(t, err)
	assert.Equal(t, PermissionPolicyAutoAcceptEdits, cfg.Agent.ACPPermissionPolicy)

	cfg, err = loadAgentTestConfig(t, func(c *Config) {
		c.Agent.ACPPermissionPolicy = "always_allow"
	})
	require.NoError(t, err)
	assert.Equal(t, PermissionPolicyFullAccess, cfg.Agent.ACPPermissionPolicy)

	// 旧版字段在对应新字段为空 / 默认值时回退。
	cfg, err = loadAgentTestConfig(t, func(c *Config) {
		c.Agent.Command = "legacy-acp"
		c.Agent.WorkDir = "/tmp/legacy"
		c.Agent.Args = []string{"--profile", "acp"}
		c.Agent.Env = map[string]string{"LEGACY": "1"}
	})
	require.NoError(t, err)
	assert.Equal(t, "legacy-acp", cfg.Agent.ACPCommand)
	assert.Equal(t, "/tmp/legacy", cfg.Agent.ACPCwd)
	assert.Equal(t, []string{"--profile", "acp"}, cfg.Agent.ACPArgs)
	assert.Equal(t, map[string]string{"LEGACY": "1"}, cfg.Agent.ACPEnv)
}

func TestAgentConfigLoadRejectsInvalid(t *testing.T) {
	cases := []struct {
		name  string
		fn    func(*Config)
		field string
	}{
		{"session_scope", func(c *Config) { c.Agent.SessionScope = "bogus" }, "session_scope"},
		{"max_chat_sessions_zero", func(c *Config) { c.Agent.MaxChatSessions = 0 }, "max_chat_sessions"},
		{"max_chat_sessions_65", func(c *Config) { c.Agent.MaxChatSessions = 65 }, "max_chat_sessions"},
		{"max_concurrent_turns_zero", func(c *Config) { c.Agent.MaxConcurrentTurns = 0 }, "max_concurrent_turns"},
		{"max_concurrent_turns_17", func(c *Config) { c.Agent.MaxConcurrentTurns = 17 }, "max_concurrent_turns"},
		{"connection", func(c *Config) { c.Agent.Connection = "bad" }, "connection"},
		{"mcp_port", func(c *Config) { c.Agent.MCPPort = 70000 }, "mcp_port"},
		{"acp_timeout_zero", func(c *Config) { c.Agent.ACPTimeout = 0 }, "acp_timeout"},
		{"acp_timeout_negative", func(c *Config) { c.Agent.ACPTimeout = -5 }, "acp_timeout"},
		{"turn_timeout_negative", func(c *Config) { c.Agent.ACPTurnTimeout = -1 }, "acp_turn_timeout"},
		{"idle_timeout_negative", func(c *Config) { c.Agent.ACPIdleTimeout = -1 }, "acp_idle_timeout"},
		{"approval_timeout_negative", func(c *Config) { c.Agent.ACPApprovalTimeout = -1 }, "acp_approval_timeout"},
		{"policy_unknown", func(c *Config) { c.Agent.ACPPermissionPolicy = "yolo" }, "acp_permission_policy"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadAgentTestConfig(t, tc.fn)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.field)
		})
	}
}
