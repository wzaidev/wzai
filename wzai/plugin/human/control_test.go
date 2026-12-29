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
			"sandbox_target": "prod",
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
	assert.Equal(t, "prod", ov.SandboxTargetSetting())
	assert.Equal(t, "prod", groupOverrideSandboxTarget(ov))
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

func TestSessionIDAgentNamespaceIsolation(t *testing.T) {
	mk := func(agentID uint, adapter, userID, groupID, canonical string) humanagent.InboundMessage {
		return humanagent.InboundMessage{
			AgentID: agentID, Adapter: adapter, BotID: "bot-1", UserID: userID,
			GroupID: groupID, Text: "hi", CanonicalUserID: canonical,
		}
	}
	// Same group under two agents -> different session IDs.
	aGroup, err := humanagent.SessionID(mk(1, "qq", "10001", "g1", ""))
	require.NoError(t, err)
	bGroup, err := humanagent.SessionID(mk(2, "qq", "10001", "g1", ""))
	require.NoError(t, err)
	assert.NotEqual(t, aGroup, bGroup)
	// Canonical private chat is shared across platforms within one agent but
	// isolated per agent.
	aQQ, err := humanagent.SessionID(mk(1, "qq", "10001", "", "wzai:7"))
	require.NoError(t, err)
	aDC, err := humanagent.SessionID(mk(1, "discord", "20002", "", "wzai:7"))
	require.NoError(t, err)
	bQQ, err := humanagent.SessionID(mk(2, "qq", "10001", "", "wzai:7"))
	require.NoError(t, err)
	assert.Equal(t, aQQ, aDC, "canonical private session shares across platforms within an agent")
	assert.NotEqual(t, aQQ, bQQ, "same canonical user stays isolated across agents")
	// AgentID==0 keeps legacy IDs (compatibility with single-agent history).
	legacyNoAgent, err := humanagent.SessionID(mk(0, "qq", "10001", "g1", ""))
	require.NoError(t, err)
	assert.NotEqual(t, aGroup, legacyNoAgent)
	legacyCanonical, err := humanagent.SessionID(mk(0, "qq", "10001", "", "wzai:7"))
	require.NoError(t, err)
	assert.NotEqual(t, aQQ, legacyCanonical)
}

func TestMultiAgentRoutingIsolatesOverridesModelAndSandboxTarget(t *testing.T) {
	svc, agentA, root := newControlTestAccounts(t)
	agentB, err := svc.CreateAgent(root.ID, "AgentB", "", map[string]any{
		"personality": "B 默认人格", "reply_style": "B 默认风格",
		"provider": "bp", "base_url": "https://b.example/v1", "model": "bm", "api_key": "bk",
	})
	require.NoError(t, err)

	_, err = svc.AddAgentBot(agentA.ID, root, "testbot", "testbot", "bot-a", nil, true)
	require.NoError(t, err)
	_, err = svc.AddAgentBot(agentB.ID, root, "testbot", "testbot", "bot-b", nil, true)
	require.NoError(t, err)

	// Same platform/group id under both agents gets distinct settings.
	_, err = svc.UpsertGroupSetting(agentA.ID, "testbot", "g1", root, false, accounts.GroupSettingInput{
		Settings: map[string]any{"personality": "A 群人格", "sandbox_target": "alpha"},
		Model:    &accounts.GroupModelInput{Provider: "ap", BaseURL: "https://a.example/v1", Model: "am", APIKey: "ak"},
	})
	require.NoError(t, err)
	_, err = svc.UpsertGroupSetting(agentB.ID, "testbot", "g1", root, false, accounts.GroupSettingInput{
		Settings: map[string]any{"personality": "B 群人格", "sandbox_target": "beta"},
	})
	require.NoError(t, err)

	ctrl := &controlPlane{log: slog.Default(), accounts: svc, activeAgentID: agentA.ID, warned: map[string]time.Time{}}
	p := &plugin{control: ctrl, cfg: defaultConfig(), gate: newHumanize(humanizeConfigFromConfig(defaultConfig()))}

	eA := event("u1", "group", "g1", "hello")
	eA.Adapter = "testbot"
	eA.BotID = "bot-a"
	aID, ok := p.resolveEventAgent(eA)
	require.True(t, ok)
	assert.Equal(t, agentA.ID, aID)
	ovA := p.groupOverrideFor(aID, eA)
	msgA := p.applyGroupSettings(inboundFromEvent(eA, p.cfg), eA, ovA, aID)
	require.NotNil(t, msgA.ModelOverride)
	assert.Equal(t, agentA.ID, msgA.AgentID)
	assert.Equal(t, "ap", msgA.ModelOverride.Provider)
	assert.Equal(t, "A 群人格", msgA.GroupPersonality)
	assert.Equal(t, "alpha", groupOverrideSandboxTarget(ovA))

	eB := event("u1", "group", "g1", "hello")
	eB.Adapter = "testbot"
	eB.BotID = "bot-b"
	bID, ok := p.resolveEventAgent(eB)
	require.True(t, ok)
	assert.Equal(t, agentB.ID, bID)
	ovB := p.groupOverrideFor(bID, eB)
	msgB := p.applyGroupSettings(inboundFromEvent(eB, p.cfg), eB, ovB, bID)
	assert.Equal(t, agentB.ID, msgB.AgentID)
	assert.Equal(t, "B 群人格", msgB.GroupPersonality, "B group personality must not see A override")
	require.NotNil(t, msgB.ModelOverride)
	assert.Equal(t, "bp", msgB.ModelOverride.Provider, "B uses its own agent default, never A group model")
	assert.Equal(t, "bm", msgB.ModelOverride.Model)
	assert.Equal(t, "bk", msgB.ModelOverride.APIKey)
	assert.Equal(t, "beta", groupOverrideSandboxTarget(ovB))

	// Agent-level config defaults apply when there is no group override, and
	// group overrides win when present.
	eB2 := event("u1", "private", "", "hi")
	eB2.Adapter = "testbot"
	eB2.BotID = "bot-b"
	msgB2 := p.applyGroupSettings(inboundFromEvent(eB2, p.cfg), eB2, nil, agentB.ID)
	require.NotNil(t, msgB2.ModelOverride)
	assert.Equal(t, "bm", msgB2.ModelOverride.Model)
	assert.Equal(t, "bk", msgB2.ModelOverride.APIKey)
	assert.Equal(t, "B 默认人格", msgB2.GroupPersonality)
	assert.Equal(t, "B 默认风格", msgB2.GroupReplyStyle)

	// Session IDs for the same group differ per agent.
	sidA, err := humanagent.SessionID(msgA)
	require.NoError(t, err)
	sidB, err := humanagent.SessionID(msgB)
	require.NoError(t, err)
	assert.NotEqual(t, sidA, sidB)

	// Agent A admin is an operator/admin on A only; B must not inherit it.
	alice, err := svc.CreateUser("alice", "pw", "viewer")
	require.NoError(t, err)
	_, err = svc.AddMember(agentA.ID, root, "alice", accounts.RoleAdmin)
	require.NoError(t, err)
	_, err = svc.BindIMIdentity(alice.ID, "testbot", "10001", "Alice")
	require.NoError(t, err)
	assert.True(t, ctrl.isOperator(agentA.ID, "testbot", "10001"))
	assert.False(t, ctrl.isOperator(agentB.ID, "testbot", "10001"), "A admin must not be operator on B")
	if e := event("10001", "group", "g1", "hi"); e != nil {
		e.Adapter, e.BotID = "testbot", "bot-a"
		assert.True(t, p.roleOf(e).Allows(core.RoleAdmin))
		e.BotID = "bot-b"
		assert.False(t, p.roleOf(e).Allows(core.RoleAdmin))
	}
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

	// Binding for another agent is accepted in multi-agent mode.
	_, err = svc.AddAgentBot(other.ID, root, "onebot", "qq", "bot-other", nil, true)
	require.NoError(t, err)
	got, ok := ctrl.resolveAgent("onebot", "", "bot-other")
	assert.True(t, ok, "any valid bound agent must be accepted in multi-agent runtime")
	assert.Equal(t, other.ID, got)

	// Ambiguous binding to two agents must fail closed.
	_, err = svc.AddAgentBot(agent.ID, root, "onebot", "qq", "bot-ambiguous", nil, true)
	require.NoError(t, err)
	_, err = svc.AddAgentBot(other.ID, root, "qq", "onebot", "bot-ambiguous", nil, true)
	require.NoError(t, err)
	_, ok = ctrl.resolveAgent("onebot", "", "bot-ambiguous")
	assert.False(t, ok, "ambiguous bot binding must be rejected")
	_ = context.Background()
}
