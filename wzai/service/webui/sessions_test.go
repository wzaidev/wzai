package webui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newSessionsTestManager 建一个独立的用户管理器（自带 users.json 落盘目录）。
// 名字与 users_session_test.go 里的 newSessionTestManager 刻意区分，避免重复声明。
func newSessionsTestManager(t *testing.T) *userManager {
	t.Helper()
	m := newUserManager(filepath.Join(t.TempDir(), "users.json"))
	require.NoError(t, m.Load())
	return m
}

// newSessionsTestService 造一个开启了鉴权的 webui 服务，并准备一个管理员账号。
func newSessionsTestService(t *testing.T) (*Service, *User, *tokenSession) {
	t.Helper()
	svc := New(nil, nil)
	_, err := svc.EnableAuth(t.TempDir())
	require.NoError(t, err)
	_, err = svc.users.UpsertGroup("admins", []string{"*"}, false)
	require.NoError(t, err)
	_, err = svc.users.CreateUser("admin", "admin-pass", "admins")
	require.NoError(t, err)
	admin, ok := svc.users.GetUser("admin")
	require.True(t, ok)
	sess, err := svc.users.LoginUser("admin", "admin-pass")
	require.NoError(t, err)
	return svc, admin, sess
}

// TestSessionListIsRedacted 确认会话列表暴露给 HTTP 层时不含口令散列、
// 原始令牌等机密信息：userManager 内部保留原始值，但 API 只能给出掩码。
func TestSessionListIsRedacted(t *testing.T) {
	m := newSessionsTestManager(t)
	_, err := m.CreateUser("alice", "alice-pass", "viewer")
	require.NoError(t, err)

	stored, ok := m.GetUser("alice")
	require.True(t, ok)
	require.NotEmpty(t, stored.PasswordHash)

	// 造两个会话，模拟多用户同时在线。
	sess1, err := m.LoginUser("alice", "alice-pass")
	require.NoError(t, err)
	sess2, err := m.LoginUser("alice", "alice-pass")
	require.NoError(t, err)
	require.NotEqual(t, sess1.Token, sess2.Token)

	// 内部仍然持有完整令牌（吊销、续期都依赖它）。
	m.mu.RLock()
	raw1, ok := m.sessions[sess1.Token]
	m.mu.RUnlock()
	require.True(t, ok)
	assert.Equal(t, sess1.Token, raw1.Token)

	listed := m.ListSessions()
	require.Len(t, listed, 2)

	// 序列化整个列表，逐个机密串都要缺席。
	raw, err := json.Marshal(listed)
	require.NoError(t, err)
	body := string(raw)

	secrets := []struct {
		name  string
		value string
	}{
		{name: "口令散列", value: stored.PasswordHash},
		{name: "第一个原始令牌", value: sess1.Token},
		{name: "第二个原始令牌", value: sess2.Token},
		{name: "明文口令", value: "alice-pass"},
	}
	for _, sec := range secrets {
		assert.NotContains(t, body, sec.value, "会话列表不得泄露%s", sec.name)
	}

	// 列表里只能给出掩码前缀，且足以定位会话。
	for _, info := range listed {
		assert.LessOrEqual(t, len(info.Token), sessionTokenMaskLen,
			"列表里的令牌必须是掩码前缀")
		assert.NotEmpty(t, info.UserName)
		assert.True(t, info.ExpiresAt.After(time.Now()))
	}
	masked := map[string]bool{}
	for _, info := range listed {
		masked[info.Token] = true
	}
	assert.True(t, masked[maskSessionToken(sess1.Token)])
	assert.True(t, masked[maskSessionToken(sess2.Token)])

	// --- HTTP 层：GET /api/sessions 的响应体同样不得含机密 ---
	svc, admin, adminSess := newSessionsTestService(t)
	_, err = svc.users.CreateUser("alice", "alice-pass", "admins")
	require.NoError(t, err)
	aliceSess, err := svc.users.LoginUser("alice", "alice-pass")
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "/api/sessions", nil)
	req.Header.Set("Authorization", "Bearer "+adminSess.Token)
	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	respBody := rec.Body.String()
	httpSecrets := []struct {
		name  string
		value string
	}{
		{name: "管理员口令散列", value: admin.PasswordHash},
		{name: "管理员原始令牌", value: adminSess.Token},
		{name: "普通用户原始令牌", value: aliceSess.Token},
	}
	for _, sec := range httpSecrets {
		assert.NotContains(t, respBody, sec.value, "/api/sessions 不得泄露%s", sec.name)
	}
	// 响应里至少能看到会话条目（掩码形式）。
	assert.Contains(t, respBody, maskSessionToken(aliceSess.Token))
}

// TestSessionRevokeRemovesAccess 确认吊销或过期会立刻让对应令牌失效，
// 而其它会话不受影响。
func TestSessionRevokeRemovesAccess(t *testing.T) {
	m := newSessionsTestManager(t)
	_, err := m.CreateUser("alice", "alice-pass", "viewer")
	require.NoError(t, err)
	_, err = m.CreateUser("bob", "bob-pass", "viewer")
	require.NoError(t, err)

	aliceSess, err := m.LoginUser("alice", "alice-pass")
	require.NoError(t, err)
	bobSess, err := m.LoginUser("bob", "bob-pass")
	require.NoError(t, err)

	// 前置条件：两个令牌此刻都有效。
	_, ok := m.ValidateSession(aliceSess.Token)
	require.True(t, ok)
	_, ok = m.ValidateSession(bobSess.Token)
	require.True(t, ok)

	// 表驱动：吊销方式 × 是否影响其它会话。
	cases := []struct {
		name   string
		revoke func(m *userManager, token string)
	}{
		{
			name: "吊销完整令牌",
			revoke: func(m *userManager, token string) {
				m.DropSession(token)
			},
		},
		{
			name: "吊销掩码前缀",
			revoke: func(m *userManager, token string) {
				m.DropSession(maskSessionToken(token))
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// 每个子用例都用全新的令牌，避免相互干扰。
			target, err := m.LoginUser("alice", "alice-pass")
			require.NoError(t, err)
			other, err := m.LoginUser("bob", "bob-pass")
			require.NoError(t, err)

			_, ok := m.ValidateSession(target.Token)
			require.True(t, ok)

			tc.revoke(m, target.Token)

			// 被吊销的令牌立刻失效。
			_, ok = m.ValidateSession(target.Token)
			assert.False(t, ok, "被吊销的令牌必须立刻失效")

			// 无关会话的令牌仍然可用。
			_, ok = m.ValidateSession(other.Token)
			assert.True(t, ok, "无关会话的令牌必须仍然可用")
		})
	}

	// 表驱动之外再验证过期路径：过期令牌同样立刻不可用。
	expired, err := m.LoginUser("alice", "alice-pass")
	require.NoError(t, err)
	m.mu.Lock()
	m.sessions[expired.Token].ExpiresAt = time.Now().Add(-time.Second)
	m.mu.Unlock()
	_, ok = m.ValidateSession(expired.Token)
	assert.False(t, ok, "过期令牌必须立刻失效")

	// 之前创建的两个令牌此刻都应已被各自的子用例覆盖，这里再确认
	// bob 的令牌从未受影响。
	_, ok = m.ValidateSession(bobSess.Token)
	assert.True(t, ok, "bob 的令牌必须始终可用")

	// --- HTTP 层：DELETE /api/sessions/{token} 之后令牌立刻失效 ---
	svc, _, adminSess := newSessionsTestService(t)
	victim, err := svc.users.LoginUser("admin", "admin-pass")
	require.NoError(t, err)
	bystander, err := svc.users.LoginUser("admin", "admin-pass")
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodDelete, "/api/sessions/"+maskSessionToken(victim.Token), nil)
	req.Header.Set("Authorization", "Bearer "+adminSess.Token)
	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	_, ok = svc.users.ValidateSession(victim.Token)
	assert.False(t, ok, "被吊销的令牌必须在 HTTP 层立刻失效")
	_, ok = svc.users.ValidateSession(bystander.Token)
	assert.True(t, ok, "无关会话的令牌必须仍然可用")

	// 路径参数里的令牌前缀不得被原样回显到响应体。
	assert.NotContains(t, rec.Body.String(), victim.Token)
	assert.NotContains(t, rec.Body.String(), bystander.Token)
	assert.False(t, strings.Contains(rec.Body.String(), maskSessionToken(victim.Token)),
		"响应体不应回显被吊销的令牌前缀")
}
