package authz

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAgentScopedOperatorDoesNotLeakAcrossAgents(t *testing.T) {
	p := NewPolicy()
	p.AddAgentOperator(1, "qq", "admin-a")

	// Admin of agent 1 is operator on agent 1 only.
	assert.Equal(t, RoleOperator, p.ResolveRole(Principal{Platform: "qq", UserID: "admin-a", AgentID: 1}))
	assert.NotEqual(t, RoleOperator, p.ResolveRole(Principal{Platform: "qq", UserID: "admin-a", AgentID: 2}),
		"agent A admin must not be operator on agent B")
	assert.NotEqual(t, RoleOperator, p.ResolveRole(Principal{Platform: "qq", UserID: "admin-a"}),
		"agent-scoped operator must fail closed for unscoped legacy principal")

	require.NoError(t, p.Check(Principal{Platform: "qq", UserID: "admin-a", AgentID: 1}, "note_add"))
	err := p.Check(Principal{Platform: "qq", UserID: "admin-a", AgentID: 2}, "note_add")
	require.Error(t, err, "operator tool must be denied on another agent")

	// Legacy global AddOperator still grants across agents (non-multi behavior
	// and host-configured operators remain unchanged).
	p.AddOperator("qq", "global-op")
	assert.Equal(t, RoleOperator, p.ResolveRole(Principal{Platform: "qq", UserID: "global-op", AgentID: 1}))
	assert.Equal(t, RoleOperator, p.ResolveRole(Principal{Platform: "qq", UserID: "global-op", AgentID: 2}))
	assert.Equal(t, RoleOperator, p.ResolveRole(Principal{Platform: "qq", UserID: "global-op"}))

	// Removing the scoped grant takes effect immediately.
	p.RemoveAgentOperator(1, "qq", "admin-a")
	assert.NotEqual(t, RoleOperator, p.ResolveRole(Principal{Platform: "qq", UserID: "admin-a", AgentID: 1}))
}
