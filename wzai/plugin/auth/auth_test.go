package pluginauth

// auth 插件的回归测试。
//
// 覆盖三条主线：
//  1. 凭证不得从群聊泄露（登录令牌 / 注册码）；
//  2. 令牌与密码的认证语义（正确密码放行、错误密码拒绝、非法令牌拒绝、
//     未认证请求打不到受保护路由）；
//  3. 权限边界（.auth bind 只有 bot 主人能用）。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wzai/wzai"
	"github.com/wzai/wzai/core"
	servicewebui "github.com/wzai/wzai/service/webui"
)

const (
	ownerUser  = "owner-1"
	memberUser = "member-1"
)

// harness 是命令测试用的运行时 + 回复捕获器。
type harness struct {
	rt   *wzai.Runtime
	actx *core.AdapterContext
	web  *servicewebui.Service

	mu      sync.Mutex
	replies []string
}

// newHarness 启动一个带 auth 插件的运行时。
//
// webui 的 HTTP 监听在测试里关掉（只保留账号服务），避免占用端口；
// 账号数据落在 t.TempDir() 里，绝不落到源码树。
func newHarness(t *testing.T) *harness {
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
`, ownerUser, ownerUser)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "wzai.yaml"), []byte(cfg), 0o644))

	rt, err := wzai.Start(wzai.Options{CWD: dir, BuiltinPlugins: []wzai.Plugin{Plugin}})
	require.NoError(t, err)

	h := &harness{rt: rt}
	t.Cleanup(func() {
		rt.Stop("test")
		rt.Wait()
	})

	svcAny, ok := rt.GetService("webui")
	require.True(t, ok, "webui 服务应已注册")
	web, ok := svcAny.(*servicewebui.Service)
	require.True(t, ok, "webui 服务类型异常: %T", svcAny)
	_, err = web.EnableAuth(filepath.Join(dir, "data", "webui"))
	require.NoError(t, err)
	t.Cleanup(web.Shutdown)
	h.web = web

	h.actx = core.NewAdapterContext("testbot", rt.Bus(), rt.Caps(), nil)
	return h
}

// event 造一条消息事件。
func event(userID, messageType, groupID, text string) *core.Event {
	return &core.Event{
		Kind:        core.KindMessage,
		Type:        "message." + messageType,
		Adapter:     "testbot",
		BotID:       "bot-1",
		MessageType: messageType,
		UserID:      userID,
		GroupID:     groupID,
		MessageID:   fmt.Sprintf("m-%d", time.Now().UnixNano()),
		Message:     core.AsMessage(text),
		RawMessage:  text,
		Sender:      core.SenderInfo{UserID: userID, Nickname: userID},
	}
}

// send 投递一条消息并返回机器人回复文本。
func (h *harness) send(t *testing.T, e *core.Event) string {
	t.Helper()
	h.mu.Lock()
	h.replies = nil
	h.mu.Unlock()

	e.Bot = &core.Bot{
		ID:      "bot-1",
		Adapter: "testbot",
		SendMessage: func(target core.MessageTarget, msg *core.Message) (*core.SentMessage, error) {
			h.mu.Lock()
			h.replies = append(h.replies, msg.Text())
			h.mu.Unlock()
			return &core.SentMessage{MessageID: "sent-1"}, nil
		},
	}
	h.actx.DispatchRaw(e)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		h.mu.Lock()
		n := len(h.replies)
		h.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.Join(h.replies, "\n")
}

// registerUser 通过 webui 的注册接口建一个带密码的账号，并绑定社交身份。
// 返回用户名与密码。
func (h *harness) registerUser(t *testing.T, adapter, userID, username, password string) {
	t.Helper()
	code := h.web.AuthBots().IssueRegister(adapter, userID, username)
	require.NotEmpty(t, code.Code)

	body, err := json.Marshal(map[string]any{
		"code": code.Code, "username": username, "password": password,
	})
	require.NoError(t, err)
	rec := httptest.NewRecorder()
	h.web.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "/api/auth/register", bytes.NewReader(body)))
	require.Equal(t, 200, rec.Code, "注册失败: %s", rec.Body.String())
}

// apiGet 打一个受保护的 webui 接口。
func (h *harness) apiGet(t *testing.T, path, token string) int {
	t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.web.Handler().ServeHTTP(rec, req)
	return rec.Code
}

// TestAuthLoginRejectsGroupChat 验证群聊里拿不到登录令牌。
func TestAuthLoginRejectsGroupChat(t *testing.T) {
	h := newHarness(t)
	h.registerUser(t, "testbot", memberUser, "alice", "alice-pw")

	reply := h.send(t, event(memberUser, "group", "group-1", ".auth login"))
	assert.Contains(t, reply, "私聊", "群聊里应当提示改用私聊")
	assert.NotContains(t, reply, "令牌:", "群聊里不得回显登录令牌")
}

// TestAuthRegisterRejectsGroupChat 验证群聊里拿不到注册码。
func TestAuthRegisterRejectsGroupChat(t *testing.T) {
	h := newHarness(t)

	reply := h.send(t, event(memberUser, "group", "group-1", ".auth register"))
	assert.Contains(t, reply, "私聊")
	assert.NotContains(t, reply, "注册码:", "群聊里不得回显注册码")
}

// TestAuthLoginIssuesUsableToken 验证私聊登录能拿到可用令牌。
func TestAuthLoginIssuesUsableToken(t *testing.T) {
	h := newHarness(t)
	h.registerUser(t, "testbot", memberUser, "alice", "alice-pw")

	reply := h.send(t, event(memberUser, "private", "", ".auth login"))
	require.Contains(t, reply, "后台登录成功")
	require.Contains(t, reply, "令牌:")

	token := extractField(t, reply, "令牌")
	require.NotEmpty(t, token)
	assert.Equal(t, 200, h.apiGet(t, "/api/auth/me", token),
		"bot 侧签发的令牌应当能访问受保护接口")
}

// TestAuthLoginRejectsExpiredGrant 验证过期授权不会被当成有效登录回显。
func TestAuthLoginRejectsExpiredGrant(t *testing.T) {
	expired := &servicewebui.AuthGrant{
		Token:       "expired-token",
		ExpiresAt:   time.Now().Add(-time.Minute),
		Username:    "alice",
		DisplayName: "alice",
		Rotating:    true,
	}
	text, ok := loginGrantText(expired)
	assert.False(t, ok, "过期授权必须被拒绝")
	assert.NotContains(t, text, "expired-token", "过期令牌不得出现在任何输出里")

	// 空令牌同样拒绝。
	_, ok = loginGrantText(&servicewebui.AuthGrant{ExpiresAt: time.Now().Add(time.Hour)})
	assert.False(t, ok)

	// 正常授权放行。
	text, ok = loginGrantText(&servicewebui.AuthGrant{
		Token: "good-token", ExpiresAt: time.Now().Add(time.Hour),
		Username: "alice", DisplayName: "alice",
	})
	assert.True(t, ok)
	assert.Contains(t, text, "good-token")
}

// TestPasswordLoginAcceptsCorrectPasswordOnly 验证密码认证语义。
func TestPasswordLoginAcceptsCorrectPasswordOnly(t *testing.T) {
	h := newHarness(t)
	h.registerUser(t, "testbot", memberUser, "alice", "alice-pw")

	// 正确密码 → 发放令牌
	body, err := json.Marshal(map[string]any{"username": "alice", "password": "alice-pw"})
	require.NoError(t, err)
	rec := httptest.NewRecorder()
	h.web.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "/api/auth/login", bytes.NewReader(body)))
	require.Equal(t, 200, rec.Code, "正确密码应登录成功: %s", rec.Body.String())
	var okResp struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &okResp))
	require.NotEmpty(t, okResp.Data.Token)

	// 错误密码 → 拒绝
	body, err = json.Marshal(map[string]any{"username": "alice", "password": "wrong-pw"})
	require.NoError(t, err)
	rec = httptest.NewRecorder()
	h.web.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "/api/auth/login", bytes.NewReader(body)))
	assert.Equal(t, 403, rec.Code, "错误密码必须被拒绝")
	assert.NotContains(t, rec.Body.String(), "token")
}

// TestInvalidTokenRejected 验证非法令牌无法访问受保护接口。
func TestInvalidTokenRejected(t *testing.T) {
	h := newHarness(t)
	h.registerUser(t, "testbot", memberUser, "alice", "alice-pw")

	assert.Equal(t, 401, h.apiGet(t, "/api/auth/me", "not-a-real-token"))
	assert.Equal(t, 401, h.apiGet(t, "/api/auth/me", ""))
	assert.Equal(t, 401, h.apiGet(t, "/api/overview", "not-a-real-token"))
}

// TestUnauthenticatedRequestCannotReachProtectedRoute 验证未认证请求打不到受保护路由。
func TestUnauthenticatedRequestCannotReachProtectedRoute(t *testing.T) {
	h := newHarness(t)
	h.registerUser(t, "testbot", memberUser, "alice", "alice-pw")

	// 无 Authorization 头 → 401
	assert.Equal(t, 401, h.apiGet(t, "/api/overview", ""))
	// 伪造头 → 401
	assert.Equal(t, 401, h.apiGet(t, "/api/overview", "deadbeef"))

	// 合法令牌 → 放行（用 root 账号，它拥有 "*" 权限）
	setup, err := json.Marshal(map[string]any{"password": "root-pw"})
	require.NoError(t, err)
	rec := httptest.NewRecorder()
	h.web.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "/api/auth/setup-root", bytes.NewReader(setup)))
	require.Equal(t, 200, rec.Code, "root 初始化失败: %s", rec.Body.String())
	var rootResp struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rootResp))
	require.NotEmpty(t, rootResp.Data.Token)
	assert.Equal(t, 200, h.apiGet(t, "/api/overview", rootResp.Data.Token))
}

// TestAuthBindRequiresOwner 验证 .auth bind 只有 bot 主人能用。
func TestAuthBindRequiresOwner(t *testing.T) {
	h := newHarness(t)
	h.registerUser(t, "testbot", memberUser, "alice", "alice-pw")

	// 普通成员：拒绝，且不得把主人身份绑上去
	reply := h.send(t, event(memberUser, "private", "", ".auth bind alice"))
	assert.Contains(t, reply, "仅 bot 主人")
	_, ownerBound := h.web.AuthBots().LookupByBinding("testbot", ownerUser)
	assert.False(t, ownerBound, "非主人的操作不得产生任何绑定")

	// bot 主人：放行
	reply = h.send(t, event(ownerUser, "private", "", ".auth bind alice"))
	require.Contains(t, reply, "已绑定当前身份")
	u, bound := h.web.AuthBots().LookupByBinding("testbot", ownerUser)
	require.True(t, bound, "主人绑定后应当能查到绑定关系")
	assert.Equal(t, "alice", u.Name)
}

// TestAuthStatusDoesNotLeakPasswordHash 验证状态输出不泄露口令散列。
func TestAuthStatusDoesNotLeakPasswordHash(t *testing.T) {
	h := newHarness(t)
	h.registerUser(t, "testbot", memberUser, "alice", "alice-pw")

	reply := h.send(t, event(memberUser, "private", "", ".auth status"))
	require.Contains(t, reply, "绑定的后台账号: alice")
	require.Contains(t, reply, "已设密码: 是")

	u, ok := h.web.AuthBots().LookupByBinding("testbot", memberUser)
	require.True(t, ok)
	require.NotEmpty(t, u.PasswordHash)
	assert.NotContains(t, reply, u.PasswordHash, "状态输出不得包含口令散列")
}

// TestAuthLogoutRevokesIssuedTokens 验证注销会吊销已签发的令牌。
func TestAuthLogoutRevokesIssuedTokens(t *testing.T) {
	h := newHarness(t)
	h.registerUser(t, "testbot", memberUser, "alice", "alice-pw")

	reply := h.send(t, event(memberUser, "private", "", ".auth login"))
	require.Contains(t, reply, "令牌:")
	token := extractField(t, reply, "令牌")
	require.Equal(t, 200, h.apiGet(t, "/api/auth/me", token))

	reply = h.send(t, event(memberUser, "private", "", ".auth logout"))
	require.Contains(t, reply, "已注销")
	assert.Equal(t, 401, h.apiGet(t, "/api/auth/me", token), "注销后旧令牌必须失效")
}

// TestAuthUnbindRemovesBinding 验证解绑会清除绑定关系。
func TestAuthUnbindRemovesBinding(t *testing.T) {
	h := newHarness(t)
	h.registerUser(t, "testbot", memberUser, "alice", "alice-pw")

	reply := h.send(t, event(memberUser, "private", "", ".auth unbind"))
	require.Contains(t, reply, "已解除")
	_, bound := h.web.AuthBots().LookupByBinding("testbot", memberUser)
	assert.False(t, bound, "解绑后不应再能查到绑定")
}

// extractField 从回复文本里取 "字段: 值" 形式的值（字段名不带冒号）。
func extractField(t *testing.T, reply, field string) string {
	t.Helper()
	for _, line := range strings.Split(reply, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, field+":") {
			continue
		}
		return strings.TrimSpace(strings.TrimPrefix(trimmed, field+":"))
	}
	t.Fatalf("回复里找不到字段 %q: %s", field, reply)
	return ""
}
