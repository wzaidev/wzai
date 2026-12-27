package pluginauth

// 令牌的“归属绑定”与“吊销即时生效”测试。
//
//  1. 令牌必须牢牢绑定在签发它的那一个账号上：拿 A 的令牌去访问接口，
//     解析出来的只能是 A，既不会变成 B，也不会拿到 B 的权限。
//  2. 吊销必须立刻生效：无论是插件的 .auth logout（吊销该账号的全部会话），
//     还是管理员的强制下线（DELETE /api/sessions/{token}），吊销后的下一次
//     请求就要被拒，而其它账号的令牌不受牵连。

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// apiRequest 发一个 webui API 请求，返回状态码与响应体。
func apiRequest(t *testing.T, h *harness, method, path, token string, body []byte) (int, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req := httptest.NewRequest(method, path, r)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.web.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

// apiCode 只取状态码。
func apiCode(t *testing.T, h *harness, method, path, token string) int {
	t.Helper()
	code, _ := apiRequest(t, h, method, path, token, nil)
	return code
}

// mustJSONBytes 把任意值序列化成 JSON。
func mustJSONBytes(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	return raw
}

// loginViaPlugin 走插件的 .auth login 拿令牌（插件为绑定身份签发的那一种）。
func loginViaPlugin(t *testing.T, h *harness, userID string) string {
	t.Helper()
	reply := h.send(t, event(userID, "private", "", ".auth login"))
	require.Contains(t, reply, "令牌:")
	return extractField(t, reply, "令牌")
}

// loginViaAPI 走 webui 登录接口拿令牌。
func loginViaAPI(t *testing.T, h *harness, username, password string) string {
	t.Helper()
	body := mustJSONBytes(t, map[string]any{"username": username, "password": password})
	code, resp := apiRequest(t, h, "POST", "/api/auth/login", "", body)
	require.Equal(t, 200, code, string(resp))
	var out struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(resp, &out))
	return out.Data.Token
}

// setupRoot 初始化 root 口令并返回 root 的令牌（root 是 super 组，带 "*" 权限）。
func setupRoot(t *testing.T, h *harness) string {
	t.Helper()
	body := mustJSONBytes(t, map[string]any{"password": "root-pw"})
	code, resp := apiRequest(t, h, "POST", "/api/auth/setup-root", "", body)
	require.Equal(t, 200, code, string(resp))
	var out struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(resp, &out))
	require.NotEmpty(t, out.Data.Token)
	return out.Data.Token
}

// sessionEntry 是会话列表里的一条记录（令牌是掩码前缀，不是原始令牌）。
type sessionEntry struct {
	Token    string `json:"token"`
	UserName string `json:"userName"`
}

// listSessions 取管理端会话列表。
func listSessions(t *testing.T, h *harness, adminToken string) []sessionEntry {
	t.Helper()
	code, body := apiRequest(t, h, "GET", "/api/sessions", adminToken, nil)
	require.Equal(t, 200, code, string(body))
	var out struct {
		Data []sessionEntry `json:"data"`
	}
	require.NoError(t, json.Unmarshal(body, &out))
	return out.Data
}

// TestIssuedTokenIsBoundToTheRightUser 验证令牌与签发它的账号一一绑定。
func TestIssuedTokenIsBoundToTheRightUser(t *testing.T) {
	h := newHarness(t)

	// 两个普通用户，各自绑定一个社交身份。
	h.registerUser(t, "testbot", "alice-id", "alice", "alice-pw")
	h.registerUser(t, "testbot", "bob-id", "bob", "bob-pw")

	// 插件为各自身份签发的令牌。
	aliceToken := loginViaPlugin(t, h, "alice-id")
	bobToken := loginViaPlugin(t, h, "bob-id")
	require.NotEmpty(t, aliceToken)
	require.NotEmpty(t, bobToken)
	assert.NotEqual(t, aliceToken, bobToken, "不同身份必须拿到不同令牌")

	// 端点一：/api/auth/me 必须认出令牌真正的主人。
	code, body := apiRequest(t, h, "GET", "/api/auth/me", aliceToken, nil)
	require.Equal(t, 200, code, string(body))
	assert.Contains(t, string(body), `"name":"alice"`)
	assert.NotContains(t, string(body), "bob")

	code, body = apiRequest(t, h, "GET", "/api/auth/me", bobToken, nil)
	require.Equal(t, 200, code, string(body))
	assert.Contains(t, string(body), `"name":"bob"`)
	assert.NotContains(t, string(body), "alice")

	// 端点二：/api/auth/refresh 续期后返回的仍然是原主人。
	code, body = apiRequest(t, h, "POST", "/api/auth/refresh", aliceToken, nil)
	require.Equal(t, 200, code, string(body))
	assert.Contains(t, string(body), `"name":"alice"`)
	assert.NotContains(t, string(body), "bob")

	// 续期会换发新令牌：旧令牌随即失效，新令牌仍属 alice。
	var refreshed struct {
		Data struct {
			Token string `json:"token"`
			User  struct {
				Name string `json:"name"`
			} `json:"user"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(body, &refreshed))
	require.NotEmpty(t, refreshed.Data.Token)
	assert.Equal(t, "alice", refreshed.Data.User.Name)
	assert.NotEqual(t, aliceToken, refreshed.Data.Token, "续期应当换发新令牌")
	assert.Equal(t, 401, apiCode(t, h, "GET", "/api/auth/me", aliceToken), "旧令牌应当失效")
	aliceFresh := refreshed.Data.Token
	require.Equal(t, 200, apiCode(t, h, "GET", "/api/auth/me", aliceFresh))

	// 权限也必须跟着令牌的主人走：A 的令牌不得拿到 B（管理员）的权限。
	// 建一个 super 组用户（root 之外的另一个高权限账号）作为对照。
	rootToken := setupRoot(t, h)
	body2 := mustJSONBytes(t, map[string]any{"name": "boss", "password": "boss-pw", "group": "super"})
	code, body = apiRequest(t, h, "POST", "/api/users", rootToken, body2)
	require.Equal(t, 200, code, string(body))
	bossToken := loginViaAPI(t, h, "boss", "boss-pw")
	require.NotEmpty(t, bossToken)

	code, _ = apiRequest(t, h, "GET", "/api/sessions", bossToken, nil)
	assert.Equal(t, 200, code, "super 用户应当能列出会话")
	code, _ = apiRequest(t, h, "GET", "/api/sessions", aliceFresh, nil)
	assert.Equal(t, 403, code, "alice 的令牌不得获得 boss 的管理员权限")
	code, _ = apiRequest(t, h, "GET", "/api/sessions", bobToken, nil)
	assert.Equal(t, 403, code, "bob 的令牌同样只是 viewer 权限")
}

// TestTokenRevocationTakesEffectImmediately 验证吊销后令牌立刻失效。
func TestTokenRevocationTakesEffectImmediately(t *testing.T) {
	h := newHarness(t)
	h.registerUser(t, "testbot", "alice-id", "alice", "alice-pw")
	h.registerUser(t, "testbot", "bob-id", "bob", "bob-pw")

	aliceToken := loginViaPlugin(t, h, "alice-id")
	bobToken := loginViaPlugin(t, h, "bob-id")
	require.NotEmpty(t, aliceToken)
	require.NotEmpty(t, bobToken)

	// 吊销前两者都可用。
	require.Equal(t, 200, apiCode(t, h, "GET", "/api/auth/me", aliceToken))
	require.Equal(t, 200, apiCode(t, h, "GET", "/api/auth/me", bobToken))

	// 路径一：插件的 .auth logout —— 吊销该账号的全部会话。
	reply := h.send(t, event("alice-id", "private", "", ".auth logout"))
	require.Contains(t, reply, "已注销")
	assert.Equal(t, 401, apiCode(t, h, "GET", "/api/auth/me", aliceToken),
		"吊销后令牌必须立刻失效")
	assert.Equal(t, 200, apiCode(t, h, "GET", "/api/auth/me", bobToken),
		"吊销 alice 不得影响 bob 的令牌")

	// 路径二：管理员强制下线（DELETE /api/sessions/{token}）。
	aliceToken2 := loginViaAPI(t, h, "alice", "alice-pw")
	require.NotEmpty(t, aliceToken2)
	require.Equal(t, 200, apiCode(t, h, "GET", "/api/auth/me", aliceToken2))

	rootToken := setupRoot(t, h)
	// 管理端只看到掩码前缀，强制下线就走这个前缀（唯一前缀匹配）。
	// 这里挑“掩码是 aliceToken2 前缀”的那一条，确保吊销的就是目标会话。
	var masked string
	for _, s := range listSessions(t, h, rootToken) {
		if s.UserName == "alice" && strings.HasPrefix(aliceToken2, s.Token) {
			masked = s.Token
		}
	}
	require.NotEmpty(t, masked, "会话列表里应当能找到 alice 的会话")
	code, body := apiRequest(t, h, "DELETE", "/api/sessions/"+masked, rootToken, nil)
	require.Equal(t, 200, code, string(body))

	assert.Equal(t, 401, apiCode(t, h, "GET", "/api/auth/me", aliceToken2),
		"强制下线后令牌必须立刻失效")
	assert.Equal(t, 200, apiCode(t, h, "GET", "/api/auth/me", bobToken),
		"强制下线 alice 不得影响 bob 的令牌")

	// 会话列表里不再有 alice；bob 还在，且原始令牌不会出现在列表里。
	sessions := listSessions(t, h, rootToken)
	for _, s := range sessions {
		assert.NotEqual(t, "alice", s.UserName, "alice 的会话应当已被吊销")
	}
	for _, s := range sessions {
		if s.UserName == "bob" {
			assert.NotEmpty(t, s.Token)
			assert.NotContains(t, s.Token, bobToken, "管理端不得回显原始令牌")
		}
	}
}
