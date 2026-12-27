package webui

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wzai/wzai/internal/db"
)

func TestWebBaseURLNormalizationAndLinks(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"", "http://127.0.0.1:8080"},
		{":8080", "http://127.0.0.1:8080"},
		{"0.0.0.0:9090", "http://127.0.0.1:9090"},
		{"[::]:9091", "http://127.0.0.1:9091"},
		{"127.0.0.1:8080", "http://127.0.0.1:8080"},
		{"http://127.0.0.1:8080", "http://127.0.0.1:8080"},
		{"http://0.0.0.0:8080", "http://127.0.0.1:8080"},
		{"https://example.com", "https://example.com"},
		{"https://example.com:8443/base", "https://example.com:8443"},
		{"localhost:9000", "http://localhost:9000"},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, NormalizeWebBaseURL(tc.raw), "raw=%q", tc.raw)
	}
	assert.Equal(t, "http://127.0.0.1:8080", WebUIBaseURLFromConfig(nil))
	assert.Equal(t, "http://127.0.0.1:7777", WebUIBaseURLFromConfig(map[string]any{
		"webui": map[string]any{"addr": "0.0.0.0:7777"},
	}))
	assert.Equal(t, "http://192.168.1.5:8080", WebUIBaseURLFromConfig(map[string]any{
		"webui": map[string]any{"addr": "192.168.1.5:8080"},
	}))
	link := BuildIMAuthURL("0.0.0.0:9090", "tok123")
	assert.Equal(t, "http://127.0.0.1:9090/auth/im?token=tok123", link)
	assert.Equal(t,
		"http://127.0.0.1:9090/agents/7/groups/qq/g-1",
		BuildGroupManageURL("http://127.0.0.1:9090", 7, "qq", "g-1"))
}

func TestAuthBotsDBBindLookupPlatformScopingAndLoginToken(t *testing.T) {
	e := newDBTestEnv(t)
	e.createUser(t, "alice", "alice-pw", "viewer")
	e.createUser(t, "bob", "bob-pw", "viewer")
	auth := e.svc.AuthBots()
	require.True(t, auth.IsDB())

	// Platform-prefixed user id is canonicalized; platform is normalized.
	require.NoError(t, auth.AdminBindSocial("alice", "QQ", "qq:1001", "AliceQQ"))
	info, ok := auth.LookupAccount("qq", "1001")
	require.True(t, ok)
	assert.Equal(t, "alice", info.Username)
	assert.Equal(t, "active", info.Status)
	assert.False(t, info.IsRoot)
	assert.True(t, info.HasPassword)
	assert.True(t, info.DB)
	assert.NotEmpty(t, info.Identities)
	// Lookup with different case/prefix also resolves.
	_, ok = auth.LookupAccount("QQ", "qq:1001")
	assert.True(t, ok)

	// Platform scoping: same raw id on another platform is not bound.
	_, ok = auth.LookupAccount("discord", "1001")
	assert.False(t, ok)
	// Same userID on another platform can be bound independently.
	require.NoError(t, auth.AdminBindSocial("alice", "discord", "1001", "AliceDC"))
	_, ok = auth.LookupAccount("discord", "1001")
	assert.True(t, ok)

	// Duplicate binding to another account is rejected.
	err := auth.AdminBindSocial("bob", "qq", "1001", "BobQQ")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrAlreadyBound), "err=%v", err)
	bobInfo, ok := auth.LookupAccount("qq", "1001")
	require.True(t, ok)
	assert.Equal(t, "alice", bobInfo.Username)

	// IssueLogin in DB mode mints a single-use im_login token with a landing URL.
	e.svc.SetWebBaseURL("0.0.0.0:9123")
	grant := auth.IssueLogin("qq", "1001")
	require.NotNil(t, grant)
	assert.True(t, grant.OneTime)
	assert.Equal(t, "im_login", grant.Purpose)
	assert.Equal(t, "alice", grant.Username)
	assert.True(t, grant.ExpiresAt.After(time.Now()))
	assert.True(t, strings.HasPrefix(grant.LoginURL, "http://127.0.0.1:9123/auth/im?token="), grant.LoginURL)
	assert.Contains(t, grant.LoginURL, grant.Token)

	// Redeem returns a usable session and the token is single-use.
	code, env := callAPI(t, e.h, "POST", "/api/auth/im-token/redeem", "", map[string]any{"token": grant.Token})
	require.Equal(t, 200, code, "%+v", env)
	redeemed := dataMap(t, env)
	assert.Equal(t, "im_login", redeemed["purpose"])
	sessTok, _ := redeemed["token"].(string)
	require.NotEmpty(t, sessTok)
	code, _ = callAPI(t, e.h, "GET", "/api/auth/me", sessTok, nil)
	require.Equal(t, 200, code)
	code, _ = callAPI(t, e.h, "POST", "/api/auth/im-token/redeem", "", map[string]any{"token": grant.Token})
	assert.Equal(t, 400, code, "im_login token must be single-use")

	// Pending/disabled accounts never get a login token.
	aliceID := e.lookupID(t, "alice")
	_, err = e.svc.accounts.SetUserStatus(aliceID, "pending")
	require.NoError(t, err)
	pinfo, ok := auth.LookupAccount("qq", "1001")
	require.True(t, ok)
	assert.Equal(t, "pending", pinfo.Status)
	assert.Nil(t, auth.IssueLogin("qq", "1001"))
	_, err = e.svc.accounts.SetUserStatus(aliceID, "active")
	require.NoError(t, err)
	_, err = e.svc.accounts.SetUserDisabled(aliceID, true)
	require.NoError(t, err)
	assert.Nil(t, auth.IssueLogin("qq", "1001"))
	_, err = e.svc.accounts.SetUserDisabled(aliceID, false)
	require.NoError(t, err)

	// Unbind is platform scoped and idempotent for non-existent identities.
	require.NoError(t, auth.UnbindBySocial("qq", "1001"))
	_, ok = auth.LookupAccount("qq", "1001")
	assert.False(t, ok)
	_, ok = auth.LookupAccount("discord", "1001")
	assert.True(t, ok, "unbinding qq must not remove discord identity")
	require.NoError(t, auth.UnbindBySocial("qq", "does-not-exist"))

	// Link identity tokens remain single-use and purpose checked.
	rawLink, _, err := e.svc.accounts.IssueLinkIdentityToken(aliceID, "slack", "U1", "AliceSlack", time.Minute)
	require.NoError(t, err)
	aliceTok := e.login(t, "alice", "alice-pw")
	code, env = callAPI(t, e.h, "POST", "/api/auth/im-token/redeem", aliceTok, map[string]any{"token": rawLink})
	require.Equal(t, 200, code, "%+v", env)
	assert.Equal(t, "link_identity", dataMap(t, env)["purpose"])
	code, _ = callAPI(t, e.h, "POST", "/api/auth/im-token/redeem", aliceTok, map[string]any{"token": rawLink})
	assert.Equal(t, 400, code)
	// Using a link_identity token as im_login fails.
	rawLink2, _, err := e.svc.accounts.IssueLinkIdentityToken(aliceID, "slack", "U2", "", time.Minute)
	require.NoError(t, err)
	code, _ = callAPI(t, e.h, "POST", "/api/auth/im-token/redeem", "", map[string]any{"token": rawLink2})
	assert.Equal(t, 401, code)
}

func TestAuthBotsDBRegistrationPolicies(t *testing.T) {
	e := newDBTestEnv(t)
	auth := e.svc.AuthBots()
	setMode := func(mode string, requireApproval, imRequireApproval bool) {
		t.Helper()
		code, env := callAPI(t, e.h, "PUT", "/api/registration/settings", e.token, map[string]any{
			"mode": mode, "require_approval": requireApproval, "im_require_approval": imRequireApproval,
			"default_group": "viewer", "im_default_group": "viewer",
		})
		require.Equal(t, 200, code, "%+v", env)
	}
	createInvite := func(maxUses int) string {
		t.Helper()
		code, env := callAPI(t, e.h, "POST", "/api/invites", e.token, map[string]any{"max_uses": maxUses})
		require.Equal(t, 200, code, "%+v", env)
		return dataMap(t, env)["code"].(string)
	}

	// closed
	setMode("closed", false, false)
	assert.Equal(t, "closed", auth.RegistrationPolicy().Mode)
	_, err := auth.RegisterByIM("qq", "r-closed", "Closed", "", "")
	require.ErrorIs(t, err, ErrRegistrationClosed)

	// invite: missing / wrong / valid active
	setMode("invite", false, false)
	_, err = auth.RegisterByIM("qq", "r-inv-missing", "Inv", "", "")
	require.ErrorIs(t, err, ErrInviteCodeRequired)
	_, err = auth.RegisterByIM("qq", "r-inv-wrong", "Inv", "WRONGCODE", "")
	require.ErrorIs(t, err, ErrInviteCodeInvalid)
	code := createInvite(1)
	res, err := auth.RegisterByIM("qq", "r-inv-1", "InvUser", code, "")
	require.NoError(t, err)
	require.False(t, res.Pending)
	assert.Equal(t, "active", res.Status)
	require.NotNil(t, res.Grant)
	assert.True(t, res.Grant.OneTime)
	assert.Contains(t, res.Grant.LoginURL, "/auth/im?token=")
	// identity is bound and login token can be redeemed
	info, ok := auth.LookupAccount("qq", "r-inv-1")
	require.True(t, ok)
	assert.Equal(t, "qq_r-inv-1", info.Username)
	codeHTTP, env := callAPI(t, e.h, "POST", "/api/auth/im-token/redeem", "", map[string]any{"token": res.Grant.Token})
	require.Equal(t, 200, codeHTTP, "%+v", env)
	assert.Equal(t, "im_login", dataMap(t, env)["purpose"])
	// same invite exhausted for another identity
	_, err = auth.RegisterByIM("qq", "r-inv-2", "Inv2", code, "")
	require.ErrorIs(t, err, ErrInviteCodeInvalid)

	// invite + approval -> pending, then approve and login works
	setMode("invite", true, false)
	code2 := createInvite(1)
	pres, err := auth.RegisterByIM("qq", "r-pending", "PendingUser", code2, "")
	require.NoError(t, err)
	require.True(t, pres.Pending)
	assert.Equal(t, "pending", pres.Status)
	assert.Nil(t, pres.Grant)
	assert.Empty(t, pres.LoginURL)
	pinfo, ok := auth.LookupAccount("qq", "r-pending")
	require.True(t, ok)
	assert.Equal(t, "pending", pinfo.Status)
	assert.Nil(t, auth.IssueLogin("qq", "r-pending"))
	// approve through the root API
	codeHTTP, env = callAPI(t, e.h, "POST", fmt.Sprintf("/api/users/%d/approve", pres.UserID), e.token, nil)
	require.Equal(t, 200, codeHTTP, "%+v", env)
	grant := auth.IssueLogin("qq", "r-pending")
	require.NotNil(t, grant)
	assert.Equal(t, "im_login", grant.Purpose)

	// open mode (active) registers without invite
	setMode("open", false, false)
	ores, err := auth.RegisterByIM("qq", "r-open", "OpenUser", "", "")
	require.NoError(t, err)
	require.False(t, ores.Pending)
	require.NotNil(t, ores.Grant)
	_, ok = auth.LookupAccount("qq", "r-open")
	assert.True(t, ok)
	// open + approval -> pending
	setMode("open", true, false)
	opes, err := auth.RegisterByIM("qq", "r-open-pending", "OpenPending", "", "")
	require.NoError(t, err)
	assert.True(t, opes.Pending)
	assert.Equal(t, "pending", opes.Status)

	// im_auto without approval -> active
	setMode("im_auto", false, false)
	ires, err := auth.RegisterByIM("qq", "r-im-auto", "IMAutoUser", "", "")
	require.NoError(t, err)
	require.False(t, ires.Pending)
	require.NotNil(t, ires.Grant)
	assert.Equal(t, "im_login", ires.Grant.Purpose)
	// im_auto with approval -> pending, repeated pending stays pending
	setMode("im_auto", false, true)
	iper, err := auth.RegisterByIM("qq", "r-im-pending", "IMPending", "", "")
	require.NoError(t, err)
	require.True(t, iper.Pending)
	assert.Equal(t, "pending", iper.Status)
	// second call for same pending identity is blocked as pending via LookupAccount
	pinfo, ok = auth.LookupAccount("qq", "r-im-pending")
	require.True(t, ok)
	assert.Equal(t, "pending", pinfo.Status)
	// approve and verify login
	codeHTTP, env = callAPI(t, e.h, "POST", fmt.Sprintf("/api/users/%d/approve", iper.UserID), e.token, nil)
	require.Equal(t, 200, codeHTTP, "%+v", env)
	require.NotNil(t, auth.IssueLogin("qq", "r-im-pending"))

	// open mode duplicate derived username (existing active, unbound) errors.
	setMode("open", false, false)
	_, err = auth.RegisterByIM("qq", "r-dup", "Dup", "invite-ignored", "")
	require.NoError(t, err)
	// Trying to re-register same identity returns already bound.
	_, err = auth.RegisterByIM("qq", "r-dup", "Dup", "", "")
	require.ErrorIs(t, err, ErrAlreadyBound)
}

func TestAuthBotsDBGroupAdminGrantAndRedeemFlow(t *testing.T) {
	e := newDBTestEnv(t)
	aliceID := e.createUser(t, "alice", "alice-pw", "viewer")
	bobID := e.createUser(t, "bob", "bob-pw", "viewer")
	aliceTok := e.login(t, "alice", "alice-pw")
	auth := e.svc.AuthBots()
	e.svc.SetWebBaseURL("127.0.0.1:8888")

	require.NoError(t, auth.AdminBindSocial("alice", "qq", "1001", "AliceQQ"))
	require.NoError(t, auth.AdminBindSocial("bob", "qq", "2002", "BobQQ"))

	agentID := e.createAgent(t, aliceTok, "Grouped Agent")
	// Bind bot adapter qq / bot-1 to the agent.
	code, env := callAPI(t, e.h, "POST", fmt.Sprintf("/api/agents/%d/bots", agentID), aliceTok, map[string]any{
		"adapter": "qq", "platform": "qq", "bot_id": "bot-1",
	})
	require.Equal(t, 200, code, "%+v", env)

	// Resolve bot -> agent, and unique-agent fallback.
	agent, err := auth.ResolveGroupAgent("qq", "bot-1")
	require.NoError(t, err)
	assert.Equal(t, agentID, agent.ID)
	assert.Equal(t, "qq", agent.Platform)
	assert.True(t, agent.MatchedBot)
	agent2, err := auth.ResolveGroupAgent("qq", "unknown-bot")
	require.NoError(t, err)
	assert.Equal(t, agentID, agent2.ID)
	assert.False(t, agent2.MatchedBot)

	// Agent owner group admin grant.
	grant, err := auth.IssueGroupAdminGrant(agentID, "QQ", "qq:1001", "owner", "g-1")
	require.NoError(t, err)
	assert.Equal(t, "group_admin", grant.Purpose)
	assert.Equal(t, agentID, grant.AgentID)
	assert.Equal(t, "qq", grant.Platform)
	assert.Equal(t, "g-1", grant.GroupID)
	assert.True(t, grant.IsAgentAdmin)
	assert.True(t, strings.Contains(grant.LoginURL, "/auth/im?token="), grant.LoginURL)
	assert.Contains(t, grant.DirectURL, fmt.Sprintf("/agents/%d/groups/qq/g-1", agentID))
	assert.True(t, grant.ExpiresAt.After(time.Now()))

	// Redeem without a session returns a web session + scope + payload.
	code, env = callAPI(t, e.h, "POST", "/api/auth/im-token/redeem", "", map[string]any{"token": grant.Token})
	require.Equal(t, 200, code, "%+v", env)
	redeemed := dataMap(t, env)
	assert.Equal(t, "group_admin", redeemed["purpose"])
	sessTok, _ := redeemed["token"].(string)
	require.NotEmpty(t, sessTok, "group_admin token with ScopeUserID must yield a session")
	scope := redeemed["scope"].(map[string]any)
	assert.Equal(t, float64(agentID), scope["agent_id"])
	assert.Equal(t, "qq", scope["platform"])
	assert.Equal(t, "g-1", scope["group_id"])
	payload := redeemed["payload"].(map[string]any)
	assert.Equal(t, "1001", payload["im_user_id"])
	assert.Equal(t, "owner", payload["platform_role"])
	guidance := redeemed["guidance"].(map[string]any)
	assert.Contains(t, guidance["redirect"], fmt.Sprintf("/agents/%d/groups/qq/g-1", agentID))
	// Replay of the one-time token fails.
	code, _ = callAPI(t, e.h, "POST", "/api/auth/im-token/redeem", "", map[string]any{"token": grant.Token})
	assert.Equal(t, 400, code)
	// The returned session can write group config using bound identity proof.
	code, env = callAPI(t, e.h, "PUT", fmt.Sprintf("/api/agents/%d/groups/qq/g-1", agentID), sessTok, map[string]any{
		"settings":   map[string]any{"personality": "group persona", "trigger_keywords": []string{"hi"}},
		"im_user_id": "1001", "platform_role": "owner",
	})
	require.Equal(t, 200, code, "%+v", env)
	got := dataMap(t, env)
	assert.Equal(t, int(aliceID), int(got["updated_by"].(float64)))

	// Non-agent-member group admin can still get a scoped grant; redeem yields
	// a session and PUT works via bound identity + platform_role proof.
	grantBob, err := auth.IssueGroupAdminGrant(agentID, "qq", "2002", "admin", "g-2")
	require.NoError(t, err)
	assert.False(t, grantBob.IsAgentAdmin)
	assert.Empty(t, grantBob.AgentRole)
	code, env = callAPI(t, e.h, "POST", "/api/auth/im-token/redeem", "", map[string]any{"token": grantBob.Token})
	require.Equal(t, 200, code, "%+v", env)
	bobSess, _ := dataMap(t, env)["token"].(string)
	require.NotEmpty(t, bobSess)
	code, env = callAPI(t, e.h, "PUT", fmt.Sprintf("/api/agents/%d/groups/qq/g-2", agentID), bobSess, map[string]any{
		"settings":   map[string]any{"enabled": true},
		"im_user_id": "2002", "platform_role": "admin",
	})
	require.Equal(t, 200, code, "%+v", env)
	assert.Equal(t, int(bobID), int(dataMap(t, env)["updated_by"].(float64)))

	// Unbound identity cannot mint a grant.
	_, err = auth.IssueGroupAdminGrant(agentID, "qq", "9999", "owner", "g-3")
	require.ErrorIs(t, err, ErrIdentityNotBound)

	// Expired group_admin token is rejected on redeem.
	expGrant, err := auth.IssueGroupAdminGrant(agentID, "qq", "1001", "owner", "g-exp")
	require.NoError(t, err)
	require.NoError(t, e.gdb.Model(&db.OneTimeToken{}).Where("token_hash = ?", hashTokenForTest(expGrant.Token)).
		Update("expires_at", time.Now().Add(-time.Minute)).Error)
	code, _ = callAPI(t, e.h, "POST", "/api/auth/im-token/redeem", "", map[string]any{"token": expGrant.Token})
	assert.Equal(t, 400, code)
	// Wrong endpoint purpose: a group_admin token cannot be used as link_identity.
	linkGrant, err := auth.IssueGroupAdminGrant(agentID, "qq", "1001", "owner", "g-purpose")
	require.NoError(t, err)
	code, _ = callAPI(t, e.h, "POST", "/api/me/im-identities", aliceTok, map[string]any{"token": linkGrant.Token})
	assert.Equal(t, 400, code)

	// Ambiguous agent fallback when bot is not bound and multiple agents exist.
	e.createAgent(t, aliceTok, "Second Agent")
	_, err = auth.ResolveGroupAgent("qq", "bot-2")
	require.ErrorIs(t, err, ErrGroupAgentAmbiguous)
	_, err = auth.ResolveGroupAgent("qq", "bot-1")
	require.NoError(t, err, "explicit bot binding still resolves when multiple agents exist")
}
