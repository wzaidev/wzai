package human

import (
	"context"
	"log/slog"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wzai/wzai/core"
	"github.com/wzai/wzai/internal/accounts"
	"github.com/wzai/wzai/internal/db"
	humanagent "github.com/wzai/wzai/pkg/agent"
)

func newControlTestAccounts(t *testing.T) (*accounts.Service, *db.Agent, *db.User) {
	t.Helper()
	t.Setenv("WZAI_SECRET_KEY", "")
	gdb, err := db.OpenAt(filepath.Join(t.TempDir(), "human-control.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	svc, err := accounts.New(gdb, t.TempDir())
	require.NoError(t, err)
	root, err := svc.RootUser()
	require.NoError(t, err)
	agent, err := svc.CreateAgent(root.ID, "default", "", nil)
	require.NoError(t, err)
	return svc, agent, root
}

func TestControlPlaneGroupOverrideGateAndModel(t *testing.T) {
	svc, agent, root := newControlTestAccounts(t)
	ctrl := &controlPlane{log: slog.Default(), accounts: svc, activeAgentID: agent.ID, warned: map[string]time.Time{}}

	_, err := svc.UpsertGroupSetting(agent.ID, "testbot", "g1", root, false, accounts.GroupSettingInput{
		Settings: map[string]any{
			"enabled": true, "trigger_probability": 1.0, "trigger_keywords": []string{"hello"},
			"personality": "群人格", "reply_style": "简短", "group_memory_enabled": false,
		},
		Model: &accounts.GroupModelInput{Provider: "gp", BaseURL: "https://gp.example/v1", Model: "gm", APIKey: "gk"},
	})
	require.NoError(t, err)

	p := &plugin{control: ctrl, cfg: defaultConfig(), gate: newHumanize(humanizeConfigFromConfig(defaultConfig()))}
	e := event("u1", "group", "g1", "just hello there")
	agentID, ok := p.resolveEventAgent(e)
	require.True(t, ok)
	assert.Equal(t, agent.ID, agentID)
	ov := p.groupOverrideFor(agentID, e)
	require.NotNil(t, ov)
	assert.True(t, p.groupAllowedWithOverride("g1", ov))

	msg := p.applyGroupSettings(inboundFromEvent(e, p.cfg), e, ov, agentID)
	assert.True(t, p.shouldTriggerWithOverride(msg, true, "bot-1", ov), "group trigger keywords must trigger")
	require.NotNil(t, msg.ModelOverride)
	assert.Equal(t, "gp", msg.ModelOverride.Provider)
	assert.Equal(t, "https://gp.example/v1", msg.ModelOverride.BaseURL)
	assert.Equal(t, "gm", msg.ModelOverride.Model)
	assert.Equal(t, "gk", msg.ModelOverride.APIKey)
	assert.Equal(t, "群人格", msg.GroupPersonality)
	assert.Equal(t, "简短", msg.GroupReplyStyle)
	require.NotNil(t, msg.GroupMemoryEnabled)
	assert.False(t, *msg.GroupMemoryEnabled)
	assert.True(t, p.replyFrequencyAllowed(ov), "unset frequency allows")

	// enabled=false denies the group.
	_, err = svc.UpsertGroupSetting(agent.ID, "testbot", "g1", root, false, accounts.GroupSettingInput{
		Settings: map[string]any{"enabled": false},
	})
	require.NoError(t, err)
	// Cache invalidated by Upsert -> immediately reflected.
	ov2 := p.groupOverrideFor(agentID, e)
	require.NotNil(t, ov2)
	assert.False(t, p.groupAllowedWithOverride("g1", ov2))

	// No group override -> model override nil, global gate behavior preserved.
	e2 := event("u1", "group", "other", "plain")
	msg2 := p.applyGroupSettings(inboundFromEvent(e2, p.cfg), e2, p.groupOverrideFor(agentID, e2), agentID)
	assert.Nil(t, msg2.ModelOverride)
	assert.False(t, p.shouldTriggerWithOverride(msg2, true, "bot-1", nil), "plain group message without mention should not trigger")
}

func TestControlPlaneCanonicalIdentityCrossPlatformRoleAndOperator(t *testing.T) {
	svc, agent, root := newControlTestAccounts(t)
	alice, err := svc.CreateUser("alice", "pw", "viewer")
	require.NoError(t, err)
	_, err = svc.AddMember(agent.ID, root, "alice", accounts.RoleAdmin)
	require.NoError(t, err)
	_, err = svc.BindIMIdentity(alice.ID, "qq", "10001", "AliceQQ")
	require.NoError(t, err)
	_, err = svc.BindIMIdentity(alice.ID, "discord", "20002", "AliceDC")
	require.NoError(t, err)

	ctrl := &controlPlane{log: slog.Default(), accounts: svc, activeAgentID: agent.ID}
	ctrl.warned = map[string]time.Time{}

	p := &plugin{control: ctrl, cfg: defaultConfig(), gate: newHumanize(humanizeConfigFromConfig(defaultConfig()))}
	for _, e := range []*core.Event{
		event("10001", "private", "", "hi"),
		event("20002", "private", "", "hi"),
	} {
		e.Adapter = map[string]string{"10001": "qq", "20002": "discord"}[e.UserID]
		role := p.roleOf(e)
		assert.True(t, role.Allows(core.RoleAdmin), "canonical admin identity on %s should have admin permission", e.Adapter)
		agentID, ok := p.resolveEventAgent(e)
		require.True(t, ok)
		assert.True(t, ctrl.isOperator(agentID, e.Adapter, e.UserID))
		msg := p.applyGroupSettings(inboundFromEvent(e, p.cfg), e, nil, agentID)
		assert.Equal(t, "wzai:"+strconv.FormatUint(uint64(alice.ID), 10), msg.CanonicalUserID)
	}
	// Unbound different user has no admin role / operator.
	other := event("99999", "private", "", "hi")
	other.Adapter = "qq"
	assert.False(t, p.roleOf(other).Allows(core.RoleAdmin))
	_, ok := p.resolveEventAgent(other)
	require.True(t, ok, "unknown bot falls back to the active default agent")
	assert.False(t, ctrl.isOperator(agent.ID, "qq", "99999"))
}

func TestCanonicalPrivateSessionSharedAcrossPlatforms(t *testing.T) {
	mk := func(adapter, userID, canonical string) humanagent.InboundMessage {
		return humanagent.InboundMessage{Adapter: adapter, BotID: "bot-1", UserID: userID, Text: "hi", CanonicalUserID: canonical}
	}
	qq, err := humanagent.SessionID(mk("qq", "10001", "wzai:7"))
	require.NoError(t, err)
	dc, err := humanagent.SessionID(mk("discord", "20002", "wzai:7"))
	require.NoError(t, err)
	other, err := humanagent.SessionID(mk("qq", "30003", "wzai:8"))
	require.NoError(t, err)
	assert.Equal(t, qq, dc, "same canonical user shares private session across platforms within the agent")
	assert.NotEqual(t, qq, other, "different canonical users stay isolated")

	// Unbound messages retain the legacy platform+user session id.
	legacy, err := humanagent.SessionID(mk("qq", "10001", ""))
	require.NoError(t, err)
	assert.NotEqual(t, qq, legacy)
}

func TestControlPlaneBotRoutingPriorityAndAmbiguityReject(t *testing.T) {
	svc, agent, root := newControlTestAccounts(t)
	other, err := svc.CreateAgent(root.ID, "Other", "", nil)
	require.NoError(t, err)
	_, err = svc.AddAgentBot(agent.ID, root, "onebot", "qq", "bot-default", nil, true)
	require.NoError(t, err)

	ctrl := &controlPlane{log: slog.Default(), accounts: svc, activeAgentID: agent.ID, warned: map[string]time.Time{}}
	// Explicit binding matching active agent -> allowed.
	_, ok := ctrl.resolveAgent("onebot", "", "bot-default")
	assert.True(t, ok)
	// Unknown bot falls back to "default" agent (active) -> allowed.
	_, ok = ctrl.resolveAgent("onebot", "", "unknown")
	assert.True(t, ok)

	// Binding for another agent while single active runtime is agent -> rejected with warn.
	_, err = svc.AddAgentBot(other.ID, root, "onebot", "qq", "bot-other", nil, true)
	require.NoError(t, err)
	_, ok = ctrl.resolveAgent("onebot", "", "bot-other")
	assert.False(t, ok, "bound to non-active agent must be rejected in single-active runtime")
	_ = context.Background()
}
