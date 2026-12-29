package agent

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
)

func TestSessionIDAgentIsolationAndLegacyCompat(t *testing.T) {
	base := InboundMessage{Adapter: "qq", BotID: "bot-1", UserID: "10001", GroupID: "g1", Text: "hi"}
	a := base
	a.AgentID = 1
	b := base
	b.AgentID = 2
	legacy := base // AgentID 0

	idA, err := SessionID(a)
	require.NoError(t, err)
	idB, err := SessionID(b)
	require.NoError(t, err)
	idLegacy, err := SessionID(legacy)
	require.NoError(t, err)
	assert.NotEqual(t, idA, idB, "different agents must not share session ids")
	assert.NotEqual(t, idA, idLegacy)
	wantLegacy, err := datamodel.CalculateSessionID("qq", "10001", "g1", "bot-1", "")
	require.NoError(t, err)
	assert.Equal(t, wantLegacy, idLegacy, "AgentID==0 keeps legacy session hash")

	smA, err := toSessionMessage(a, "qq")
	require.NoError(t, err)
	assert.Equal(t, uint(1), smA.AgentID)
	assert.Equal(t, idA, smA.SessionID)
}

func TestCanonicalPrivateSessionPerAgentIsolation(t *testing.T) {
	msg := InboundMessage{Adapter: "qq", BotID: "bot-1", UserID: "10001", CanonicalUserID: "wzai:7", AgentID: 1}
	qq, err := SessionID(msg)
	require.NoError(t, err)
	msg.Adapter = "discord"
	msg.UserID = "20002"
	dc, err := SessionID(msg)
	require.NoError(t, err)
	assert.Equal(t, qq, dc, "same canonical user shares private session across platforms within one agent")

	msg.AgentID = 2
	otherAgent, err := SessionID(msg)
	require.NoError(t, err)
	assert.NotEqual(t, qq, otherAgent, "canonical private session must be isolated per agent")

	msg.AgentID = 0
	legacy, err := SessionID(msg)
	require.NoError(t, err)
	wantLegacy, err := datamodel.CalculateSessionID("canonical", "wzai:7", "", "", "")
	require.NoError(t, err)
	assert.Equal(t, wantLegacy, legacy)
	_ = time.Now()
}
