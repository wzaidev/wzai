package app

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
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
