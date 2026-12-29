package accounts

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/db"
)

func TestEnsureDefaultAgentIdempotent(t *testing.T) {
	svc := newTestService(t)
	// No agents yet -> EnsureDefaultAgent creates "default".
	a1, err := svc.EnsureDefaultAgent()
	require.NoError(t, err)
	require.NotNil(t, a1)
	assert.Equal(t, "default", a1.Name)

	a2, err := svc.EnsureDefaultAgent()
	require.NoError(t, err)
	assert.Equal(t, a1.ID, a2.ID, "second call must be idempotent")
	var count int64
	require.NoError(t, svc.DB().Model(&db.Agent{}).Count(&count).Error)
	assert.EqualValues(t, 1, count)
}

func TestEnsureDefaultAgentSingleExistingAndAmbiguous(t *testing.T) {
	svc := newTestService(t)
	root, err := svc.RootUser()
	require.NoError(t, err)
	existing, err := svc.CreateAgent(root.ID, "Legacy", "", nil)
	require.NoError(t, err)
	def, err := svc.EnsureDefaultAgent()
	require.NoError(t, err)
	assert.Equal(t, existing.ID, def.ID)
	var count int64
	require.NoError(t, svc.DB().Model(&db.Agent{}).Count(&count).Error)
	assert.EqualValues(t, 1, count)

	// Multiple agents without "default" -> ambiguous, never guess.
	_, err = svc.CreateAgent(root.ID, "Second", "", nil)
	require.NoError(t, err)
	_, err = svc.EnsureDefaultAgent()
	require.ErrorIs(t, err, ErrAgentAmbiguous)
}

func TestResolveAgentForBotPriorityAndAmbiguity(t *testing.T) {
	svc := newTestService(t)
	root, err := svc.RootUser()
	require.NoError(t, err)
	def, err := svc.EnsureDefaultAgent()
	require.NoError(t, err)
	a, err := svc.CreateAgent(root.ID, "AgentA", "", nil)
	require.NoError(t, err)
	b, err := svc.CreateAgent(root.ID, "AgentB", "", nil)
	require.NoError(t, err)

	// Explicit enabled bot binding wins over default.
	bot, err := svc.AddAgentBot(a.ID, root, "onebot", "qq", "10001", nil, true)
	require.NoError(t, err)
	got, source, err := svc.ResolveAgentForBot("onebot", "qq", "10001")
	require.NoError(t, err)
	assert.Equal(t, a.ID, got.ID)
	assert.Equal(t, "bot", source)

	// Unknown bot falls back to default agent.
	got, source, err = svc.ResolveAgentForBot("onebot", "qq", "99999")
	require.NoError(t, err)
	assert.Equal(t, def.ID, got.ID)
	assert.Equal(t, "default", source)

	// Disabled binding no longer routes to A -> default fallback.
	disabled := false
	_, err = svc.UpdateAgentBot(a.ID, bot.ID, root, nil, &disabled)
	require.NoError(t, err)
	got, source, err = svc.ResolveAgentForBot("onebot", "qq", "10001")
	require.NoError(t, err)
	assert.Equal(t, def.ID, got.ID)
	assert.Equal(t, "default", source)

	// Two bindings matching the same (adapter/platform, bot_id) through
	// adapter-vs-platform variants resolve to different agents -> ambiguous.
	_, err = svc.AddAgentBot(a.ID, root, "qq", "onebot", "shared", nil, true)
	require.NoError(t, err)
	_, err = svc.AddAgentBot(b.ID, root, "onebot", "other", "shared", nil, true)
	require.NoError(t, err)
	_, _, err = svc.ResolveAgentForBot("onebot", "qq", "shared")
	require.True(t, errors.Is(err, ErrAgentAmbiguous), "expected ambiguity, got %v", err)
}

func TestEffectiveGroupSettingCacheAndModelDecrypt(t *testing.T) {
	svc := newTestService(t)
	root, err := svc.RootUser()
	require.NoError(t, err)
	agent, err := svc.CreateAgent(root.ID, "A", "", nil)
	require.NoError(t, err)
	_, err = svc.UpsertGroupSetting(agent.ID, "qq", "g1", root, false, GroupSettingInput{
		Settings: map[string]any{"enabled": true, "trigger_probability": 0.5, "trigger_keywords": []string{"hi"}},
		Model:    &GroupModelInput{Provider: "group-p", BaseURL: "https://group.example/v1", Model: "group-model", APIKey: "group-secret"},
	})
	require.NoError(t, err)

	eff, err := svc.EffectiveGroupSetting(agent.ID, "qq", "g1")
	require.NoError(t, err)
	require.NotNil(t, eff.Model)
	assert.Equal(t, "group-p", eff.Model.Provider)
	assert.Equal(t, "https://group.example/v1", eff.Model.BaseURL)
	assert.Equal(t, "group-model", eff.Model.Model)
	assert.Equal(t, "group-secret", eff.Model.APIKey, "runtime-facing effective override must be decrypted in memory")
	if b, ok := eff.BoolSetting("enabled"); !ok || !b {
		t.Fatalf("enabled override not parsed: %+v", eff.Settings)
	}
	if f, ok := eff.FloatSetting("trigger_probability"); !ok || f != 0.5 {
		t.Fatalf("trigger_probability not parsed: %v", f)
	}
	if list, ok := eff.StringListSetting("trigger_keywords"); !ok || len(list) != 1 || list[0] != "hi" {
		t.Fatalf("trigger_keywords not parsed: %v", list)
	}

	// Update invalidates the cache immediately (next read sees new model/key).
	_, err = svc.UpsertGroupSetting(agent.ID, "qq", "g1", root, false, GroupSettingInput{
		Settings: map[string]any{"enabled": false},
		Model:    &GroupModelInput{Provider: "p2", BaseURL: "https://p2", Model: "m2", APIKey: "secret2"},
	})
	require.NoError(t, err)
	eff, err = svc.EffectiveGroupSetting(agent.ID, "qq", "g1")
	require.NoError(t, err)
	assert.Equal(t, 2, eff.Version)
	assert.Equal(t, "p2", eff.Model.Provider)
	assert.Equal(t, "secret2", eff.Model.APIKey)

	// Delete invalidates too.
	require.NoError(t, svc.DeleteGroupSetting(agent.ID, "qq", "g1", root, false))
	_, err = svc.EffectiveGroupSetting(agent.ID, "qq", "g1")
	require.ErrorIs(t, err, ErrNotFound)
}

func TestCanonicalIMIdentitySharesPermissionsAcrossPlatforms(t *testing.T) {
	svc := newTestService(t)
	root, err := svc.RootUser()
	require.NoError(t, err)
	alice, err := svc.CreateUser("alice", "pw", "viewer")
	require.NoError(t, err)
	bob, err := svc.CreateUser("bob", "pw", "viewer")
	require.NoError(t, err)
	agent, err := svc.CreateAgent(root.ID, "A", "", nil)
	require.NoError(t, err)
	_, err = svc.AddMember(agent.ID, root, "alice", RoleAdmin)
	require.NoError(t, err)

	// Same wzai account bound to two IM platforms.
	_, err = svc.BindIMIdentity(alice.ID, "qq", "10001", "AliceQQ")
	require.NoError(t, err)
	_, err = svc.BindIMIdentity(alice.ID, "telegram", "20002", "AliceTG")
	require.NoError(t, err)
	_, err = svc.BindIMIdentity(bob.ID, "qq", "30003", "BobQQ")
	require.NoError(t, err)

	for _, tc := range []struct{ platform, id string }{
		{"qq", "10001"}, {"QQ", "qq:10001"}, {"telegram", "20002"},
	} {
		u, role, _, err := svc.EffectiveAgentRole(agent.ID, tc.platform, tc.id)
		require.NoError(t, err, "platform=%s id=%s", tc.platform, tc.id)
		assert.Equal(t, alice.ID, u.ID)
		assert.Equal(t, RoleAdmin, role)
	}
	// Bob is not an admin on the agent.
	u, role, _, err := svc.EffectiveAgentRole(agent.ID, "qq", "30003")
	require.NoError(t, err)
	assert.Equal(t, bob.ID, u.ID)
	assert.Empty(t, role)
	r, role, _, err := svc.EffectiveAgentRole(agent.ID, "anything", "unbound")
	require.Error(t, err)
	assert.Nil(t, r)
	assert.Empty(t, role)
}

func TestGroupSettingSandboxTargetValidationAndEffective(t *testing.T) {
	svc := newTestService(t)
	root, err := svc.RootUser()
	require.NoError(t, err)
	agent, err := svc.CreateAgent(root.ID, "A", "", nil)
	require.NoError(t, err)

	// Invalid names are rejected (unsafe / path-like / whitespace / too long).
	for _, bad := range []string{"../etc", "a/b", "bad name", "-lead", "a\tb", strings.Repeat("a", 65)} {
		_, err = svc.UpsertGroupSetting(agent.ID, "qq", "g1", root, false, GroupSettingInput{
			Settings: map[string]any{"sandbox_target": bad},
		})
		require.ErrorIs(t, err, ErrInvalidInput, "sandbox_target=%q", bad)
	}
	// Non-string is rejected too.
	_, err = svc.UpsertGroupSetting(agent.ID, "qq", "g1", root, false, GroupSettingInput{
		Settings: map[string]any{"sandbox_target": 123},
	})
	require.ErrorIs(t, err, ErrInvalidInput)

	// Safe name is trimmed/persisted and effective setting returns it.
	v, err := svc.UpsertGroupSetting(agent.ID, "qq", "g1", root, false, GroupSettingInput{
		Settings: map[string]any{"sandbox_target": "  prod-1.alpha_2  "},
	})
	require.NoError(t, err)
	assert.Equal(t, "prod-1.alpha_2", v.Settings["sandbox_target"])
	eff, err := svc.EffectiveGroupSetting(agent.ID, "qq", "g1")
	require.NoError(t, err)
	assert.Equal(t, "prod-1.alpha_2", eff.SandboxTargetSetting())

	// Group scope: same group id under another platform/agent is isolated.
	_, err = svc.UpsertGroupSetting(agent.ID, "qq", "g2", root, false, GroupSettingInput{
		Settings: map[string]any{"sandbox_target": "beta"},
	})
	require.NoError(t, err)
	effG2, err := svc.EffectiveGroupSetting(agent.ID, "qq", "g2")
	require.NoError(t, err)
	assert.Equal(t, "beta", effG2.SandboxTargetSetting())
	effOtherPlatform, err := svc.EffectiveGroupSetting(agent.ID, "discord", "g2")
	require.ErrorIs(t, err, ErrNotFound)
	assert.Nil(t, effOtherPlatform)

	// Empty string is allowed and clears the override.
	v, err = svc.UpsertGroupSetting(agent.ID, "qq", "g1", root, false, GroupSettingInput{
		Settings: map[string]any{"sandbox_target": "   "},
	})
	require.NoError(t, err)
	assert.Equal(t, "", v.Settings["sandbox_target"])
	eff, err = svc.EffectiveGroupSetting(agent.ID, "qq", "g1")
	require.NoError(t, err)
	assert.Equal(t, "", eff.SandboxTargetSetting())
}

func TestRuntimeSandboxTargetsDecryptAndFilterDisabled(t *testing.T) {
	svc := newTestService(t)
	root, err := svc.RootUser()
	require.NoError(t, err)
	agent, err := svc.CreateAgent(root.ID, "A", "", nil)
	require.NoError(t, err)
	created, err := svc.CreateSandbox(agent.ID, root, SandboxInput{
		Name: "prod", Host: "10.0.0.5", Port: 2222, User: "deploy", AuthType: "key",
		PrivateKey: "KEY-MATERIAL", Password: "PW-SECRET", WorkingDir: "/srv",
		HostKeyFingerprint: "SHA256:abc", KnownHostsPath: "/etc/known_hosts",
	})
	require.NoError(t, err)
	targets, err := svc.RuntimeSandboxTargets(agent.ID)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	assert.Equal(t, "KEY-MATERIAL", targets[0].PrivateKey)
	assert.Equal(t, "PW-SECRET", targets[0].Password)
	assert.Equal(t, "SHA256:abc", targets[0].HostKeyFingerprint)
	assert.Equal(t, "/etc/known_hosts", targets[0].KnownHostsPath)

	disabled := false
	_, err = svc.UpdateSandbox(agent.ID, created.ID, root, SandboxPatch{Enabled: &disabled})
	require.NoError(t, err)
	targets, err = svc.RuntimeSandboxTargets(agent.ID)
	require.NoError(t, err)
	assert.Empty(t, targets)
}
