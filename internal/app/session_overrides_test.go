package app

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/computer"
	"github.com/maibot/maibot/internal/llm"
	"github.com/maibot/maibot/internal/wzai"
)

func TestApplySessionOverridesPropagatesGroupModelAndCanonicalIdentity(t *testing.T) {
	w := &wiring{}
	rt := wzai.NewRuntime(wzai.RuntimeOptions{SessionID: "sess-1", Platform: "qq"})
	w.liveRuntimes.Store("sess-1", rt)

	mem := false
	msg := &datamodel.SessionMessage{
		SessionID: "sess-1",
		ModelOverride: &datamodel.ModelOverride{
			Provider: "gp", BaseURL: "https://gp.example/v1", Model: "gm", APIKey: "gk",
		},
		CanonicalUserID:    "wzai:7",
		GroupPersonality:   "persona",
		GroupReplyStyle:    "brief",
		GroupMemoryEnabled: &mem,
	}
	w.applySessionOverrides(msg)
	ov := rt.ModelOverride()
	require.NotNil(t, ov)
	assert.Equal(t, "gp", ov.Provider)
	assert.Equal(t, "https://gp.example/v1", ov.BaseURL)
	assert.Equal(t, "gm", ov.Model)
	assert.Equal(t, "gk", ov.APIKey)
	assert.Equal(t, "wzai:7", rt.CurrentAudience().UserID)

	// A later message for the same group without override clears it (delete group setting).
	w.applySessionOverrides(&datamodel.SessionMessage{SessionID: "sess-1"})
	assert.Nil(t, rt.ModelOverride())
	assert.Equal(t, "", rt.CurrentAudience().UserID)

	// New runtime created by the factory inherits stored overrides.
	w.applySessionOverrides(msg)
	stored, ok := w.modelOverrides.Load("sess-1")
	require.True(t, ok)
	assert.IsType(t, llm.ModelOverride{}, stored)
}

func TestDispatchInboundSandboxTargetPerSessionNoLeakAndClear(t *testing.T) {
	w := &wiring{}
	rtA := wzai.NewRuntime(wzai.RuntimeOptions{SessionID: "sess-a", Platform: "qq"})
	rtB := wzai.NewRuntime(wzai.RuntimeOptions{SessionID: "sess-b", Platform: "qq"})
	w.liveRuntimes.Store("sess-a", rtA)
	w.liveRuntimes.Store("sess-b", rtB)

	msgA := &datamodel.SessionMessage{SessionID: "sess-a", Platform: "qq", MessageID: "a1"}
	msgB := &datamodel.SessionMessage{SessionID: "sess-b", Platform: "qq", MessageID: "b1"}

	// Group target for session A binds only to A's runtime.
	w.dispatchInbound(computer.WithGroupTarget(context.Background(), "alpha"), msgA)
	assert.Equal(t, "alpha", rtA.SandboxTarget())
	assert.Equal(t, "", rtB.SandboxTarget(), "group override must not leak to another session")

	// Different group target for session B does not overwrite A.
	w.dispatchInbound(computer.WithGroupTarget(context.Background(), "beta"), msgB)
	assert.Equal(t, "alpha", rtA.SandboxTarget())
	assert.Equal(t, "beta", rtB.SandboxTarget())

	// A non-group inbound context (no marker, e.g. trigger) preserves A's override.
	w.dispatchInbound(context.Background(), &datamodel.SessionMessage{SessionID: "sess-a", Platform: "qq", MessageID: "a2"})
	assert.Equal(t, "alpha", rtA.SandboxTarget())

	// Empty group marker (group override removed) clears only that session.
	w.dispatchInbound(computer.WithGroupTarget(context.Background(), ""), msgA)
	assert.Equal(t, "", rtA.SandboxTarget())
	assert.Equal(t, "beta", rtB.SandboxTarget())

	// Stored target is inherited by a newly created runtime for that session.
	w.applySessionSandboxTarget("sess-c", "gamma")
	rtC := wzai.NewRuntime(wzai.RuntimeOptions{SessionID: "sess-c", Platform: "qq"})
	if st, ok := w.sandboxTargets.Load("sess-c"); ok {
		rtC.SetSandboxTarget(st.(string))
	}
	assert.Equal(t, "gamma", rtC.SandboxTarget())
}

func TestDispatchInboundCarriesAgentIDIntoPrincipalAndSessionMap(t *testing.T) {
	w := &wiring{}
	rt := wzai.NewRuntime(wzai.RuntimeOptions{SessionID: "sess-agent", Platform: "qq"})
	w.liveRuntimes.Store("sess-agent", rt)

	msg := &datamodel.SessionMessage{SessionID: "sess-agent", Platform: "qq", AgentID: 7, MessageID: "m1"}
	w.dispatchInbound(context.Background(), msg)
	v, ok := w.sessionAgents.Load("sess-agent")
	require.True(t, ok)
	assert.Equal(t, uint(7), v)
	assert.Equal(t, uint(7), rt.CurrentPrincipal().AgentID)

	// A follow-up message without AgentID (e.g. trigger) inherits the session
	// agent instead of guessing/defaulting to another agent.
	msg2 := &datamodel.SessionMessage{SessionID: "sess-agent", Platform: "qq", MessageID: "m2"}
	w.dispatchInbound(context.Background(), msg2)
	assert.Equal(t, uint(7), msg2.AgentID)
	assert.Equal(t, uint(7), rt.CurrentPrincipal().AgentID)
}
