package app

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/authz"
)

func TestSystemAddAgentOperatorIsScopedPerAgent(t *testing.T) {
	w := &wiring{policy: authz.NewPolicy()}
	s := &System{Wiring: w}
	s.AddAgentOperator(1, "qq", "admin-a")

	require.NoError(t, w.policy.Check(authz.Principal{Platform: "qq", UserID: "admin-a", AgentID: 1, Role: authz.RoleUser}, "note_add"))
	err := w.policy.Check(authz.Principal{Platform: "qq", UserID: "admin-a", AgentID: 2, Role: authz.RoleUser}, "note_add")
	require.Error(t, err, "agent-scoped operator must not grant another agent")

	// Legacy global operator API keeps existing behavior.
	s.AddOperator("qq", "global-op")
	require.NoError(t, w.policy.Check(authz.Principal{Platform: "qq", UserID: "global-op", AgentID: 2, Role: authz.RoleUser}, "note_add"))
	assert.Equal(t, authz.RoleOperator, w.policy.ResolveRole(authz.Principal{Platform: "qq", UserID: "global-op"}))
}
