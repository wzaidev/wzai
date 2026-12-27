package pluginauth

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wzai/wzai"
	"github.com/wzai/wzai/core"
	"github.com/wzai/wzai/internal/db"
	servicewebui "github.com/wzai/wzai/service/webui"
)

// newDBHarness starts a runtime with the auth plugin and a database-backed
// webui accounts service. webui HTTP listener is disabled (enabled:false);
// addr is still parsed for link generation.
func newDBHarness(t *testing.T, addr string) *harness {
	t.Helper()
	dir := t.TempDir()
	cfg := fmt.Sprintf(`prefix: "."
owners:
  - %q
admins:
  - %q
plugin_configs:
  webui:
    enabled: false
    addr: %q
`, ownerUser, ownerUser, addr)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "wzai.yaml"), []byte(cfg), 0o644))

	rt, err := wzai.Start(wzai.Options{CWD: dir, BuiltinPlugins: []wzai.Plugin{Plugin}})
	require.NoError(t, err)
	h := &harness{rt: rt}
	t.Cleanup(func() {
		rt.Stop("test")
		rt.Wait()
	})
	svcAny, ok := rt.GetService("webui")
	require.True(t, ok)
	web, ok := svcAny.(*servicewebui.Service)
	require.True(t, ok, "webui service type %T", svcAny)
	gdb, err := db.OpenAt(filepath.Join(dir, "accounts.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = web.EnableAuthDB(gdb, filepath.Join(dir, "data", "webui"), filepath.Join(dir, "keys"))
	require.NoError(t, err)
	t.Cleanup(web.Shutdown)
	h.web = web
	h.actx = core.NewAdapterContext("testbot", rt.Bus(), rt.Caps(), nil)
	return h
}

func dbJSONRequest(t *testing.T, h *harness, method, path, token string, body any) (int, map[string]any) {
	t.Helper()
	var raw []byte
	if body != nil {
		raw = mustJSONBytes(t, body)
	}
	code, resp := apiRequest(t, h, method, path, token, raw)
	var env struct {
		Code int             `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	require.NoError(t, json.Unmarshal(resp, &env), "resp=%s", string(resp))
	var data map[string]any
	if len(env.Data) > 0 {
		_ = json.Unmarshal(env.Data, &data)
	}
	return code, data
}

func setRegistrationMode(t *testing.T, h *harness, rootTok, mode string, requireApproval, imRequireApproval bool) {
	t.Helper()
	code, data := dbJSONRequest(t, h, "PUT", "/api/registration/settings", rootTok, map[string]any{
		"mode": mode, "require_approval": requireApproval, "im_require_approval": imRequireApproval,
		"default_group": "viewer", "im_default_group": "viewer",
	})
	require.Equal(t, 200, code, "settings: %+v", data)
}

func createInviteCode(t *testing.T, h *harness, rootTok string, maxUses int) string {
	t.Helper()
	code, data := dbJSONRequest(t, h, "POST", "/api/invites", rootTok, map[string]any{"max_uses": maxUses})
	require.Equal(t, 200, code, "invite: %+v", data)
	c, _ := data["code"].(string)
	require.NotEmpty(t, c)
	return c
}

func createDBUser(t *testing.T, h *harness, rootTok, username, password, group string) {
	t.Helper()
	code, data := dbJSONRequest(t, h, "POST", "/api/users", rootTok, map[string]any{
		"name": username, "password": password, "group": group,
	})
	require.Equal(t, 200, code, "create user: %+v", data)
}

// redeemOneTime exchanges a one-time token and returns the data map.
func redeemOneTime(t *testing.T, h *harness, tok string) map[string]any {
	t.Helper()
	code, data := dbJSONRequest(t, h, "POST", "/api/auth/im-token/redeem", "", map[string]any{"token": tok})
	require.Equal(t, 200, code, "redeem: %+v", data)
	return data
}

func TestAuthDBLoginBoundIssuesOneTimeLinkAndRedeem(t *testing.T) {
	h := newDBHarness(t, "0.0.0.0:9123")
	rootTok := setupRoot(t, h)
	createDBUser(t, h, rootTok, "alice", "alice-pw", "viewer")
	require.NoError(t, h.web.AuthBots().AdminBindSocial("alice", "testbot", memberUser, "Alice"))

	// Group chat still refuses credentials.
	reply := h.send(t, event(memberUser, "group", "group-1", ".auth login"))
	assert.Contains(t, reply, "私聊")
	assert.NotContains(t, reply, "令牌:")
	assert.NotContains(t, reply, "/auth/im?token=")

	// Private chat: single-use login link + manual token.
	reply = h.send(t, event(memberUser, "private", "", ".auth login"))
	require.Contains(t, reply, "后台登录成功")
	require.Contains(t, reply, "登录链接: http://127.0.0.1:9123/auth/im?token=")
	require.Contains(t, reply, "令牌:")
	assert.Contains(t, reply, "一次性")
	assert.Contains(t, reply, "请勿转发")

	token := extractField(t, reply, "令牌")
	require.NotEmpty(t, token)
	link := extractField(t, reply, "登录链接")
	u, err := url.Parse(link)
	require.NoError(t, err)
	assert.Equal(t, token, u.Query().Get("token"))
	assert.Equal(t, "127.0.0.1:9123", u.Host)
	assert.Equal(t, "/auth/im", u.Path)
	assert.NotContains(t, reply, "alice-pw")

	// Token is one-time: first redeem yields a session, second fails.
	redeemed := redeemOneTime(t, h, token)
	assert.Equal(t, "im_login", redeemed["purpose"])
	sessTok, _ := redeemed["token"].(string)
	require.NotEmpty(t, sessTok)
	code, resp := apiRequest(t, h, "GET", "/api/auth/me", sessTok, nil)
	require.Equal(t, 200, code, string(resp))
	assert.Contains(t, string(resp), `"name":"alice"`)
	code, _ = apiRequest(t, h, "POST", "/api/auth/im-token/redeem", "", mustJSONBytes(t, map[string]any{"token": token}))
	assert.Equal(t, 400, code, "one-time token must not be replayable")

	// Status in DB mode shows account details without password hash.
	reply = h.send(t, event(memberUser, "private", "", ".auth status"))
	require.Contains(t, reply, "绑定的后台账号: alice")
	require.Contains(t, reply, "用户组: viewer")
	require.Contains(t, reply, "已设密码: 是")
	assert.Contains(t, reply, "账号状态: active")
	assert.Contains(t, reply, "后台权限:")
	assert.Contains(t, reply, "Agent 成员身份: 无")
	assert.NotContains(t, reply, "alice-pw")
}

func TestAuthDBRegistrationPoliciesViaCommands(t *testing.T) {
	h := newDBHarness(t, ":8080")
	rootTok := setupRoot(t, h)

	// ---- closed ----
	setRegistrationMode(t, h, rootTok, "closed", false, false)
	reply := h.send(t, event("u-closed", "private", "", ".auth login"))
	assert.Contains(t, reply, "closed")
	assert.Contains(t, reply, ".auth bind")
	assert.NotContains(t, reply, "登录链接:")
	assert.NotContains(t, reply, "令牌:")
	reply = h.send(t, event("u-closed", "private", "", ".auth register"))
	assert.Contains(t, reply, "closed")

	// ---- invite ----
	setRegistrationMode(t, h, rootTok, "invite", false, false)
	reply = h.send(t, event("u-inv", "private", "", ".auth login"))
	assert.Contains(t, reply, "邀请码")
	assert.Contains(t, reply, ".auth register")
	assert.NotContains(t, reply, "令牌:")
	reply = h.send(t, event("u-inv", "private", "", ".auth register"))
	assert.Contains(t, reply, "邀请码")
	reply = h.send(t, event("u-inv", "private", "", ".auth register WRONGCODE"))
	assert.Contains(t, reply, "邀请码无效")

	code := createInviteCode(t, h, rootTok, 1)
	reply = h.send(t, event("u-inv", "private", "", ".auth register "+code))
	require.Contains(t, reply, "后台登录成功", "reply=%s", reply)
	require.Contains(t, reply, "登录链接: http://127.0.0.1:8080/auth/im?token=")
	tok := extractField(t, reply, "令牌")
	redeemed := redeemOneTime(t, h, tok)
	sessTok, _ := redeemed["token"].(string)
	require.NotEmpty(t, sessTok)
	_, body := apiRequest(t, h, "GET", "/api/auth/me", sessTok, nil)
	assert.Contains(t, string(body), `"name":"testbot_u-inv"`)
	// Exhausted invite code.
	reply = h.send(t, event("u-inv-2", "private", "", ".auth register "+code))
	assert.Contains(t, reply, "邀请码无效")

	// ---- invite + approval (pending, then approve, then login) ----
	setRegistrationMode(t, h, rootTok, "invite", true, false)
	codePending := createInviteCode(t, h, rootTok, 1)
	reply = h.send(t, event("u-pending", "private", "", ".auth register "+codePending+" pending-acc"))
	require.Contains(t, reply, "待管理员审批")
	require.Contains(t, reply, "账号: pending-acc")
	assert.NotContains(t, reply, "登录链接:")
	assert.NotContains(t, reply, "令牌:")
	// still pending on login
	reply = h.send(t, event("u-pending", "private", "", ".auth login"))
	assert.Contains(t, reply, "等待管理员审批")
	assert.NotContains(t, reply, "令牌:")
	// approve and login succeeds
	info, ok := h.web.AuthBots().LookupAccount("testbot", "u-pending")
	require.True(t, ok)
	require.Equal(t, "pending", info.Status)
	codeHTTP, data := dbJSONRequest(t, h, "POST", fmt.Sprintf("/api/users/%d/approve", info.ID), rootTok, nil)
	require.Equal(t, 200, codeHTTP, "%+v", data)
	reply = h.send(t, event("u-pending", "private", "", ".auth login"))
	require.Contains(t, reply, "后台登录成功")
	assert.Contains(t, reply, "登录链接:")

	// ---- open ----
	setRegistrationMode(t, h, rootTok, "open", false, false)
	reply = h.send(t, event("u-open", "private", "", ".auth login"))
	assert.Contains(t, reply, "开放注册")
	assert.Contains(t, reply, "/auth/register")
	assert.NotContains(t, reply, "令牌:")
	reply = h.send(t, event("u-open", "private", "", ".auth register"))
	require.Contains(t, reply, "后台登录成功")
	require.Contains(t, reply, "登录链接:")
	openTok := extractField(t, reply, "令牌")
	require.NotEmpty(t, redeemOneTime(t, h, openTok)["token"])

	// ---- im_auto (active) ----
	setRegistrationMode(t, h, rootTok, "im_auto", false, false)
	reply = h.send(t, event("u-auto", "private", "", ".auth login"))
	require.Contains(t, reply, "后台登录成功", "reply=%s", reply)
	require.Contains(t, reply, "登录链接:")
	autoTok := extractField(t, reply, "令牌")
	redeemed = redeemOneTime(t, h, autoTok)
	autoSess, _ := redeemed["token"].(string)
	require.NotEmpty(t, autoSess)
	_, body = apiRequest(t, h, "GET", "/api/auth/me", autoSess, nil)
	assert.Contains(t, string(body), `"name":"testbot_u-auto"`)

	// ---- im_auto + approval (pending, approve, login) ----
	setRegistrationMode(t, h, rootTok, "im_auto", false, true)
	reply = h.send(t, event("u-auto-pending", "private", "", ".auth login"))
	require.Contains(t, reply, "待管理员审批")
	assert.NotContains(t, reply, "令牌:")
	// Repeat login keeps reporting pending.
	reply = h.send(t, event("u-auto-pending", "private", "", ".auth login"))
	assert.Contains(t, reply, "等待管理员审批")
	info, ok = h.web.AuthBots().LookupAccount("testbot", "u-auto-pending")
	require.True(t, ok)
	require.Equal(t, "pending", info.Status)
	codeHTTP, data = dbJSONRequest(t, h, "POST", fmt.Sprintf("/api/users/%d/approve", info.ID), rootTok, nil)
	require.Equal(t, 200, codeHTTP, "%+v", data)
	reply = h.send(t, event("u-auto-pending", "private", "", ".auth login"))
	require.Contains(t, reply, "后台登录成功")
	autoPendingTok := extractField(t, reply, "令牌")
	require.NotEmpty(t, redeemOneTime(t, h, autoPendingTok)["token"])
}

func TestAuthDBBindPermissionsPlatformScopeUnbindAndStatus(t *testing.T) {
	h := newDBHarness(t, ":8080")
	rootTok := setupRoot(t, h)
	createDBUser(t, h, rootTok, "alice", "alice-pw", "viewer")
	createDBUser(t, h, rootTok, "bob", "bob-pw", "viewer")
	createDBUser(t, h, rootTok, "carol", "carol-pw", "viewer")

	// Agent owned by alice so status can show membership.
	aliceTok := loginViaAPI(t, h, "alice", "alice-pw")
	code, data := dbJSONRequest(t, h, "POST", "/api/agents", aliceTok, map[string]any{"name": "Alice Agent"})
	require.Equal(t, 200, code, "%+v", data)

	// Non-owner cannot force-bind.
	reply := h.send(t, event(memberUser, "private", "", ".auth bind alice"))
	assert.Contains(t, reply, "仅 bot 主人")
	_, ok := h.web.AuthBots().LookupByBinding("testbot", memberUser)
	assert.False(t, ok)

	// Configured bot owner can force-bind.
	reply = h.send(t, event(ownerUser, "private", "", ".auth bind alice"))
	require.Contains(t, reply, "已绑定当前身份")
	u, ok := h.web.AuthBots().LookupByBinding("testbot", ownerUser)
	require.True(t, ok)
	assert.Equal(t, "alice", u.Name)

	// Status shows bound account, permissions and agent membership.
	reply = h.send(t, event(ownerUser, "private", "", ".auth status"))
	require.Contains(t, reply, "绑定的后台账号: alice")
	assert.Contains(t, reply, "Agent 成员身份:")
	assert.Contains(t, reply, "Alice Agent")
	assert.Contains(t, reply, "owner")

	// Identity already bound to alice cannot be force-bound to bob.
	reply = h.send(t, event(ownerUser, "private", "", ".auth bind bob"))
	assert.Contains(t, reply, "绑定失败")
	u, ok = h.web.AuthBots().LookupByBinding("testbot", ownerUser)
	require.True(t, ok)
	assert.Equal(t, "alice", u.Name)

	// Platform scoping: same user id on another adapter is not bound.
	other := event(ownerUser, "private", "", ".auth status")
	other.Adapter = "otherbot"
	reply = h.send(t, other)
	assert.Contains(t, reply, "未绑定")

	// Agent owner (not bot owner) does NOT get global force-bind authority.
	require.NoError(t, h.web.AuthBots().AdminBindSocial("carol", "testbot", "carol-im", "Carol"))
	// carol owns no agent yet; create one via API to prove agent ownership isn't enough.
	carolTok := loginViaAPI(t, h, "carol", "carol-pw")
	code, data = dbJSONRequest(t, h, "POST", "/api/agents", carolTok, map[string]any{"name": "Carol Agent"})
	require.Equal(t, 200, code, "%+v", data)
	reply = h.send(t, event("carol-im", "private", "", ".auth bind alice"))
	assert.Contains(t, reply, "仅 bot 主人")
	_, ok = h.web.AuthBots().LookupByBinding("testbot", "carol-im")
	require.True(t, ok)
	u, _ = h.web.AuthBots().LookupByBinding("testbot", "carol-im")
	assert.Equal(t, "carol", u.Name)

	// DB root account bound identity also passes the force-bind permission gate
	// (global admin power), while duplicate binding of its own identity remains
	// rejected by im_identities exclusivity.
	require.NoError(t, h.web.AuthBots().AdminBindSocial("root", "testbot", "root-im", "Root"))
	reply = h.send(t, event("root-im", "private", "", ".auth bind alice"))
	assert.NotContains(t, reply, "仅 bot 主人")
	assert.Contains(t, reply, "绑定失败")
	u, ok = h.web.AuthBots().LookupByBinding("testbot", "root-im")
	require.True(t, ok)
	assert.Equal(t, "root", u.Name)
	// Idempotent re-bind to its own account succeeds.
	reply = h.send(t, event("root-im", "private", "", ".auth bind root"))
	require.Contains(t, reply, "已绑定当前身份")

	// Unbind clears binding and status reports unbound.
	reply = h.send(t, event(ownerUser, "private", "", ".auth unbind"))
	require.Contains(t, reply, "已解除")
	_, ok = h.web.AuthBots().LookupByBinding("testbot", ownerUser)
	assert.False(t, ok)
	reply = h.send(t, event(ownerUser, "private", "", ".auth status"))
	assert.Contains(t, reply, "未绑定")
	// Unbinding again is harmless.
	reply = h.send(t, event(ownerUser, "private", "", ".auth unbind"))
	assert.Contains(t, reply, "已解除")

	// Help mentions updated subcommands.
	reply = h.send(t, event(ownerUser, "private", "", ".auth help"))
	assert.Contains(t, reply, "login")
	assert.Contains(t, reply, "register")
	assert.True(t, strings.Contains(reply, "status"))
}
