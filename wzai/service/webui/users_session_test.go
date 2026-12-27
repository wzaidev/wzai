package webui

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newSessionTestManager 建一个独立的用户管理器（自带 users.json 落盘目录）。
func newSessionTestManager(t *testing.T) *userManager {
	t.Helper()
	m := newUserManager(filepath.Join(t.TempDir(), "users.json"))
	require.NoError(t, m.Load())
	return m
}

// expireSession 把某个会话的过期时间改到过去，用来模拟令牌过期。
func expireSession(m *userManager, token string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.sessions[token]; ok {
		s.ExpiresAt = time.Now().Add(-time.Second)
	}
}

// TestSessionTokenLifecycle 覆盖会话令牌的完整生命周期：签发 → 校验 →
// 续期 → 过期/吊销，并确认非法、过期、被篡改的令牌一律被拒。
func TestSessionTokenLifecycle(t *testing.T) {
	m := newSessionTestManager(t)
	_, err := m.CreateUser("alice", "alice-pass", "viewer")
	require.NoError(t, err)

	// --- 签发 ---
	sess, err := m.LoginUser("alice", "alice-pass")
	require.NoError(t, err)
	require.NotEmpty(t, sess.Token)
	assert.Equal(t, "alice", sess.UserName)
	assert.False(t, sess.ExpiresAt.IsZero())

	// 轮换组与普通组的有效期不同。
	rot := m.CreateSession("alice", true)
	assert.InDelta(t, rotationTTL.Seconds(), rot.ExpiresAt.Sub(rot.CreatedAt).Seconds(), 2)
	fixed := m.CreateSession("alice", false)
	assert.InDelta(t, fixedTTL.Seconds(), fixed.ExpiresAt.Sub(fixed.CreatedAt).Seconds(), 2)

	// --- 校验 ---
	u, ok := m.ValidateSession(sess.Token)
	require.True(t, ok)
	require.NotNil(t, u)
	assert.Equal(t, "alice", u.Name)

	// --- 续期：旧令牌立即失效，新令牌可用 ---
	refreshed, err := m.RefreshSession(sess.Token)
	require.NoError(t, err)
	require.NotNil(t, refreshed)
	assert.NotEqual(t, sess.Token, refreshed.Token)
	_, ok = m.ValidateSession(sess.Token)
	assert.False(t, ok, "续期后旧令牌必须失效")
	_, ok = m.ValidateSession(refreshed.Token)
	assert.True(t, ok, "续期后的新令牌必须可用")

	// --- 非法 / 被篡改 / 已过期 / 已吊销的令牌一律被拒 ---
	tampered := refreshed.Token[:len(refreshed.Token)-1] + "0"
	if tampered == refreshed.Token {
		tampered = refreshed.Token[:len(refreshed.Token)-1] + "1"
	}
	expiredSess := m.CreateSession("alice", false)
	expireSession(m, expiredSess.Token)

	revokedSess := m.CreateSession("alice", false)
	m.DropSession(revokedSess.Token)

	cases := []struct {
		name  string
		token string
	}{
		{name: "空令牌", token: ""},
		{name: "未知令牌", token: "0123456789abcdef0123456789abcdef0123456789abcdef"},
		{name: "被篡改的令牌", token: tampered},
		{name: "已过期的令牌", token: expiredSess.Token},
		{name: "已吊销的令牌", token: revokedSess.Token},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// 校验接口：非法令牌拿不到用户。
			u, ok := m.ValidateSession(tc.token)
			assert.False(t, ok, "非法令牌必须被拒绝")
			assert.Nil(t, u)

			// 续期接口：返回包内的哨兵错误 ErrBadCredentials。
			_, err := m.RefreshSession(tc.token)
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrBadCredentials),
				"必须返回 ErrBadCredentials，实际得到 %v", err)
		})
	}

	// --- 吊销 ---
	live := m.CreateSession("alice", false)
	_, ok = m.ValidateSession(live.Token)
	require.True(t, ok, "刚签发的令牌必须可用")
	m.DropSession(live.Token)
	_, ok = m.ValidateSession(live.Token)
	assert.False(t, ok, "吊销后的令牌必须立即失效")

	// --- 会话列表只包含未过期的会话 ---
	listed := m.ListSessions()
	for _, info := range listed {
		assert.NotEqual(t, expiredSess.Token, info.Token, "过期会话不应出现在列表里")
	}
	found := false
	for _, info := range listed {
		// 列表里给的是掩码前缀，不是原始令牌。
		if info.Token == maskSessionToken(refreshed.Token) {
			found = true
			assert.Equal(t, "alice", info.UserName)
			assert.Greater(t, info.Remaining, 0)
		}
	}
	assert.True(t, found, "有效会话必须出现在列表里")

	// --- 删除用户会连带清掉其会话 ---
	_, err = m.CreateUser("bob", "bob-pass", "viewer")
	require.NoError(t, err)
	bobSess, err := m.LoginUser("bob", "bob-pass")
	require.NoError(t, err)
	require.NoError(t, m.DeleteUser("bob"))
	_, ok = m.ValidateSession(bobSess.Token)
	assert.False(t, ok, "用户被删除后其会话必须失效")
}

// TestTokenIsNotLeakedInErrorsOrLogs 确认令牌与口令散列不会出现在错误信息、
// 用户视图或日志里。
//
// 说明：管理员的"活动会话列表"（GET /api/sessions）只返回令牌前缀掩码，
// 原始 bearer 令牌绝不离开服务端；该接口受 PermAdmin 保护，且管理员本来
// 就能重置任意账号口令，因此不构成越权。
func TestTokenIsNotLeakedInErrorsOrLogs(t *testing.T) {
	m := newSessionTestManager(t)
	_, err := m.CreateUser("alice", "alice-pass", "viewer")
	require.NoError(t, err)

	stored, ok := m.GetUser("alice")
	require.True(t, ok)
	require.NotEmpty(t, stored.PasswordHash)

	sess, err := m.LoginUser("alice", "alice-pass")
	require.NoError(t, err)
	require.NotEmpty(t, sess.Token)

	// --- 错误信息里不得出现令牌或口令散列 ---
	badToken := strings.Repeat("f", 48)
	_, err = m.RefreshSession(badToken)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrBadCredentials))
	assert.NotContains(t, err.Error(), badToken)
	assert.NotContains(t, err.Error(), stored.PasswordHash)

	// 密码错误时的提示同样不得泄露散列或口令本身。
	_, err = m.LoginUser("alice", "wrong-pass")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrBadCredentials))
	assert.NotContains(t, err.Error(), stored.PasswordHash)
	assert.NotContains(t, err.Error(), "wrong-pass")

	// --- 用户视图里不得出现口令散列 ---
	raw, err := json.Marshal(m.publicUser(stored))
	require.NoError(t, err)
	assert.NotContains(t, string(raw), stored.PasswordHash)
	assert.NotContains(t, string(raw), sess.Token)

	for _, lu := range m.ListUsers() {
		assert.Empty(t, lu.PasswordHash, "用户列表必须抹掉口令散列")
		raw, err := json.Marshal(lu)
		require.NoError(t, err)
		assert.NotContains(t, string(raw), stored.PasswordHash)
	}
	// ListUsers() 的副本已经没有散列，但"是否设过密码"仍必须如实上报：
	// webui 的 GET /api/users 正是走 ListUsers -> publicUser 这条路径。
	for _, lu := range m.ListUsers() {
		want := lu.Name == "alice"
		assert.Equal(t, want, m.publicUser(lu)["hasPassword"],
			"用户列表里的 hasPassword 必须如实反映是否设过口令")
	}
	assert.Equal(t, true, m.publicUser(stored)["hasPassword"])

	// 通过会话校验拿到的用户同样不得携带散列。
	authed, ok := m.ValidateSession(sess.Token)
	require.True(t, ok)
	assert.Empty(t, authed.PasswordHash, "会话校验返回的用户副本不得携带口令散列")
	raw, err = json.Marshal(authed)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), stored.PasswordHash)

	// 管理员会话列表只给掩码前缀，不能含口令散列或原始令牌。
	raw, err = json.Marshal(m.ListSessions())
	require.NoError(t, err)
	assert.NotContains(t, string(raw), stored.PasswordHash)
	assert.NotContains(t, string(raw), sess.Token)

	// --- HTTP 层：错误响应与 /api/auth/me 都不得泄露 ---
	svc := New(nil, nil)
	_, err = svc.EnableAuth(t.TempDir())
	require.NoError(t, err)
	_, err = svc.users.UpsertGroup("viewer", []string{PermOverview}, false)
	require.NoError(t, err)
	_, err = svc.users.CreateUser("alice", "alice-pass", "viewer")
	require.NoError(t, err)
	httpSess, err := svc.users.LoginUser("alice", "alice-pass")
	require.NoError(t, err)

	httpStored, ok := svc.users.GetUser("alice")
	require.True(t, ok)

	h := svc.Handler()

	// 密码错误的登录响应。
	loginBody := strings.NewReader(`{"username":"alice","password":"wrong-pass"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", loginBody)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.NotContains(t, rec.Body.String(), httpStored.PasswordHash)
	assert.NotContains(t, rec.Body.String(), "wrong-pass")
	assert.NotContains(t, rec.Body.String(), httpSess.Token)

	// 无效令牌的请求。
	req = httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	req.Header.Set("Authorization", "Bearer "+badToken)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.NotContains(t, rec.Body.String(), httpStored.PasswordHash)
	assert.NotContains(t, rec.Body.String(), badToken)

	// 正常会话的 /api/auth/me 响应只暴露用户档案，不含散列。
	req = httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	req.Header.Set("Authorization", "Bearer "+httpSess.Token)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.NotContains(t, rec.Body.String(), httpStored.PasswordHash)
	assert.NotContains(t, rec.Body.String(), httpSess.Token)
	// 抹掉散列不能影响"是否设过密码"这一位公开信息。
	assert.Contains(t, rec.Body.String(), `"hasPassword":true`)

	// --- 日志缓冲里不得出现令牌或口令散列 ---
	for _, line := range svc.logs.Recent(200) {
		assert.NotContains(t, line.Text, httpSess.Token)
		assert.NotContains(t, line.Text, httpStored.PasswordHash)
	}
}
