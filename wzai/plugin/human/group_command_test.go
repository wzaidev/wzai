package human

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wzai/wzai"
	"github.com/wzai/wzai/core"
	"github.com/wzai/wzai/internal/db"
	humanagent "github.com/wzai/wzai/pkg/agent"
	servicewebui "github.com/wzai/wzai/service/webui"
)

type groupTestEnv struct {
	h       *harness
	web     *servicewebui.Service
	rootTok string
	agentID uint
}

func newGroupTestEnv(t *testing.T) *groupTestEnv {
	t.Helper()
	dir := t.TempDir()
	instanceDir, err := os.MkdirTemp("", "human-group-instance-*")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(instanceDir) })

	cfg := fmt.Sprintf(`prefix: "."
owners:
  - %q
admins:
  - %q
plugin_configs:
  webui:
    enabled: false
    addr: "0.0.0.0:8080"
  human:
    enabled: true
    disable_webui: true
    instance_dir: %q
`, adminUser, adminUser, filepath.ToSlash(instanceDir))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "wzai.yaml"), []byte(cfg), 0o644))

	// Stub the aperson runtime: these tests only exercise the .group command and
	// must not open the agent's process-wide database singleton.
	origStart := humanAgentStart
	t.Cleanup(func() { humanAgentStart = origStart })
	humanAgentStart = func(ctx context.Context, opts humanagent.Options) (*humanagent.Runtime, error) {
		return &humanagent.Runtime{}, nil
	}

	rt, err := wzai.Start(wzai.Options{CWD: dir, BuiltinPlugins: []wzai.Plugin{Plugin}})
	require.NoError(t, err)
	h := &harness{rt: rt}
	h.actx = core.NewAdapterContext("testbot", rt.Bus(), rt.Caps(), nil)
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

	env := &groupTestEnv{h: h, web: web}
	env.rootTok = env.setupRoot(t)
	return env
}

func (e *groupTestEnv) api(t *testing.T, method, path, token string, body any) (int, map[string]any) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		rdr = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, rdr)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	e.web.Handler().ServeHTTP(rec, req)
	var env struct {
		Code int             `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env), "body=%s", rec.Body.String())
	var data map[string]any
	if len(env.Data) > 0 {
		_ = json.Unmarshal(env.Data, &data)
	}
	return rec.Code, data
}

func (e *groupTestEnv) setupRoot(t *testing.T) string {
	t.Helper()
	code, data := e.api(t, "POST", "/api/auth/setup-root", "", map[string]any{"password": "Root#Pass1"})
	require.Equal(t, 200, code, "%+v", data)
	tok, _ := data["token"].(string)
	require.NotEmpty(t, tok)
	return tok
}

func (e *groupTestEnv) createUser(t *testing.T, username, password, group string) {
	t.Helper()
	code, data := e.api(t, "POST", "/api/users", e.rootTok, map[string]any{
		"name": username, "password": password, "group": group,
	})
	require.Equal(t, 200, code, "%+v", data)
}

func (e *groupTestEnv) login(t *testing.T, username, password string) string {
	t.Helper()
	code, data := e.api(t, "POST", "/api/auth/login", "", map[string]any{"username": username, "password": password})
	require.Equal(t, 200, code, "%+v", data)
	tok, _ := data["token"].(string)
	require.NotEmpty(t, tok)
	return tok
}

func (e *groupTestEnv) addAgent(t *testing.T, ownerTok, name string) uint {
	t.Helper()
	code, data := e.api(t, "POST", "/api/agents", ownerTok, map[string]any{"name": name})
	require.Equal(t, 200, code, "%+v", data)
	id, _ := data["id"].(float64)
	require.NotZero(t, id)
	return uint(id)
}

func (e *groupTestEnv) bindBot(t *testing.T, token string, agentID uint, adapter, platform, botID string) {
	t.Helper()
	code, data := e.api(t, "POST", fmt.Sprintf("/api/agents/%d/bots", agentID), token, map[string]any{
		"adapter": adapter, "platform": platform, "bot_id": botID,
	})
	require.Equal(t, 200, code, "%+v", data)
}

func testGroupEvent(userID, role, groupID, text string) *core.Event {
	e := event(userID, "group", groupID, text)
	e.Sender.Role = role
	return e
}

func extractReplyField(t *testing.T, reply, field string) string {
	t.Helper()
	for _, line := range strings.Split(reply, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, field+":") {
			return strings.TrimSpace(strings.TrimPrefix(line, field+":"))
		}
	}
	t.Fatalf("reply missing field %q: %s", field, reply)
	return ""
}

func TestGroupManageOwnerAdminFlowAndTokenRedeem(t *testing.T) {
	env := newGroupTestEnv(t)
	env.createUser(t, "alice", "alice-pw", "viewer")
	env.createUser(t, "bob", "bob-pw", "viewer")
	auth := env.web.AuthBots()
	require.NoError(t, auth.AdminBindSocial("alice", "testbot", "alice-im", "Alice"))
	require.NoError(t, auth.AdminBindSocial("bob", "testbot", "bob-im", "Bob"))

	aliceTok := env.login(t, "alice", "alice-pw")
	env.agentID = env.addAgent(t, aliceTok, "GroupAgent")

	// No bot bound yet, but only one agent exists -> unique-agent fallback works.
	reply := env.h.send(t, testGroupEvent("alice-im", "owner", "group-1", ".group manage"))
	require.Contains(t, reply, "群配置管理链接", "reply=%s", reply)
	assert.Contains(t, reply, "GroupAgent")
	assert.Contains(t, reply, "http://127.0.0.1:8080/auth/im?token=")
	assert.Contains(t, reply, "令牌:")
	assert.Contains(t, reply, "一次性")
	assert.Contains(t, reply, "群级人格")
	assert.Contains(t, reply, "API Key")
	// Agent owner also gets the direct management page link.
	assert.Contains(t, reply, "同时是 Agent 管理者")
	assert.Contains(t, reply, fmt.Sprintf("/agents/%d/groups/testbot/group-1", env.agentID))
	tok := extractReplyField(t, reply, "令牌")
	require.NotEmpty(t, tok)
	// Redeem to session and write group settings using bound identity proof.
	code, data := env.api(t, "POST", "/api/auth/im-token/redeem", "", map[string]any{"token": tok})
	require.Equal(t, 200, code, "%+v", data)
	assert.Equal(t, "group_admin", data["purpose"])
	sessTok, _ := data["token"].(string)
	require.NotEmpty(t, sessTok)
	scope, _ := data["scope"].(map[string]any)
	assert.Equal(t, float64(env.agentID), scope["agent_id"])
	assert.Equal(t, "testbot", scope["platform"])
	assert.Equal(t, "group-1", scope["group_id"])
	code, data = env.api(t, "PUT", fmt.Sprintf("/api/agents/%d/groups/testbot/group-1", env.agentID), sessTok, map[string]any{
		"settings":   map[string]any{"personality": "grp persona", "trigger_keywords": []string{"hello"}, "enabled": true},
		"im_user_id": "alice-im", "platform_role": "owner",
	})
	require.Equal(t, 200, code, "%+v", data)
	assert.Equal(t, "grp persona", data["settings"].(map[string]any)["personality"])
	// One-time replay fails.
	code, _ = env.api(t, "POST", "/api/auth/im-token/redeem", "", map[string]any{"token": tok})
	assert.Equal(t, 400, code)

	// Bind bot to agent; group admin (non-agent-member) can also get a scoped link.
	env.bindBot(t, aliceTok, env.agentID, "testbot", "testbot", "bot-1")
	reply = env.h.send(t, testGroupEvent("bob-im", "admin", "group-2", ".group config"))
	require.Contains(t, reply, "群配置管理链接", "reply=%s", reply)
	assert.NotContains(t, reply, "同时是 Agent 管理者")
	bobTok := extractReplyField(t, reply, "令牌")
	require.NotEmpty(t, bobTok)
	code, data = env.api(t, "POST", "/api/auth/im-token/redeem", "", map[string]any{"token": bobTok})
	require.Equal(t, 200, code, "%+v", data)
	bobSess, _ := data["token"].(string)
	require.NotEmpty(t, bobSess)
	code, data = env.api(t, "PUT", fmt.Sprintf("/api/agents/%d/groups/testbot/group-2", env.agentID), bobSess, map[string]any{
		"settings":   map[string]any{"personality": "bob group"},
		"im_user_id": "bob-im", "platform_role": "admin",
	})
	require.Equal(t, 200, code, "%+v", data)

	// Alias .群 manage also works for a bound group owner.
	reply = env.h.send(t, testGroupEvent("alice-im", "owner", "group-1", ".群 manage"))
	require.Contains(t, reply, "群配置管理链接", "reply=%s", reply)
}

func TestGroupManageDeniesMembersAndMissingRole(t *testing.T) {
	env := newGroupTestEnv(t)
	env.createUser(t, "alice", "alice-pw", "viewer")
	auth := env.web.AuthBots()
	require.NoError(t, auth.AdminBindSocial("alice", "testbot", "alice-im", "Alice"))
	aliceTok := env.login(t, "alice", "alice-pw")
	env.agentID = env.addAgent(t, aliceTok, "SecretAgent")
	env.bindBot(t, aliceTok, env.agentID, "testbot", "testbot", "bot-1")

	// Ordinary group member rejected, no agent/config/token leak.
	reply := env.h.send(t, testGroupEvent("alice-im", "member", "group-1", ".group manage"))
	assert.Contains(t, reply, "仅群主或管理员")
	assert.NotContains(t, reply, "SecretAgent")
	assert.NotContains(t, reply, "令牌:")
	assert.NotContains(t, reply, "/auth/im?token=")

	// Unknown/empty role: explicit adapter notice, never default-allowed.
	reply = env.h.send(t, testGroupEvent("alice-im", "", "group-1", ".group manage"))
	assert.Contains(t, reply, "群角色")
	assert.NotContains(t, reply, "SecretAgent")
	assert.NotContains(t, reply, "令牌:")
	assert.NotContains(t, reply, "/auth/im?token=")

	// Even the agent owner needs platform group role evidence in group chat.
	reply = env.h.send(t, testGroupEvent(adminUser, "member", "group-1", ".group manage"))
	assert.Contains(t, reply, "仅群主或管理员")
	assert.NotContains(t, reply, "令牌:")

	// Private chat is rejected.
	reply = env.h.send(t, event("alice-im", "private", "", ".group manage"))
	assert.Contains(t, reply, "群聊")
	assert.NotContains(t, reply, "令牌:")

	// Subcommand help does not leak anything.
	reply = env.h.send(t, testGroupEvent("alice-im", "owner", "group-1", ".group"))
	assert.Contains(t, reply, "群配置命令")
	assert.NotContains(t, reply, "SecretAgent")
}

func TestGroupManageUnboundFollowsRegistrationPolicy(t *testing.T) {
	env := newGroupTestEnv(t)
	env.createUser(t, "alice", "alice-pw", "viewer")
	aliceTok := env.login(t, "alice", "alice-pw")
	env.agentID = env.addAgent(t, aliceTok, "PolicyAgent")
	env.bindBot(t, aliceTok, env.agentID, "testbot", "testbot", "bot-1")

	// Default closed policy: guide to admin .auth bind, no token.
	reply := env.h.send(t, testGroupEvent("unbound-owner", "owner", "group-1", ".group manage"))
	require.Contains(t, reply, ".auth bind")
	assert.Contains(t, reply, "closed")
	assert.NotContains(t, reply, "PolicyAgent")
	assert.NotContains(t, reply, "令牌:")
	assert.NotContains(t, reply, "/auth/im?token=")

	// invite policy
	code, data := env.api(t, "PUT", "/api/registration/settings", env.rootTok, map[string]any{
		"mode": "invite", "default_group": "viewer", "im_default_group": "viewer",
	})
	require.Equal(t, 200, code, "%+v", data)
	reply = env.h.send(t, testGroupEvent("unbound-owner", "owner", "group-1", ".group manage"))
	assert.Contains(t, reply, ".auth register <邀请码>")
	assert.NotContains(t, reply, "令牌:")

	// open policy
	code, data = env.api(t, "PUT", "/api/registration/settings", env.rootTok, map[string]any{
		"mode": "open", "default_group": "viewer", "im_default_group": "viewer",
	})
	require.Equal(t, 200, code, "%+v", data)
	reply = env.h.send(t, testGroupEvent("unbound-owner", "owner", "group-1", ".group manage"))
	assert.Contains(t, reply, ".auth register")
	assert.Contains(t, reply, "/auth/register")

	// im_auto policy
	code, data = env.api(t, "PUT", "/api/registration/settings", env.rootTok, map[string]any{
		"mode": "im_auto", "default_group": "viewer", "im_default_group": "viewer",
	})
	require.Equal(t, 200, code, "%+v", data)
	reply = env.h.send(t, testGroupEvent("unbound-owner", "owner", "group-1", ".group manage"))
	assert.Contains(t, reply, ".auth login")
	assert.NotContains(t, reply, "令牌:")
}

func TestGroupManageAgentResolutionErrors(t *testing.T) {
	// No agents at all -> explicit not-found.
	env := newGroupTestEnv(t)
	env.createUser(t, "alice", "alice-pw", "viewer")
	require.NoError(t, env.web.AuthBots().AdminBindSocial("alice", "testbot", "alice-im", "Alice"))
	reply := env.h.send(t, testGroupEvent("alice-im", "owner", "group-1", ".group manage"))
	assert.Contains(t, reply, "未找到")
	assert.NotContains(t, reply, "令牌:")

	// Multiple agents and bot not bound -> ambiguous notice.
	aliceTok := env.login(t, "alice", "alice-pw")
	env.addAgent(t, aliceTok, "AgentOne")
	env.addAgent(t, aliceTok, "AgentTwo")
	reply = env.h.send(t, testGroupEvent("alice-im", "owner", "group-1", ".group manage"))
	assert.Contains(t, reply, "无法确定")
	assert.NotContains(t, reply, "令牌:")
	assert.NotContains(t, reply, "AgentOne")
}
