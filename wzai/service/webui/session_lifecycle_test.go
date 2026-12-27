package webui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sessionListEnvelope 是 GET /api/sessions 的响应外壳。
type sessionListEnvelope struct {
	Code int `json:"code"`
	Data []struct {
		Token     string `json:"token"`
		UserName  string `json:"userName"`
		ExpiresAt string `json:"expiresAt"`
	} `json:"data"`
}

// TestExpiredSessionIsRejected 确认：会话一旦过期就立刻失效（HTTP 401），
// 即使令牌本身看起来完全正常；同时过期会话必须被清理掉——既不能出现在
// 会话列表里，也不能继续占着内存里的会话表。
func TestExpiredSessionIsRejected(t *testing.T) {
	svc, _, adminSess := newSessionsTestService(t)

	// 造一个"看起来正常但已过期"的会话：令牌在表里、格式也对，只有时间过期。
	expired, err := svc.users.LoginUser("admin", "admin-pass")
	require.NoError(t, err)
	require.NotEmpty(t, expired.Token)
	expireSession(svc.users, expired.Token)

	// 过期令牌访问受保护接口必须拿到 401。
	for _, path := range []string{"/api/sessions", "/api/auth/me", "/api/users"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+expired.Token)
		rec := httptest.NewRecorder()
		svc.Handler().ServeHTTP(rec, req)
		assert.Equal(t, http.StatusUnauthorized, rec.Code,
			"过期令牌访问 %s 必须返回 401，实际 %d", path, rec.Code)
		assert.NotContains(t, rec.Body.String(), expired.Token,
			"401 响应体不得回显令牌")
	}

	// 过期会话必须被真正清理掉，而不只是"列表里看不见"。
	svc.users.mu.RLock()
	_, stillThere := svc.users.sessions[expired.Token]
	svc.users.mu.RUnlock()
	assert.False(t, stillThere, "过期会话必须从会话表里删除，不能一直占着内存")

	// 用仍然有效的管理员令牌查列表：过期会话不得出现，有效会话必须在。
	req := httptest.NewRequest(http.MethodGet, "/api/sessions", nil)
	req.Header.Set("Authorization", "Bearer "+adminSess.Token)
	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	body := rec.Body.String()
	assert.NotContains(t, body, expired.Token, "列表不得包含过期会话的原始令牌")
	assert.NotContains(t, body, maskSessionToken(expired.Token),
		"列表不得包含过期会话的令牌前缀")

	var env sessionListEnvelope
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
	require.Equal(t, CodeOK, env.Code)

	found := false
	for _, item := range env.Data {
		assert.NotEqual(t, maskSessionToken(expired.Token), item.Token,
			"过期会话不得出现在列表里")
		if item.Token == maskSessionToken(adminSess.Token) {
			found = true
			assert.Equal(t, "admin", item.UserName)
		}
	}
	assert.True(t, found, "有效会话必须仍然出现在列表里")

	// 被清理掉的过期令牌在管理层也必须彻底失效。
	_, ok := svc.users.ValidateSession(expired.Token)
	assert.False(t, ok, "过期令牌必须始终被拒绝")
}

// TestSessionTokenIsNeverReturnedInPlaintext 确认：原始 bearer 令牌绝不出现在
// 任何响应体里——会话列表只给 12 位掩码前缀，其余接口（用户、菜单、概览……）
// 连前缀以外的任何片段都不许带出。
//
// 说明：登录/续期接口必须把新令牌交还给调用方本人，那是令牌的发放通道，
// 不在"泄露"之列；这里检查的是所有其它接口。
func TestSessionTokenIsNeverReturnedInPlaintext(t *testing.T) {
	svc, _, adminSess := newSessionsTestService(t)

	// 另一个用户的会话：令牌同样不得出现在管理员看到的任何响应里。
	_, err := svc.users.CreateUser("alice", "alice-pass", "admins")
	require.NoError(t, err)
	aliceSess, err := svc.users.LoginUser("alice", "alice-pass")
	require.NoError(t, err)
	require.NotEmpty(t, aliceSess.Token)

	rawTokens := map[string]string{
		"管理员令牌":  adminSess.Token,
		"普通用户令牌": aliceSess.Token,
	}
	maskedTokens := []string{
		maskSessionToken(adminSess.Token),
		maskSessionToken(aliceSess.Token),
	}

	// 逐个探测接口：任何响应体都不得含原始令牌。
	paths := []string{
		"/api/sessions",
		"/api/users",
		"/api/groups",
		"/api/auth/me",
		"/api/auth/status",
		"/api/user/info",
		"/api/menu/all",
		"/api/plugins",
		"/api/plugins/pages",
		"/api/overview",
		"/api/health",
		"/api/schema/perms",
	}
	for _, path := range paths {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+adminSess.Token)
		rec := httptest.NewRecorder()
		svc.Handler().ServeHTTP(rec, req)

		body := rec.Body.String()
		for name, raw := range rawTokens {
			assert.NotContains(t, body, raw, "%s 的响应体不得泄露%s", path, name)
		}
	}

	// 会话列表：只给掩码前缀，长度固定为 12 位。
	req := httptest.NewRequest(http.MethodGet, "/api/sessions", nil)
	req.Header.Set("Authorization", "Bearer "+adminSess.Token)
	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	body := rec.Body.String()
	var env sessionListEnvelope
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
	require.Equal(t, CodeOK, env.Code)
	require.NotEmpty(t, env.Data, "会话列表不应为空")

	seen := map[string]bool{}
	for _, item := range env.Data {
		assert.Equal(t, sessionTokenMaskLen, len(item.Token),
			"列表里的令牌必须是 %d 位掩码前缀", sessionTokenMaskLen)
		assert.NotEmpty(t, item.UserName)
		// 掩码形式本身不得包含完整令牌（掩码比令牌短，必然不包含）。
		for name, raw := range rawTokens {
			assert.NotContains(t, item.Token, raw, "掩码形式不得包含%s", name)
		}
		seen[item.Token] = true
	}
	for _, masked := range maskedTokens {
		assert.True(t, seen[masked], "列表必须给出掩码前缀 %s", masked)
	}

	// 列表里出现的掩码前缀必须确实是原始令牌的前缀（而不是别的什么东西）。
	for _, masked := range maskedTokens {
		assert.Len(t, masked, sessionTokenMaskLen)
	}
	assert.True(t, len(adminSess.Token) > sessionTokenMaskLen,
		"令牌必须比掩码长，掩码才有意义")
	assert.Equal(t, adminSess.Token[:sessionTokenMaskLen], maskSessionToken(adminSess.Token))
	assert.Equal(t, aliceSess.Token[:sessionTokenMaskLen], maskSessionToken(aliceSess.Token))

	// 掩码前缀不得比掩码更长，也不得出现"整段令牌被回显"的情况。
	for _, masked := range maskedTokens {
		assert.LessOrEqual(t, len(masked), sessionTokenMaskLen)
		assert.NotContains(t, body, adminSess.Token)
		assert.NotContains(t, body, aliceSess.Token)
	}

	// 令牌过期时间必须仍然有效：列表不该把过期会话混进来。
	for _, item := range env.Data {
		expires, err := time.Parse(time.RFC3339, item.ExpiresAt)
		require.NoError(t, err)
		assert.True(t, expires.After(time.Now()), "列表里不应出现过期会话")
	}
}
