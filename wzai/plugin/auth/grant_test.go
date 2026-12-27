package pluginauth

// 授权（grant）的两条安全不变量测试。
//
//  1. 过期授权绝不被回显：grant 一旦过期，插件的输出里就不能再出现令牌，
//     否则用户会把一把废钥匙当成有效凭证继续用、也会把凭证发到不该发的地方。
//  2. 令牌查找必须精确匹配：大小写变体、截断前缀都不能命中真实令牌，
//     否则等于把令牌的有效范围放大。
//
// 两条都写成回归钉子，防止后来的改动把问题带回来。

import (
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	servicewebui "github.com/wzai/wzai/service/webui"
)

// flipFirstLetterCase 把令牌里第一个字母的大小写翻转，用于构造大小写变体。
// 返回 false 表示令牌里没有字母（十六进制令牌全为数字），调用方据此跳过该用例。
func flipFirstLetterCase(s string) (string, bool) {
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z':
			return s[:i] + string(c-32) + s[i+1:], true
		case c >= 'A' && c <= 'Z':
			return s[:i] + string(c+32) + s[i+1:], true
		}
	}
	return s, false
}

// TestExpiredGrantIsNotEchoed 验证过期/异常授权不会被回显。
func TestExpiredGrantIsNotEchoed(t *testing.T) {
	const token = "expired-token-0123456789abcdef"

	tests := []struct {
		name  string
		grant *servicewebui.AuthGrant
	}{
		{name: "空授权", grant: nil},
		{name: "令牌为空", grant: &servicewebui.AuthGrant{Token: "", ExpiresAt: time.Now().Add(time.Hour)}},
		{name: "过期时间为零值", grant: &servicewebui.AuthGrant{Token: token, ExpiresAt: time.Time{}}},
		{name: "刚刚过期", grant: &servicewebui.AuthGrant{Token: token, ExpiresAt: time.Now().Add(-time.Second)}},
		{name: "过期很久", grant: &servicewebui.AuthGrant{Token: token, ExpiresAt: time.Now().Add(-time.Hour)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			text, ok := loginGrantText(tt.grant)
			require.False(t, ok, "过期或异常的授权一律判定为不可用")
			assert.Empty(t, text, "不可用的授权不得产出任何回显内容")
			assert.NotContains(t, text, token, "令牌不能出现在返回内容里")
			assert.NotContains(t, text, token[:8], "令牌的任何片段都不能出现")
		})
	}

	// 对照组：有效授权照常回显令牌，否则上面那条钉子会退化成空断言。
	text, ok := loginGrantText(&servicewebui.AuthGrant{
		Token: token, ExpiresAt: time.Now().Add(time.Hour),
		Username: "alice", DisplayName: "alice",
	})
	require.True(t, ok)
	assert.Contains(t, text, token, "有效授权应当照常回显令牌")

	// 插件其它可达的失败路径同样不带出令牌：未绑定身份、群聊。
	h := newHarness(t)
	reply := h.send(t, event(memberUser, "private", "", ".auth login"))
	assert.NotContains(t, reply, "令牌:", "未绑定身份时不得出现令牌字段")
	assert.NotContains(t, reply, token)

	reply = h.send(t, event(memberUser, "group", "group-1", ".auth login"))
	assert.NotContains(t, reply, "令牌:", "群聊里不得出现令牌字段")
	assert.NotContains(t, reply, token)

	// 源头钉子：令牌只能在 loginGrantText 里被读取。
	// 其它分支若直接取 grant.Token，就会绕过“过期即拒”的检查。
	src, err := os.ReadFile("auth.go")
	require.NoError(t, err)
	body := string(src)
	start := strings.Index(body, "func loginGrantText(")
	require.NotEqual(t, -1, start, "应当能找到 loginGrantText")
	end := strings.Index(body[start:], "\n}\n")
	require.NotEqual(t, -1, end, "应当能找到 loginGrantText 的结尾")
	fn := body[start : start+end]
	rest := body[:start] + body[start+end:]
	assert.Contains(t, fn, "grant.Token", "令牌应当在 loginGrantText 里被读取")
	assert.NotContains(t, rest, "grant.Token",
		"令牌只能在 loginGrantText 里被读取；其它分支直接取 grant.Token 会绕过过期检查")
}

// TestGrantLookupIsCaseAndPrefixSafe 验证令牌查找是精确匹配。
func TestGrantLookupIsCaseAndPrefixSafe(t *testing.T) {
	h := newHarness(t)
	h.registerUser(t, "testbot", memberUser, "alice", "alice-pw")

	grant := h.web.AuthBots().IssueLogin("testbot", memberUser)
	require.NotNil(t, grant)
	require.NotEmpty(t, grant.Token)
	token := grant.Token

	// 原样使用 → 放行。
	require.Equal(t, 200, h.apiGet(t, "/api/auth/me", token), "原样令牌必须有效")

	type variant struct {
		name string
		tok  string
	}
	variants := []variant{
		{name: "截断一位", tok: token[:len(token)-1]},
		{name: "截掉一半", tok: token[:len(token)/2]},
		{name: "多一位", tok: token + "0"},
		{name: "前面加空格", tok: " " + token},
		{name: "后面加空格", tok: token + " "},
	}
	if flipped, ok := flipFirstLetterCase(token); ok {
		variants = append(variants, variant{name: "大小写变体", tok: flipped})
	}
	if upper := strings.ToUpper(token); upper != token {
		variants = append(variants, variant{name: "整体大写", tok: upper})
	}
	for _, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			assert.Equal(t, 401, h.apiGet(t, "/api/auth/me", v.tok),
				"令牌必须精确匹配：%s 不得命中真实令牌", v.name)
		})
	}

	// 截断的令牌也不能拿来续期 —— 前缀匹配一旦成立就等于提权路径。
	req := httptest.NewRequest("POST", "/api/auth/refresh", nil)
	req.Header.Set("Authorization", "Bearer "+token[:len(token)-1])
	rec := httptest.NewRecorder()
	h.web.Handler().ServeHTTP(rec, req)
	assert.Equal(t, 401, rec.Code, "截断的令牌不得续期")
}
