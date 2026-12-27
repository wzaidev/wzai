package agent

// 本文件对应 MaiBot v1.5.0 src/agent/config.py 的移植回归测试：
//   1. 默认值、旧版字段回退、权限策略别名归一化；
//   2. pydantic 字段约束（范围 / 有限数 / 枚举 / 策略）校验；
//   3. 会话隔离粒度、并发回合上限、远端工作目录、Desktop 桥接文件路径派生规则。

import (
	"math"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
)

func TestAgentConfigDefaultsNormalizeAndPolicyAliases(t *testing.T) {
	// ---- ① 默认值与 Python 版字段一致 ----
	def := config.DefaultAgentConfig()
	assert.False(t, def.Enabled)
	assert.Equal(t, []string{}, def.AllowUsers)
	assert.Equal(t, []string{}, def.AllowGroups)
	assert.Equal(t, "per_chat", def.SessionScope)
	assert.Equal(t, 8, def.MaxChatSessions)
	assert.Equal(t, 1, def.MaxConcurrentTurns)
	assert.False(t, def.PlannerEnabled)
	assert.Equal(t, []string{}, def.PlannerSessions)
	assert.Equal(t, "dsh", def.Connection)
	assert.Equal(t, "", def.DesktopManifest)
	assert.Equal(t, "dsh", def.ACPCommand)
	assert.Equal(t, []string{}, def.ACPArgs)
	assert.Equal(t, "", def.ACPCwd)
	assert.Equal(t, "", def.ACPRemoteCwd)
	assert.Equal(t, 0, def.MCPPort)
	assert.Equal(t, map[string]string{}, def.ACPEnv)
	assert.Equal(t, "", def.ACPModel)
	assert.Equal(t, 60.0, def.ACPTimeout)
	assert.Equal(t, 600.0, def.ACPTurnTimeout)
	assert.Equal(t, 0.0, def.ACPIdleTimeout)
	assert.Equal(t, 1800.0, def.ACPApprovalTimeout)
	assert.Equal(t, "full_access", def.ACPPermissionPolicy)
	require.NoError(t, ValidateAgentConfig(def))

	// ---- ② 程序化构造的旧版配置回退到新字段并补齐默认 ----
	legacy := config.AgentConfig{
		Enabled:        true,
		Command:        "legacy-acp",
		Args:           []string{"--profile", "acp"},
		WorkDir:        "/tmp/legacy-workspace",
		Env:            map[string]string{"LEGACY": "1"},
		TimeoutSeconds: 5,
	}
	got := NormalizeAgentConfig(legacy)
	assert.True(t, got.Enabled)
	assert.Equal(t, "legacy-acp", got.ACPCommand)
	assert.Equal(t, []string{"--profile", "acp"}, got.ACPArgs)
	assert.Equal(t, "/tmp/legacy-workspace", got.ACPCwd)
	assert.Equal(t, map[string]string{"LEGACY": "1"}, got.ACPEnv)
	assert.Equal(t, 5.0, got.ACPTimeout)
	assert.Equal(t, "per_chat", got.SessionScope)
	assert.Equal(t, "dsh", got.Connection)
	assert.Equal(t, 8, got.MaxChatSessions)
	assert.Equal(t, 1, got.MaxConcurrentTurns)
	assert.Equal(t, "full_access", got.ACPPermissionPolicy)
	assert.Equal(t, []string{}, got.AllowUsers)
	assert.Equal(t, []string{}, got.AllowGroups)
	assert.Equal(t, []string{}, got.PlannerSessions)
	// 不得篡改旧字段本身。
	assert.Equal(t, "legacy-acp", got.Command)
	assert.Equal(t, 5.0, got.TimeoutSeconds)
	require.NoError(t, ValidateAgentConfig(got))

	// ---- ③ 新字段优先于旧版兼容字段 ----
	both := config.DefaultAgentConfig()
	both.Command = "legacy"
	both.Args = []string{"legacy-arg"}
	both.WorkDir = "legacy-dir"
	both.Env = map[string]string{"OLD": "1"}
	both.TimeoutSeconds = 7
	both.ACPCommand = "new-acp"
	both.ACPArgs = []string{"new-arg"}
	both.ACPCwd = "new-dir"
	both.ACPEnv = map[string]string{"NEW": "1"}
	both.ACPTimeout = 42
	got = NormalizeAgentConfig(both)
	assert.Equal(t, "new-acp", got.ACPCommand)
	assert.Equal(t, []string{"new-arg"}, got.ACPArgs)
	assert.Equal(t, "new-dir", got.ACPCwd)
	assert.Equal(t, map[string]string{"NEW": "1"}, got.ACPEnv)
	assert.Equal(t, 42.0, got.ACPTimeout)

	// ---- ④ 权限策略别名归一化（trim + 小写），未知值原样保留 ----
	cases := map[string]string{
		"approval_required": "approval_required",
		"approval-required": "approval_required",
		"ASK":               "approval_required",
		"auto_accept_edits": "auto_accept_edits",
		"auto-accept-edits": "auto_accept_edits",
		" auto ":            "auto_accept_edits",
		"full_access":       "full_access",
		"full-access":       "full_access",
		"always_allow":      "full_access",
		"allow":             "full_access",
	}
	for input, want := range cases {
		assert.Equal(t, want, NormalizeAgentPermissionPolicy(input), "input=%q", input)
		cfg := config.DefaultAgentConfig()
		cfg.ACPPermissionPolicy = input
		normalized := NormalizeAgentConfig(cfg)
		assert.Equal(t, want, normalized.ACPPermissionPolicy, "input=%q", input)
		assert.NoError(t, ValidateAgentConfig(normalized), "input=%q", input)
	}
	assert.Equal(t, "bogus", NormalizeAgentPermissionPolicy("bogus"))
	assert.Equal(t, "", NormalizeAgentPermissionPolicy(""))
	cfg := config.DefaultAgentConfig()
	cfg.ACPPermissionPolicy = ""
	assert.Equal(t, "full_access", NormalizeAgentConfig(cfg).ACPPermissionPolicy)
}

func TestAgentConfigValidationConstraints(t *testing.T) {
	mutate := func(fn func(*config.AgentConfig)) config.AgentConfig {
		cfg := config.DefaultAgentConfig()
		fn(&cfg)
		return cfg
	}
	// 合法边界可通过。
	valid := []func(*config.AgentConfig){
		func(c *config.AgentConfig) { c.SessionScope = "shared" },
		func(c *config.AgentConfig) { c.MaxChatSessions = 1 },
		func(c *config.AgentConfig) { c.MaxChatSessions = 64 },
		func(c *config.AgentConfig) { c.MaxConcurrentTurns = 1 },
		func(c *config.AgentConfig) { c.MaxConcurrentTurns = 16 },
		func(c *config.AgentConfig) { c.Connection = "dsh_desktop" },
		func(c *config.AgentConfig) { c.Connection = "custom" },
		func(c *config.AgentConfig) { c.MCPPort = 0 },
		func(c *config.AgentConfig) { c.MCPPort = 65535 },
		func(c *config.AgentConfig) { c.ACPTimeout = 0.001 },
		func(c *config.AgentConfig) { c.ACPTurnTimeout = 0 },
		func(c *config.AgentConfig) { c.ACPIdleTimeout = 0 },
		func(c *config.AgentConfig) { c.ACPApprovalTimeout = 0 },
		func(c *config.AgentConfig) { c.ACPPermissionPolicy = "approval_required" },
		func(c *config.AgentConfig) { c.ACPPermissionPolicy = "auto_accept_edits" },
	}
	for i, fn := range valid {
		assert.NoError(t, ValidateAgentConfig(mutate(fn)), "valid case %d", i)
	}

	// 非法值按 pydantic 约束拒绝。
	invalid := []struct {
		name  string
		fn    func(*config.AgentConfig)
		field string
	}{
		{"session_scope_empty", func(c *config.AgentConfig) { c.SessionScope = "" }, "session_scope"},
		{"session_scope_bad", func(c *config.AgentConfig) { c.SessionScope = "global" }, "session_scope"},
		{"max_chat_sessions_zero", func(c *config.AgentConfig) { c.MaxChatSessions = 0 }, "max_chat_sessions"},
		{"max_chat_sessions_negative", func(c *config.AgentConfig) { c.MaxChatSessions = -1 }, "max_chat_sessions"},
		{"max_chat_sessions_65", func(c *config.AgentConfig) { c.MaxChatSessions = 65 }, "max_chat_sessions"},
		{"max_concurrent_zero", func(c *config.AgentConfig) { c.MaxConcurrentTurns = 0 }, "max_concurrent_turns"},
		{"max_concurrent_17", func(c *config.AgentConfig) { c.MaxConcurrentTurns = 17 }, "max_concurrent_turns"},
		{"connection_empty", func(c *config.AgentConfig) { c.Connection = "" }, "connection"},
		{"connection_bad", func(c *config.AgentConfig) { c.Connection = "ssh" }, "connection"},
		{"mcp_port_negative", func(c *config.AgentConfig) { c.MCPPort = -1 }, "mcp_port"},
		{"mcp_port_65536", func(c *config.AgentConfig) { c.MCPPort = 65536 }, "mcp_port"},
		{"acp_timeout_zero", func(c *config.AgentConfig) { c.ACPTimeout = 0 }, "acp_timeout"},
		{"acp_timeout_negative", func(c *config.AgentConfig) { c.ACPTimeout = -1 }, "acp_timeout"},
		{"acp_timeout_nan", func(c *config.AgentConfig) { c.ACPTimeout = math.NaN() }, "acp_timeout"},
		{"acp_timeout_inf", func(c *config.AgentConfig) { c.ACPTimeout = math.Inf(1) }, "acp_timeout"},
		{"turn_timeout_negative", func(c *config.AgentConfig) { c.ACPTurnTimeout = -0.5 }, "acp_turn_timeout"},
		{"turn_timeout_nan", func(c *config.AgentConfig) { c.ACPTurnTimeout = math.NaN() }, "acp_turn_timeout"},
		{"turn_timeout_inf", func(c *config.AgentConfig) { c.ACPTurnTimeout = math.Inf(1) }, "acp_turn_timeout"},
		{"idle_timeout_negative", func(c *config.AgentConfig) { c.ACPIdleTimeout = -1 }, "acp_idle_timeout"},
		{"idle_timeout_nan", func(c *config.AgentConfig) { c.ACPIdleTimeout = math.NaN() }, "acp_idle_timeout"},
		{"idle_timeout_inf", func(c *config.AgentConfig) { c.ACPIdleTimeout = math.Inf(1) }, "acp_idle_timeout"},
		{"approval_timeout_negative", func(c *config.AgentConfig) { c.ACPApprovalTimeout = -1 }, "acp_approval_timeout"},
		{"approval_timeout_nan", func(c *config.AgentConfig) { c.ACPApprovalTimeout = math.NaN() }, "acp_approval_timeout"},
		{"approval_timeout_inf", func(c *config.AgentConfig) { c.ACPApprovalTimeout = math.Inf(1) }, "acp_approval_timeout"},
		{"policy_empty", func(c *config.AgentConfig) { c.ACPPermissionPolicy = "" }, "acp_permission_policy"},
		{"policy_bad", func(c *config.AgentConfig) { c.ACPPermissionPolicy = "yolo" }, "acp_permission_policy"},
		{"policy_alias_not_normalized", func(c *config.AgentConfig) { c.ACPPermissionPolicy = "ask" }, "acp_permission_policy"},
	}
	for _, tc := range invalid {
		err := ValidateAgentConfig(mutate(tc.fn))
		require.Error(t, err, tc.name)
		assert.Contains(t, err.Error(), tc.field, tc.name)
	}
}

func TestAgentConfigSessionScopeAndConcurrencyRules(t *testing.T) {
	// 默认 per_chat：默认只允许 1 个并发回合。
	cfg := config.DefaultAgentConfig()
	assert.True(t, UsesPerChatSessions(cfg))
	assert.Equal(t, "per_chat", EffectiveSessionScope(cfg))
	assert.Equal(t, 1, EffectiveMaxConcurrentTurns(cfg))

	// per_chat + max_concurrent_turns=4 + max_chat_sessions=8 ⇒ 4。
	cfg.MaxConcurrentTurns = 4
	assert.Equal(t, 4, EffectiveMaxConcurrentTurns(cfg))

	// 并发上限不得超过 max_chat_sessions。
	cfg.MaxChatSessions = 2
	assert.Equal(t, 2, EffectiveMaxConcurrentTurns(cfg))

	// 非法/零值仍按至少 1 与至少 1 会话收口。
	cfg.MaxConcurrentTurns = 0
	cfg.MaxChatSessions = 0
	assert.Equal(t, 1, EffectiveMaxConcurrentTurns(cfg))

	// shared 单会话恒为 1。
	cfg = config.DefaultAgentConfig()
	cfg.SessionScope = "shared"
	cfg.MaxConcurrentTurns = 8
	assert.False(t, UsesPerChatSessions(cfg))
	assert.Equal(t, "shared", EffectiveSessionScope(cfg))
	assert.Equal(t, 1, EffectiveMaxConcurrentTurns(cfg))

	// dsh_desktop 忽略 session_scope，始终共享单会话。
	cfg = config.DefaultAgentConfig()
	cfg.Connection = "dsh_desktop"
	cfg.SessionScope = "per_chat"
	cfg.MaxConcurrentTurns = 8
	assert.False(t, UsesPerChatSessions(cfg))
	assert.Equal(t, "shared", EffectiveSessionScope(cfg))
	assert.Equal(t, 1, EffectiveMaxConcurrentTurns(cfg))
}

func TestAgentConfigSessionCwdAndDesktopManifest(t *testing.T) {
	// ---- ① SessionCwd ----
	cfg := config.DefaultAgentConfig()
	got, err := SessionCwd(cfg, "/local/workspace")
	require.NoError(t, err)
	assert.Equal(t, "/local/workspace", got)

	// dsh（CLI 预设）不允许远端工作目录。
	cfg.ACPRemoteCwd = "/srv/maibot-agent"
	_, err = SessionCwd(cfg, "/local/workspace")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "仅适用于自定义 ACP 或 Desktop 隧道连接")

	// custom / dsh_desktop 接受 POSIX 或 Windows 绝对路径并原样返回。
	for _, conn := range []string{"custom", "dsh_desktop"} {
		for _, remote := range []string{"/srv/maibot-agent", "C:\\srv\\maibot-agent", "C:/srv/maibot-agent", `\\server\share\maibot`} {
			cfg.Connection = conn
			cfg.ACPRemoteCwd = remote
			got, err := SessionCwd(cfg, "/local/workspace")
			require.NoError(t, err, "conn=%s remote=%q", conn, remote)
			assert.Equal(t, remote, got, "远端路径必须原样返回，不做本机清理/展开")
		}
		cfg.Connection = conn
		for _, bad := range []string{"relative/path", "~/maibot", "./x", " /leading", `\single-backslash`} {
			cfg.ACPRemoteCwd = bad
			_, err := SessionCwd(cfg, "/local/workspace")
			require.Error(t, err, "conn=%s remote=%q", conn, bad)
			assert.Contains(t, err.Error(), "绝对路径")
		}
	}

	// ---- ② DesktopManifestPath ----
	home := t.TempDir()
	cfg = config.DefaultAgentConfig()
	cfg.DesktopManifest = ""
	got, err = DesktopManifestPathWithHome(cfg, home)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(home, ".dsh", "maibot-desktop.json"), got)

	cfg.DesktopManifest = "~/.dsh/custom.json"
	got, err = DesktopManifestPathWithHome(cfg, home)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(home, ".dsh", "custom.json"), got)

	cfg.DesktopManifest = "~"
	got, err = DesktopManifestPathWithHome(cfg, home)
	require.NoError(t, err)
	assert.Equal(t, home, got)

	absManifest := filepath.Join(t.TempDir(), "desk.json")
	cfg.DesktopManifest = absManifest
	got, err = DesktopManifestPathWithHome(cfg, home)
	require.NoError(t, err)
	assert.Equal(t, absManifest, got)

	cfg.DesktopManifest = filepath.Join("manifests", "desk.json")
	got, err = DesktopManifestPathWithHome(cfg, home)
	require.NoError(t, err)
	assert.True(t, filepath.IsAbs(got))
	assert.True(t, strings.HasSuffix(got, filepath.Join("manifests", "desk.json")))

	// 真实环境入口使用 USERPROFILE/HOME；仅确认返回绝对路径。
	cfg.DesktopManifest = ""
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	got, err = DesktopManifestPath(cfg)
	require.NoError(t, err)
	assert.True(t, filepath.IsAbs(got))
	assert.True(t, strings.HasSuffix(got, filepath.Join(".dsh", "maibot-desktop.json")))
}
