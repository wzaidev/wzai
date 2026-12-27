package webui

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/wzai/wzai/internal/db"
)

type apiEnv struct {
	Code int             `json:"code"`
	Data json.RawMessage `json:"data"`
	Msg  string          `json:"msg"`
}

type dbTestEnv struct {
	svc   *Service
	gdb   *gorm.DB
	h     http.Handler
	root  *db.User
	token string
}

func newDBTestEnv(t *testing.T) *dbTestEnv {
	t.Helper()
	t.Setenv("WZAI_SECRET_KEY", "")
	gdb, err := db.OpenAt(filepath.Join(t.TempDir(), "webui-accounts.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	svc := New(nil, nil)
	t.Cleanup(svc.Shutdown)
	_, err = svc.EnableAuthDB(gdb, filepath.Join(t.TempDir(), "data", "webui"), t.TempDir())
	require.NoError(t, err)
	root, err := svc.accounts.BootstrapRoot("root", "Root#Pass1")
	require.NoError(t, err)
	env := &dbTestEnv{svc: svc, gdb: gdb, h: svc.Handler(), root: root}
	env.token = env.login(t, "root", "Root#Pass1")
	return env
}

func callAPI(t *testing.T, h http.Handler, method, path, token string, body any) (int, apiEnv) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		require.NoError(t, err)
		rdr = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rdr)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var env apiEnv
	_ = json.Unmarshal(rec.Body.Bytes(), &env)
	if rec.Code >= 400 && env.Code == 0 {
		t.Logf("%s %s -> %d body=%s", method, path, rec.Code, rec.Body.String())
	}
	return rec.Code, env
}

func (e *dbTestEnv) login(t *testing.T, username, password string) string {
	t.Helper()
	code, env := callAPI(t, e.h, "POST", "/api/auth/login", "", map[string]any{"username": username, "password": password})
	require.Equal(t, 200, code, "login %s failed: %+v", username, env)
	m := dataMap(t, env)
	tok, _ := m["token"].(string)
	require.NotEmpty(t, tok)
	return tok
}

func dataMap(t *testing.T, env apiEnv) map[string]any {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal(env.Data, &m), "data=%s", string(env.Data))
	return m
}

func dataList(t *testing.T, env apiEnv) []map[string]any {
	t.Helper()
	var l []map[string]any
	require.NoError(t, json.Unmarshal(env.Data, &l), "data=%s", string(env.Data))
	return l
}

func (e *dbTestEnv) createUser(t *testing.T, username, password, group string) uint {
	t.Helper()
	u, err := e.svc.accounts.CreateUser(username, password, group)
	require.NoError(t, err)
	return u.ID
}

func (e *dbTestEnv) createAgent(t *testing.T, token, name string) uint {
	t.Helper()
	code, env := callAPI(t, e.h, "POST", "/api/agents", token, map[string]any{"name": name})
	require.Equal(t, 200, code, "create agent: %+v", env)
	return uint(dataMap(t, env)["id"].(float64))
}

func TestDBRootSetupLoginAndMe(t *testing.T) {
	t.Setenv("WZAI_SECRET_KEY", "")
	gdb, err := db.OpenAt(filepath.Join(t.TempDir(), "setup-root.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	svc := New(nil, nil)
	t.Cleanup(svc.Shutdown)
	fresh, err := svc.EnableAuthDB(gdb, filepath.Join(t.TempDir(), "data", "webui"), t.TempDir())
	require.NoError(t, err)
	assert.True(t, fresh)

	// status before setup
	_, env := callAPI(t, svc.Handler(), "GET", "/api/auth/status", "", nil)
	assert.Equal(t, true, dataMap(t, env)["rootNeedsPassword"])

	// setup-root through legacy compatible endpoint writes DB root
	code, env := callAPI(t, svc.Handler(), "POST", "/api/auth/setup-root", "", map[string]any{"password": "Setup#Pw1"})
	require.Equal(t, 200, code, "%+v", env)
	sess := dataMap(t, env)
	token, _ := sess["token"].(string)
	require.NotEmpty(t, token)

	// second setup rejected
	code, _ = callAPI(t, svc.Handler(), "POST", "/api/auth/setup-root", "", map[string]any{"password": "again"})
	assert.Equal(t, 409, code)

	// login works with DB root
	code, env = callAPI(t, svc.Handler(), "POST", "/api/auth/login", "", map[string]any{"username": "root", "password": "Setup#Pw1"})
	require.Equal(t, 200, code)
	token2, _ := dataMap(t, env)["token"].(string)
	require.NotEmpty(t, token2)

	var row db.User
	require.NoError(t, gdb.Where("username = ?", "root").First(&row).Error)
	assert.True(t, row.IsRoot)
	assert.NotEmpty(t, row.PasswordHash)

	code, env = callAPI(t, svc.Handler(), "GET", "/api/auth/me", token2, nil)
	require.Equal(t, 200, code)
	me := dataMap(t, env)
	assert.Equal(t, true, me["is_root"])
	assert.NotNil(t, me["perms"])
	assert.NotNil(t, me["agents"])
	assert.NotNil(t, me["im_identities"])

	// logout invalidates token
	code, _ = callAPI(t, svc.Handler(), "POST", "/api/auth/logout", token2, nil)
	require.Equal(t, 200, code)
	code, _ = callAPI(t, svc.Handler(), "GET", "/api/auth/me", token2, nil)
	assert.Equal(t, 401, code)
}

func TestDBRegistrationSettingsInvitesApprovalAndLegacyCode(t *testing.T) {
	e := newDBTestEnv(t)
	aliceID := e.createUser(t, "alice", "alice-pw", "viewer")
	aliceTok := e.login(t, "alice", "alice-pw")

	// root-only settings
	code, _ := callAPI(t, e.h, "GET", "/api/registration/settings", aliceTok, nil)
	assert.Equal(t, 403, code)
	code, env := callAPI(t, e.h, "GET", "/api/registration/settings", e.token, nil)
	require.Equal(t, 200, code)
	assert.Equal(t, "closed", dataMap(t, env)["mode"])

	// closed rejects direct registration
	code, _ = callAPI(t, e.h, "POST", "/api/auth/register", "", map[string]any{"username": "u0", "password": "pw"})
	assert.Equal(t, 403, code)

	// open + approval
	code, env = callAPI(t, e.h, "PUT", "/api/registration/settings", e.token, map[string]any{
		"mode": "open", "require_approval": true, "default_group": "viewer",
	})
	require.Equal(t, 200, code, "%+v", env)
	code, env = callAPI(t, e.h, "POST", "/api/auth/register", "", map[string]any{"username": "pending-user", "password": "pw"})
	require.Equal(t, 200, code, "%+v", env)
	reg := dataMap(t, env)
	assert.Equal(t, "pending", reg["status"])
	_, hasToken := reg["token"]
	assert.False(t, hasToken)
	pid := uint(reg["user"].(map[string]any)["id"].(float64))
	code, _ = callAPI(t, e.h, "POST", "/api/auth/login", "", map[string]any{"username": "pending-user", "password": "pw"})
	assert.Equal(t, 403, code)
	// approve
	code, _ = callAPI(t, e.h, "POST", fmt.Sprintf("/api/users/%d/approve", pid), e.token, nil)
	require.Equal(t, 200, code)
	tok := e.login(t, "pending-user", "pw")
	require.NotEmpty(t, tok)

	// invite mode
	code, _ = callAPI(t, e.h, "PUT", "/api/registration/settings", e.token, map[string]any{
		"mode": "invite", "require_approval": false, "default_group": "viewer",
	})
	require.Equal(t, 200, code)
	code, env = callAPI(t, e.h, "POST", "/api/invites", e.token, map[string]any{"max_uses": 1, "note": "for bob"})
	require.Equal(t, 200, code, "%+v", env)
	inv := dataMap(t, env)
	inviteCode := inv["code"].(string)
	inviteID := uint(inv["id"].(float64))

	// missing/wrong invite rejected
	code, _ = callAPI(t, e.h, "POST", "/api/auth/register", "", map[string]any{"username": "bob", "password": "bob-pw"})
	assert.Equal(t, 400, code)
	code, env = callAPI(t, e.h, "POST", "/api/auth/register", "", map[string]any{"username": "bob", "password": "bob-pw", "invite_code": inviteCode})
	require.Equal(t, 200, code, "%+v", env)
	bobTok, _ := dataMap(t, env)["token"].(string)
	require.NotEmpty(t, bobTok)
	// exhausted
	code, _ = callAPI(t, e.h, "POST", "/api/auth/register", "", map[string]any{"username": "bob2", "password": "pw", "invite_code": inviteCode})
	assert.Equal(t, 400, code)
	// invite list/revoke/delete
	code, env = callAPI(t, e.h, "GET", "/api/invites", e.token, nil)
	require.Equal(t, 200, code)
	assert.Len(t, dataList(t, env), 1)
	code, _ = callAPI(t, e.h, "POST", fmt.Sprintf("/api/invites/%d/revoke", inviteID), e.token, nil)
	require.Equal(t, 200, code)
	code, _ = callAPI(t, e.h, "DELETE", fmt.Sprintf("/api/invites/%d", inviteID), e.token, nil)
	require.Equal(t, 200, code)

	// im_auto mode
	code, _ = callAPI(t, e.h, "PUT", "/api/registration/settings", e.token, map[string]any{
		"mode": "im_auto", "im_require_approval": false, "im_default_group": "viewer",
	})
	require.Equal(t, 200, code)
	code, env = callAPI(t, e.h, "POST", "/api/auth/register", "", map[string]any{
		"username": "im-user", "password": "pw", "platform": "qq", "im_user_id": "im-42", "im_auto": true,
	})
	require.Equal(t, 200, code, "%+v", env)
	imTok, _ := dataMap(t, env)["token"].(string)
	require.NotEmpty(t, imTok)
	code, env = callAPI(t, e.h, "GET", "/api/auth/me", imTok, nil)
	require.Equal(t, 200, code)
	ids := dataMap(t, env)["im_identities"].([]any)
	require.Len(t, ids, 1)

	// legacy bot registration code still works even in any mode (switch closed first)
	code, _ = callAPI(t, e.h, "PUT", "/api/registration/settings", e.token, map[string]any{"mode": "closed"})
	require.Equal(t, 200, code)
	botCode := e.svc.AuthBots().IssueRegister("onebotv11", "998877", "Legacy")
	require.NotEmpty(t, botCode.Code)
	code, env = callAPI(t, e.h, "POST", "/api/auth/register", "", map[string]any{"code": botCode.Code, "username": "legacy-user", "password": "pw"})
	require.Equal(t, 200, code, "%+v", env)
	legacyTok, _ := dataMap(t, env)["token"].(string)
	require.NotEmpty(t, legacyTok)
	// replay rejected
	code, _ = callAPI(t, e.h, "POST", "/api/auth/register", "", map[string]any{"code": botCode.Code, "username": "legacy2", "password": "pw"})
	assert.Equal(t, 403, code)
	_ = aliceID
}

func TestDBUsersAdminDisableRoleAndAudit(t *testing.T) {
	e := newDBTestEnv(t)
	// create via legacy compatible endpoint
	code, env := callAPI(t, e.h, "POST", "/api/users", e.token, map[string]any{"name": "alice", "password": "alice-pw", "group": "viewer"})
	require.Equal(t, 200, code, "%+v", env)
	aliceID := uint(dataMap(t, env)["id"].(float64))
	code, env = callAPI(t, e.h, "POST", "/api/users", e.token, map[string]any{"name": "superadmin", "password": "adm-pw", "group": "super"})
	require.Equal(t, 200, code, "%+v", env)
	admTok := e.login(t, "superadmin", "adm-pw")
	aliceTok := e.login(t, "alice", "alice-pw")

	// list users through legacy endpoint works in DB mode
	code, env = callAPI(t, e.h, "GET", "/api/users", e.token, nil)
	require.Equal(t, 200, code)
	assert.GreaterOrEqual(t, len(dataList(t, env)), 3)

	// non-root admin cannot modify root
	code, _ = callAPI(t, e.h, "PATCH", fmt.Sprintf("/api/users/%d", e.root.ID), admTok, map[string]any{"password": "hacked"})
	assert.Equal(t, 403, code)
	code, _ = callAPI(t, e.h, "DELETE", fmt.Sprintf("/api/users/%d", e.root.ID), admTok, nil)
	assert.Equal(t, 409, code)

	// root PATCH password + role
	code, env = callAPI(t, e.h, "PATCH", fmt.Sprintf("/api/users/%d", aliceID), e.token, map[string]any{
		"password": "alice-new", "group": "op", "display_name": "Alice A",
	})
	require.Equal(t, 200, code, "%+v", env)
	assert.Equal(t, "op", dataMap(t, env)["group"])
	code, _ = callAPI(t, e.h, "POST", "/api/auth/login", "", map[string]any{"username": "alice", "password": "alice-pw"})
	assert.Equal(t, 403, code)
	aliceTok = e.login(t, "alice", "alice-new")

	// non-root admin cannot grant super
	code, _ = callAPI(t, e.h, "PATCH", fmt.Sprintf("/api/users/%d", aliceID), admTok, map[string]any{"group": "super"})
	assert.Equal(t, 403, code)

	// disable / enable
	code, _ = callAPI(t, e.h, "POST", fmt.Sprintf("/api/users/%d/disable", aliceID), e.token, nil)
	require.Equal(t, 200, code)
	code, _ = callAPI(t, e.h, "GET", "/api/auth/me", aliceTok, nil)
	assert.Equal(t, 401, code)
	code, _ = callAPI(t, e.h, "POST", "/api/auth/login", "", map[string]any{"username": "alice", "password": "alice-new"})
	assert.Equal(t, 403, code)
	code, _ = callAPI(t, e.h, "POST", fmt.Sprintf("/api/users/%d/enable", aliceID), e.token, nil)
	require.Equal(t, 200, code)
	code, _ = callAPI(t, e.h, "POST", fmt.Sprintf("/api/users/%d/enable", aliceID), admTok, nil)
	require.Equal(t, 200, code)

	// reset password endpoint
	code, _ = callAPI(t, e.h, "POST", fmt.Sprintf("/api/users/%d/reset-password", aliceID), e.token, map[string]any{"password": "alice-reset"})
	require.Equal(t, 200, code)
	e.login(t, "alice", "alice-reset")

	// user detail contains no hash
	code, env = callAPI(t, e.h, "GET", fmt.Sprintf("/api/users/%d", aliceID), e.token, nil)
	require.Equal(t, 200, code)
	detail := dataMap(t, env)
	assert.Equal(t, "Alice A", detail["display_name"])
	assert.Equal(t, true, detail["has_password"])
	assert.NotContains(t, string(env.Data), "$argon2id$")

	// audit logs include disable action and never contain password material
	code, env = callAPI(t, e.h, "GET", "/api/audit-logs?action=user.disable", e.token, nil)
	require.Equal(t, 200, code)
	logs := dataList(t, env)
	require.NotEmpty(t, logs)
	for _, l := range logs {
		assert.NotContains(t, l["detail"], "alice-new")
		assert.Equal(t, "user.disable", l["action"])
	}
	// non-root admin audit listing works (scoped)
	code, _ = callAPI(t, e.h, "GET", "/api/audit-logs", admTok, nil)
	assert.Equal(t, 200, code)

	// delete user via existing endpoint
	code, _ = callAPI(t, e.h, "DELETE", fmt.Sprintf("/api/users/%d", aliceID), e.token, nil)
	require.Equal(t, 200, code)
	code, _ = callAPI(t, e.h, "POST", "/api/auth/login", "", map[string]any{"username": "alice", "password": "alice-reset"})
	assert.Equal(t, 403, code)
}

func TestDBAgentsMembersBotsTransferAndReveal(t *testing.T) {
	e := newDBTestEnv(t)
	e.createUser(t, "alice", "alice-pw", "viewer")
	e.createUser(t, "bob", "bob-pw", "viewer")
	e.createUser(t, "carol", "carol-pw", "viewer")
	aliceTok := e.login(t, "alice", "alice-pw")
	bobTok := e.login(t, "bob", "bob-pw")
	carolTok := e.login(t, "carol", "carol-pw")

	code, env := callAPI(t, e.h, "POST", "/api/agents", aliceTok, map[string]any{
		"name": "Agent A", "description": "d", "config": map[string]any{"api_key": "sk-agent-secret", "model": "m1"},
	})
	require.Equal(t, 200, code, "%+v", env)
	ag := dataMap(t, env)
	aid := uint(ag["id"].(float64))
	assert.Equal(t, "********", ag["config"].(map[string]any)["api_key"])
	assert.Equal(t, "m1", ag["config"].(map[string]any)["model"])
	var stored db.Agent
	require.NoError(t, e.gdb.First(&stored, aid).Error)
	assert.NotContains(t, stored.Config, "sk-agent-secret")

	// root lists all agents
	code, env = callAPI(t, e.h, "GET", "/api/agents", e.token, nil)
	require.Equal(t, 200, code)
	assert.GreaterOrEqual(t, len(dataList(t, env)), 1)

	// stranger cannot see
	code, _ = callAPI(t, e.h, "GET", fmt.Sprintf("/api/agents/%d", aid), bobTok, nil)
	assert.Equal(t, 403, code)
	// owner adds bob viewer, carol admin
	code, env = callAPI(t, e.h, "POST", fmt.Sprintf("/api/agents/%d/members", aid), aliceTok, map[string]any{"username": "bob", "role": "viewer"})
	require.Equal(t, 200, code, "%+v", env)
	bobID := uint(dataMap(t, env)["user_id"].(float64))
	code, _ = callAPI(t, e.h, "POST", fmt.Sprintf("/api/agents/%d/members", aid), aliceTok, map[string]any{"username": "carol", "role": "admin"})
	require.Equal(t, 200, code)
	// duplicate member 409
	code, _ = callAPI(t, e.h, "POST", fmt.Sprintf("/api/agents/%d/members", aid), aliceTok, map[string]any{"username": "bob", "role": "viewer"})
	assert.Equal(t, 409, code)

	// viewer read ok, write forbidden
	code, _ = callAPI(t, e.h, "GET", fmt.Sprintf("/api/agents/%d", aid), bobTok, nil)
	require.Equal(t, 200, code)
	code, _ = callAPI(t, e.h, "PATCH", fmt.Sprintf("/api/agents/%d", aid), bobTok, map[string]any{"description": "no"})
	assert.Equal(t, 403, code)
	code, _ = callAPI(t, e.h, "GET", fmt.Sprintf("/api/agents/%d/members", aid), bobTok, nil)
	require.Equal(t, 200, code)

	// admin (carol) can update, viewer cannot add member; admin cannot manage members
	code, env = callAPI(t, e.h, "PATCH", fmt.Sprintf("/api/agents/%d", aid), carolTok, map[string]any{"description": "carol-desc"})
	require.Equal(t, 200, code, "%+v", env)
	assert.Equal(t, "carol-desc", dataMap(t, env)["description"])
	code, _ = callAPI(t, e.h, "POST", fmt.Sprintf("/api/agents/%d/members", aid), carolTok, map[string]any{"username": "bob", "role": "admin"})
	assert.Equal(t, 403, code)
	code, _ = callAPI(t, e.h, "POST", fmt.Sprintf("/api/agents/%d/members", aid), bobTok, map[string]any{"username": "bob", "role": "admin"})
	assert.Equal(t, 403, code)

	// owner patch member role
	code, env = callAPI(t, e.h, "PATCH", fmt.Sprintf("/api/agents/%d/members/%d", aid, bobID), aliceTok, map[string]any{"role": "admin"})
	require.Equal(t, 200, code, "%+v", env)
	assert.Equal(t, "admin", dataMap(t, env)["role"])

	// bots: admin binds with masked config; duplicate across agents rejected; unbind
	code, env = callAPI(t, e.h, "POST", fmt.Sprintf("/api/agents/%d/bots", aid), bobTok, map[string]any{
		"adapter": "onebot", "platform": "qq", "bot_id": "10001", "config": map[string]any{"token": "bot-secret-token"},
	})
	require.Equal(t, 200, code, "%+v", env)
	bot := dataMap(t, env)
	botRowID := uint(bot["id"].(float64))
	assert.Equal(t, "********", bot["config"].(map[string]any)["token"])
	var storedBot db.AgentBot
	require.NoError(t, e.gdb.First(&storedBot, botRowID).Error)
	assert.NotContains(t, storedBot.Config, "bot-secret-token")

	code, env = callAPI(t, e.h, "POST", "/api/agents", aliceTok, map[string]any{"name": "Agent B"})
	require.Equal(t, 200, code)
	aid2 := uint(dataMap(t, env)["id"].(float64))
	code, _ = callAPI(t, e.h, "POST", fmt.Sprintf("/api/agents/%d/bots", aid2), aliceTok, map[string]any{
		"adapter": "onebot", "platform": "qq", "bot_id": "10001",
	})
	assert.Equal(t, 409, code)
	code, env = callAPI(t, e.h, "GET", fmt.Sprintf("/api/agents/%d/bots", aid), bobTok, nil)
	require.Equal(t, 200, code)
	assert.Len(t, dataList(t, env), 1)
	code, _ = callAPI(t, e.h, "DELETE", fmt.Sprintf("/api/agents/%d/bots/%d", aid, botRowID), bobTok, nil)
	require.Equal(t, 200, code)
	code, env = callAPI(t, e.h, "GET", fmt.Sprintf("/api/agents/%d/bots", aid), bobTok, nil)
	require.Equal(t, 200, code)
	assert.Len(t, dataList(t, env), 0)

	// root PATCH sensitive config requires password confirmation
	code, _ = callAPI(t, e.h, "PATCH", fmt.Sprintf("/api/agents/%d", aid), e.token, map[string]any{"config": map[string]any{"api_key": "sk-root-edit"}})
	assert.Equal(t, 403, code)
	code, _ = callAPI(t, e.h, "PATCH", fmt.Sprintf("/api/agents/%d", aid), e.token, map[string]any{"config": map[string]any{"api_key": "sk-root-edit"}, "password": "wrong"})
	assert.Equal(t, 403, code)
	code, env = callAPI(t, e.h, "PATCH", fmt.Sprintf("/api/agents/%d", aid), e.token, map[string]any{"config": map[string]any{"api_key": "sk-root-edit"}, "password": "Root#Pass1"})
	require.Equal(t, 200, code, "%+v", env)

	// reveal config requires password
	code, _ = callAPI(t, e.h, "POST", fmt.Sprintf("/api/agents/%d/config/reveal", aid), bobTok, map[string]any{"password": "wrong"})
	assert.Equal(t, 403, code)
	code, env = callAPI(t, e.h, "POST", fmt.Sprintf("/api/agents/%d/config/reveal", aid), bobTok, map[string]any{"password": "bob-pw"})
	require.Equal(t, 200, code, "%+v", env)
	assert.Equal(t, "sk-root-edit", dataMap(t, env)["config"].(map[string]any)["api_key"])

	// transfer ownership to bob (alice owner)
	code, env = callAPI(t, e.h, "POST", fmt.Sprintf("/api/agents/%d/transfer", aid), aliceTok, map[string]any{"username": "bob"})
	require.Equal(t, 200, code, "%+v", env)
	assert.Equal(t, bobID, uint(dataMap(t, env)["owner_user_id"].(float64)))
	// old owner can no longer delete; new owner can
	code, _ = callAPI(t, e.h, "DELETE", fmt.Sprintf("/api/agents/%d", aid), aliceTok, nil)
	assert.Equal(t, 403, code)
	code, _ = callAPI(t, e.h, "DELETE", fmt.Sprintf("/api/agents/%d", aid), bobTok, nil)
	require.Equal(t, 200, code)

	// agent invite flow for second agent
	aliceTok = e.login(t, "alice", "alice-pw")
	bobTok = e.login(t, "bob", "bob-pw")
	code, env = callAPI(t, e.h, "POST", fmt.Sprintf("/api/agents/%d/invites", aid2), aliceTok, map[string]any{"role": "viewer"})
	require.Equal(t, 200, code, "%+v", env)
	inviteTok := dataMap(t, env)["token"].(string)
	code, env = callAPI(t, e.h, "POST", "/api/agents/invites/accept", bobTok, map[string]any{"token": inviteTok})
	require.Equal(t, 200, code, "%+v", env)
	code, _ = callAPI(t, e.h, "GET", fmt.Sprintf("/api/agents/%d", aid2), bobTok, nil)
	require.Equal(t, 200, code)

	// audit logs contain agent/config reveal actions with no secret detail
	code, env = callAPI(t, e.h, "GET", fmt.Sprintf("/api/audit-logs?agent_id=%d", aid), e.token, nil)
	require.Equal(t, 200, code)
	logs := dataList(t, env)
	foundReveal := false
	for _, l := range logs {
		assert.NotContains(t, fmt.Sprint(l["detail"]), "sk-root-edit")
		assert.NotContains(t, fmt.Sprint(l["detail"]), "sk-agent-secret")
		if l["action"] == "agent.config.reveal" {
			foundReveal = true
		}
	}
	assert.True(t, foundReveal)
}

func TestDBIMIdentitiesMergeTokensAndGroupAdmin(t *testing.T) {
	e := newDBTestEnv(t)
	aliceID := e.createUser(t, "alice", "alice-pw", "viewer")
	bobID := e.createUser(t, "bob", "bob-pw", "viewer")
	aliceTok := e.login(t, "alice", "alice-pw")
	bobTok := e.login(t, "bob", "bob-pw")

	// bind on multiple platforms with same IM id
	code, env := callAPI(t, e.h, "POST", "/api/me/im-identities", aliceTok, map[string]any{"platform": "qq", "im_user_id": "111", "nickname": "AQQ"})
	require.Equal(t, 200, code, "%+v", env)
	code, _ = callAPI(t, e.h, "POST", "/api/me/im-identities", aliceTok, map[string]any{"platform": "discord", "im_user_id": "111"})
	require.Equal(t, 200, code)
	code, env = callAPI(t, e.h, "GET", "/api/me/im-identities", aliceTok, nil)
	require.Equal(t, 200, code)
	assert.Len(t, dataList(t, env), 2)
	// same platform+id on bob conflicts
	code, _ = callAPI(t, e.h, "POST", "/api/me/im-identities", bobTok, map[string]any{"platform": "qq", "im_user_id": "111"})
	assert.Equal(t, 409, code)
	// bob binds telegram, alice merges it
	code, _ = callAPI(t, e.h, "POST", "/api/me/im-identities", bobTok, map[string]any{"platform": "telegram", "im_user_id": "222"})
	require.Equal(t, 200, code)
	code, env = callAPI(t, e.h, "POST", "/api/me/im-identities/merge", aliceTok, map[string]any{"platform": "telegram", "im_user_id": "222", "nickname": "Merged"})
	require.Equal(t, 200, code, "%+v", env)
	assert.Equal(t, aliceID, uint(dataMap(t, env)["user_id"].(float64)))
	u, _, err := e.svc.accounts.ResolveIMIdentity("telegram", "222")
	require.NoError(t, err)
	assert.Equal(t, aliceID, u.ID)
	// alice unbinds own; bob cannot unbind alice's remaining identity
	code, _ = callAPI(t, e.h, "DELETE", "/api/me/im-identities/qq/111", aliceTok, nil)
	require.Equal(t, 200, code)
	code, _ = callAPI(t, e.h, "DELETE", "/api/me/im-identities/discord/111", bobTok, nil)
	assert.Equal(t, 403, code)
	// bob's telegram no longer in his list
	code, env = callAPI(t, e.h, "GET", "/api/me/im-identities", bobTok, nil)
	require.Equal(t, 200, code)
	assert.Len(t, dataList(t, env), 0)

	// link_identity token via /api/me/im-identities
	raw, _, err := e.svc.accounts.IssueLinkIdentityToken(aliceID, "wechat", "wx-1", "AWX", time.Minute)
	require.NoError(t, err)
	code, env = callAPI(t, e.h, "POST", "/api/me/im-identities", aliceTok, map[string]any{"token": raw})
	require.Equal(t, 200, code, "%+v", env)
	assert.Equal(t, "wx-1", dataMap(t, env)["im_user_id"])
	// replay fails
	code, _ = callAPI(t, e.h, "POST", "/api/me/im-identities", aliceTok, map[string]any{"token": raw})
	assert.Equal(t, 400, code)

	// im_login one-time token redeem -> session -> usable -> single use
	rawLogin, _, err := e.svc.accounts.IssueIMLoginToken(bobID, "qq", "bob-im", time.Minute)
	require.NoError(t, err)
	code, env = callAPI(t, e.h, "POST", "/api/auth/im-token/redeem", "", map[string]any{"token": rawLogin})
	require.Equal(t, 200, code, "%+v", env)
	redeemed := dataMap(t, env)
	assert.Equal(t, "im_login", redeemed["purpose"])
	loginTok, _ := redeemed["token"].(string)
	require.NotEmpty(t, loginTok)
	code, _ = callAPI(t, e.h, "GET", "/api/auth/me", loginTok, nil)
	require.Equal(t, 200, code)
	code, _ = callAPI(t, e.h, "POST", "/api/auth/im-token/redeem", "", map[string]any{"token": rawLogin})
	assert.Equal(t, 400, code)
	// expired token
	rawExp, _, err := e.svc.accounts.IssueIMLoginToken(bobID, "qq", "bob-im", time.Minute)
	require.NoError(t, err)
	require.NoError(t, e.gdb.Model(&db.OneTimeToken{}).Where("token_hash = ?", hashTokenForTest(rawExp)).Update("expires_at", time.Now().Add(-time.Minute)).Error)
	code, _ = callAPI(t, e.h, "POST", "/api/auth/im-token/redeem", "", map[string]any{"token": rawExp})
	assert.Equal(t, 400, code)
	// link_identity token redeem requires auth and binds to caller
	rawLink, _, err := e.svc.accounts.IssueLinkIdentityToken(bobID, "slack", "U1", "BobSlack", time.Minute)
	require.NoError(t, err)
	code, _ = callAPI(t, e.h, "POST", "/api/auth/im-token/redeem", "", map[string]any{"token": rawLink})
	assert.Equal(t, 401, code)
	rawLink, _, err = e.svc.accounts.IssueLinkIdentityToken(bobID, "slack", "U1", "BobSlack", time.Minute)
	require.NoError(t, err)
	code, env = callAPI(t, e.h, "POST", "/api/auth/im-token/redeem", bobTok, map[string]any{"token": rawLink})
	require.Equal(t, 200, code, "%+v", env)
	assert.Equal(t, "link_identity", dataMap(t, env)["purpose"])

	// group admin token redeem + group settings write by non-member group admin
	agentID := e.createAgent(t, aliceTok, "Grouped")
	rawGA, _, err := e.svc.accounts.IssueGroupAdminToken(agentID, "qq", "g-1", "im-boss", "owner", aliceID, time.Minute)
	require.NoError(t, err)
	code, env = callAPI(t, e.h, "POST", "/api/agents/"+fmt.Sprint(agentID)+"/groups/qq/g-1/verify-admin", babToken(bobTok), map[string]any{"im_user_id": "im-boss", "platform_role": "owner"})
	require.Equal(t, 200, code)
	assert.Equal(t, true, dataMap(t, env)["is_admin"])
	code, env = callAPI(t, e.h, "POST", "/api/auth/im-token/redeem", "", map[string]any{"token": rawGA})
	require.Equal(t, 200, code, "%+v", env)
	assert.Equal(t, "group_admin", dataMap(t, env)["purpose"])

	rawGA2, _, err := e.svc.accounts.IssueGroupAdminToken(agentID, "qq", "g-1", "im-boss", "owner", aliceID, time.Minute)
	require.NoError(t, err)
	code, env = callAPI(t, e.h, "PUT", "/api/agents/"+fmt.Sprint(agentID)+"/groups/qq/g-1", bobTok, map[string]any{
		"token": rawGA2, "settings": map[string]any{"enabled": true, "reply_style": "short"},
	})
	require.Equal(t, 200, code, "%+v", env)
	assert.Equal(t, "short", dataMap(t, env)["settings"].(map[string]any)["reply_style"])
	// replaying the consumed group admin token fails
	rawGA3, _, err := e.svc.accounts.IssueGroupAdminToken(agentID, "qq", "g-2", "im-boss", "owner", aliceID, time.Minute)
	require.NoError(t, err)
	code, _ = callAPI(t, e.h, "PUT", "/api/agents/"+fmt.Sprint(agentID)+"/groups/qq/g-2", bobTok, map[string]any{
		"token": rawGA3, "settings": map[string]any{"enabled": true},
	})
	require.Equal(t, 200, code)
	code, _ = callAPI(t, e.h, "PUT", "/api/agents/"+fmt.Sprint(agentID)+"/groups/qq/g-2", bobTok, map[string]any{
		"token": rawGA3, "settings": map[string]any{"enabled": false},
	})
	assert.Equal(t, 403, code)
}

func babToken(tok string) string { return tok }

func TestDBGroupSettingsSandboxRevealAndAudit(t *testing.T) {
	e := newDBTestEnv(t)
	ownerID := e.createUser(t, "owner", "owner-pw", "viewer")
	e.createUser(t, "admin", "admin-pw", "viewer")
	viewerID := e.createUser(t, "viewer", "viewer-pw", "viewer")
	ownerTok := e.login(t, "owner", "owner-pw")
	adminTok := e.login(t, "admin", "admin-pw")
	viewerTok := e.login(t, "viewer", "viewer-pw")
	agentID := e.createAgent(t, ownerTok, "Ops")
	code, _ := callAPI(t, e.h, "POST", fmt.Sprintf("/api/agents/%d/members", agentID), ownerTok, map[string]any{"username": "admin", "role": "admin"})
	require.Equal(t, 200, code)
	code, _ = callAPI(t, e.h, "POST", fmt.Sprintf("/api/agents/%d/members", agentID), ownerTok, map[string]any{"username": "viewer", "role": "viewer"})
	require.Equal(t, 200, code)

	// group settings: whitelist + encryption + mask
	base := fmt.Sprintf("/api/agents/%d/groups/qq/g1", agentID)
	code, _ = callAPI(t, e.h, "PUT", base, viewerTok, map[string]any{"settings": map[string]any{"enabled": true}})
	assert.Equal(t, 403, code)
	code, _ = callAPI(t, e.h, "PUT", base, adminTok, map[string]any{"settings": map[string]any{"bogus": 1}})
	assert.Equal(t, 400, code)
	code, env := callAPI(t, e.h, "PUT", base, adminTok, map[string]any{
		"settings": map[string]any{
			"personality": "grp-persona", "trigger_probability": 0.5, "trigger_keywords": []string{"hi"}, "enabled": true,
		},
		"model": map[string]any{"provider": "deepseek", "base_url": "https://api.example", "model": "deepseek-chat", "api_key": "sk-group-1"},
	})
	require.Equal(t, 200, code, "%+v", env)
	g := dataMap(t, env)
	assert.Equal(t, float64(1), g["version"])
	model := g["model"].(map[string]any)
	assert.Equal(t, "********", model["api_key"])
	assert.Equal(t, true, model["has_api_key"])
	var row db.GroupSetting
	require.NoError(t, e.gdb.Where("agent_id = ? AND platform = ? AND group_id = ?", agentID, "qq", "g1").First(&row).Error)
	assert.NotContains(t, row.ModelAPIKeyEnc, "sk-group-1")
	assert.True(t, len(row.ModelAPIKeyEnc) > 0)
	// stored api key encrypted
	code, env = callAPI(t, e.h, "GET", base, viewerTok, nil)
	require.Equal(t, 200, code)
	assert.Equal(t, "********", dataMap(t, env)["model"].(map[string]any)["api_key"])
	// list includes version
	code, env = callAPI(t, e.h, "GET", fmt.Sprintf("/api/agents/%d/groups", agentID), viewerTok, nil)
	require.Equal(t, 200, code)
	assert.Len(t, dataList(t, env), 1)

	// verify-admin endpoint: platform role & bound identity fallback
	code, env = callAPI(t, e.h, "POST", base+"/verify-admin", viewerTok, map[string]any{"im_user_id": "x", "platform_role": "admin"})
	require.Equal(t, 200, code)
	assert.Equal(t, true, dataMap(t, env)["is_admin"])
	code, env = callAPI(t, e.h, "POST", base+"/verify-admin", viewerTok, map[string]any{"im_user_id": "x"})
	require.Equal(t, 200, code)
	assert.Equal(t, false, dataMap(t, env)["is_admin"])
	// bind admin's IM identity; fallback check succeeds
	_, err := e.svc.accounts.BindIMIdentity(e.lookupID(t, "admin"), "qq", "qq-admin-1", "")
	require.NoError(t, err)
	code, env = callAPI(t, e.h, "POST", base+"/verify-admin", viewerTok, map[string]any{"im_user_id": "qq-admin-1"})
	require.Equal(t, 200, code)
	assert.Equal(t, true, dataMap(t, env)["is_admin"])

	// reveal model key: viewer forbidden, admin wrong pwd forbidden, right pwd returns secret + audit
	code, _ = callAPI(t, e.h, "POST", base+"/reveal", viewerTok, map[string]any{"password": "viewer-pw"})
	assert.Equal(t, 403, code)
	code, _ = callAPI(t, e.h, "POST", base+"/reveal", adminTok, map[string]any{"password": "nope"})
	assert.Equal(t, 403, code)
	code, env = callAPI(t, e.h, "POST", base+"/reveal", adminTok, map[string]any{"password": "admin-pw"})
	require.Equal(t, 200, code, "%+v", env)
	assert.Equal(t, "sk-group-1", dataMap(t, env)["model"].(map[string]any)["api_key"])

	// delete group settings by viewer forbidden, owner ok
	code, _ = callAPI(t, e.h, "DELETE", base, viewerTok, nil)
	assert.Equal(t, 403, code)
	code, _ = callAPI(t, e.h, "DELETE", base, ownerTok, nil)
	require.Equal(t, 200, code)

	// sandboxes
	sbBase := fmt.Sprintf("/api/agents/%d/sandboxes", agentID)
	privKey := "-----BEGIN PRIVATE KEY-----\nSB-SECRET-KEY\n-----END PRIVATE KEY-----"
	code, _ = callAPI(t, e.h, "POST", sbBase, viewerTok, map[string]any{"name": "s1", "host": "h", "private_key": privKey})
	assert.Equal(t, 403, code)
	code, env = callAPI(t, e.h, "POST", sbBase, adminTok, map[string]any{
		"name": "prod", "host": "10.0.0.9", "port": 22, "user": "ops", "auth_type": "key",
		"private_key": privKey, "password": "sb-pw-secret", "working_dir": "/srv", "allow_network": true, "allowed_tools": []string{"bash"},
	})
	require.Equal(t, 200, code, "%+v", env)
	sb := dataMap(t, env)
	sbID := uint(sb["id"].(float64))
	assert.Equal(t, "********", sb["private_key"])
	assert.Equal(t, "********", sb["password"])
	var srow db.SandboxTarget
	require.NoError(t, e.gdb.First(&srow, sbID).Error)
	assert.NotContains(t, srow.PrivateKeyEnc, "SB-SECRET-KEY")
	assert.NotContains(t, srow.PasswordEnc, "sb-pw-secret")

	// viewer list masked
	code, env = callAPI(t, e.h, "GET", sbBase, viewerTok, nil)
	require.Equal(t, 200, code)
	sl := dataList(t, env)
	require.Len(t, sl, 1)
	assert.Equal(t, "********", sl[0]["private_key"])
	assert.NotContains(t, string(env.Data), "SB-SECRET-KEY")
	code, _ = callAPI(t, e.h, "GET", sbBase+"/"+fmt.Sprint(sbID), viewerTok, nil)
	require.Equal(t, 200, code)

	// reveal sandbox credential
	revealPath := sbBase + "/" + fmt.Sprint(sbID) + "/reveal"
	code, _ = callAPI(t, e.h, "POST", revealPath, viewerTok, map[string]any{"password": "viewer-pw"})
	assert.Equal(t, 403, code)
	code, _ = callAPI(t, e.h, "POST", revealPath, adminTok, map[string]any{"password": "wrong"})
	assert.Equal(t, 403, code)
	code, env = callAPI(t, e.h, "POST", revealPath, adminTok, map[string]any{"password": "admin-pw"})
	require.Equal(t, 200, code, "%+v", env)
	rev := dataMap(t, env)
	assert.Equal(t, privKey, rev["private_key"])
	assert.Equal(t, "sb-pw-secret", rev["password"])

	// root can reveal plaintext with password too (and audit)
	code, env = callAPI(t, e.h, "POST", revealPath, e.token, map[string]any{"password": "Root#Pass1"})
	require.Equal(t, 200, code, "%+v", env)
	assert.Equal(t, privKey, dataMap(t, env)["private_key"])

	// audit logs: root sees reveal entries, detail has no plaintext secrets
	code, env = callAPI(t, e.h, "GET", "/api/audit-logs?agent_id="+fmt.Sprint(agentID), e.token, nil)
	require.Equal(t, 200, code)
	actions := map[string]int{}
	for _, l := range dataList(t, env) {
		actions[l["action"].(string)]++
		detail := fmt.Sprint(l["detail"])
		assert.NotContains(t, detail, privKey)
		assert.NotContains(t, detail, "SB-SECRET-KEY")
		assert.NotContains(t, detail, "sb-pw-secret")
		assert.NotContains(t, detail, "sk-group-1")
	}
	assert.GreaterOrEqual(t, actions["sandbox.reveal"], 2)
	assert.Equal(t, 1, actions["group_setting.reveal_model_key"])

	// non-root viewer audit listing is scoped to own actions (no sandbox.reveal)
	code, env = callAPI(t, e.h, "GET", "/api/audit-logs", viewerTok, nil)
	require.Equal(t, 200, code)
	for _, l := range dataList(t, env) {
		assert.NotEqual(t, "sandbox.reveal", l["action"])
		assert.Equal(t, float64(viewerID), l["actor_id"])
	}

	// global policies root only; quota enforcement
	code, _ = callAPI(t, e.h, "PUT", "/api/policies/quotas", adminTok, map[string]any{"max_sandboxes_per_agent": 1})
	assert.Equal(t, 403, code)
	code, _ = callAPI(t, e.h, "PUT", "/api/policies/quotas", e.token, map[string]any{"max_sandboxes_per_agent": 1})
	require.Equal(t, 200, code)
	code, env = callAPI(t, e.h, "GET", "/api/policies/quotas", e.token, nil)
	require.Equal(t, 200, code)
	assert.Equal(t, float64(1), dataMap(t, env)["value"].(map[string]any)["max_sandboxes_per_agent"])
	code, _ = callAPI(t, e.h, "POST", sbBase, adminTok, map[string]any{"name": "second", "host": "h2"})
	assert.Equal(t, 403, code)
	code, _ = callAPI(t, e.h, "GET", "/api/policies/quotas", adminTok, nil)
	assert.Equal(t, 403, code)

	// sandbox patch/delete
	code, env = callAPI(t, e.h, "PATCH", sbBase+"/"+fmt.Sprint(sbID), adminTok, map[string]any{"host": "10.0.0.10", "enabled": false})
	require.Equal(t, 200, code, "%+v", env)
	assert.Equal(t, "10.0.0.10", dataMap(t, env)["host"])
	assert.Equal(t, false, dataMap(t, env)["enabled"])
	code, _ = callAPI(t, e.h, "DELETE", sbBase+"/"+fmt.Sprint(sbID), viewerTok, nil)
	assert.Equal(t, 403, code)
	code, _ = callAPI(t, e.h, "DELETE", sbBase+"/"+fmt.Sprint(sbID), adminTok, nil)
	require.Equal(t, 200, code)
	code, _ = callAPI(t, e.h, "GET", sbBase+"/"+fmt.Sprint(sbID), adminTok, nil)
	assert.Equal(t, 404, code)
	_ = ownerID
}

func (e *dbTestEnv) lookupID(t *testing.T, username string) uint {
	t.Helper()
	u, err := e.svc.accounts.GetUserByUsername(username)
	require.NoError(t, err)
	return u.ID
}

func hashTokenForTest(raw string) string {
	// mirrors accounts.hashToken (sha256 hex)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func TestDBLegacyUsersJSONMigration(t *testing.T) {
	t.Setenv("WZAI_SECRET_KEY", "")
	gdb, err := db.OpenAt(filepath.Join(t.TempDir(), "migrate.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	dataDir := filepath.Join(t.TempDir(), "data", "webui")
	require.NoError(t, os.MkdirAll(dataDir, 0o755))

	rootHash, err := hashPassword("legacy-root-pw")
	require.NoError(t, err)
	aliceHash, err := hashPassword("legacy-alice-pw")
	require.NoError(t, err)
	legacy := map[string]any{
		"users": map[string]any{
			"root":  map[string]any{"name": "root", "passwordHash": rootHash, "group": "super"},
			"alice": map[string]any{"name": "alice", "passwordHash": aliceHash, "group": "viewer", "bindings": []map[string]any{{"adapter": "onebotv11", "userID": "123456", "nickname": "Alice"}}},
		},
		"groups":  map[string]any{"viewer": map[string]any{"name": "viewer", "perms": []string{"overview", "logs"}, "builtIn": true}},
		"rootSet": true,
	}
	raw, _ := json.Marshal(legacy)
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "users.json"), raw, 0o600))

	svc := New(nil, nil)
	t.Cleanup(svc.Shutdown)
	fresh, err := svc.EnableAuthDB(gdb, dataDir, t.TempDir())
	require.NoError(t, err)
	assert.False(t, fresh, "legacy file present -> not a fresh install")
	assert.NotNil(t, svc.accounts, "DB mode active")

	// existing root password preserved
	rootTok := (&dbTestEnv{svc: svc, gdb: gdb, h: svc.Handler()}).login(t, "root", "legacy-root-pw")
	require.NotEmpty(t, rootTok)
	aliceTok := (&dbTestEnv{svc: svc, gdb: gdb, h: svc.Handler()}).login(t, "alice", "legacy-alice-pw")
	require.NotEmpty(t, aliceTok)

	// legacy social binding migrated to im_identities
	code, env := callAPI(t, svc.Handler(), "GET", "/api/auth/me", aliceTok, nil)
	require.Equal(t, 200, code)
	ids := dataMap(t, env)["im_identities"].([]any)
	require.Len(t, ids, 1)
	first := ids[0].(map[string]any)
	assert.Equal(t, "onebotv11", first["platform"])
	assert.Equal(t, "123456", first["im_user_id"])
	// root is marked global super admin
	code, env = callAPI(t, svc.Handler(), "GET", "/api/auth/me", rootTok, nil)
	require.Equal(t, 200, code)
	assert.Equal(t, true, dataMap(t, env)["is_root"])
}
