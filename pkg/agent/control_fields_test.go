package agent

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInboundMessageCarriesControlPlaneFieldsAndCanonicalSession(t *testing.T) {
	mem := false
	msg := InboundMessage{
		Adapter: "qq", BotID: "bot-1", UserID: "10001", Text: "hi",
		CanonicalUserID:    "wzai:7",
		ModelOverride:      &ModelOverride{Provider: "gp", BaseURL: "https://gp", Model: "gm", APIKey: "gk"},
		GroupPersonality:   "persona",
		GroupReplyStyle:    "short",
		GroupMemoryEnabled: &mem,
	}
	sm, err := toSessionMessage(msg, "qq")
	require.NoError(t, err)
	assert.Equal(t, "wzai:7", sm.CanonicalUserID)
	require.NotNil(t, sm.ModelOverride)
	assert.Equal(t, "gp", sm.ModelOverride.Provider)
	assert.Equal(t, "https://gp", sm.ModelOverride.BaseURL)
	assert.Equal(t, "gm", sm.ModelOverride.Model)
	assert.Equal(t, "gk", sm.ModelOverride.APIKey)
	assert.Equal(t, "persona", sm.GroupPersonality)
	assert.Equal(t, "short", sm.GroupReplyStyle)
	require.NotNil(t, sm.GroupMemoryEnabled)
	assert.False(t, *sm.GroupMemoryEnabled)

	// SessionID exported helper must match the private canonical session id.
	want, err := SessionID(msg)
	require.NoError(t, err)
	assert.Equal(t, want, sm.SessionID)

	// Different platform, same canonical account => same session.
	msg2 := msg
	msg2.Adapter = "discord"
	msg2.BotID = "bot-2"
	msg2.UserID = "20002"
	got2, err := SessionID(msg2)
	require.NoError(t, err)
	assert.Equal(t, want, got2)

	// Group messages keep group-scoped session ids (canonical only for private).
	msg3 := msg
	msg3.GroupID = "g1"
	sm3, err := toSessionMessage(msg3, "qq")
	require.NoError(t, err)
	assert.NotEqual(t, want, sm3.SessionID)
	_ = time.Now()
}
