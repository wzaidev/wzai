package agent

// 本文件对应 MaiBot v1.5.0 src/agent/acp.py 的 sanitize_acp_stderr 移植回归测试：
// 长度截断、主目录折叠、配对/登录 URL 整体替换、URL userinfo 与敏感查询参数脱敏、
// Bearer/Authorization/JSON/单双引号/裸键值/常见令牌格式脱敏，以及不重复脱敏。

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSanitizeACPStderrHomesAndTruncation(t *testing.T) {
	home1 := t.TempDir()
	home2 := t.TempDir()
	home3 := t.TempDir()
	t.Setenv("HOME", home1)
	t.Setenv("USERPROFILE", home2)

	text := "a\x00b " + home1 + "/x " + home2 + "/y " + home3 + "/z"
	got := SanitizeACPStderr(text, home3)
	assert.Equal(t, "ab ~/x ~/y ~/z", got, "NUL 移除 + 三个主目录来源折叠为 ~")

	// 单字符主目录不折叠。
	t.Setenv("HOME", "a")
	assert.Equal(t, "a/b a/b", SanitizeACPStderr("a/b a/b", ""))

	// 超过 4096 个 Unicode 字符截断并追加提示。
	long := strings.Repeat("错", 4097)
	got = SanitizeACPStderr(long, "")
	assert.Equal(t, strings.Repeat("错", 4096)+"… [truncated]", got)
	assert.Equal(t, 4096, len([]rune(strings.TrimSuffix(got, "… [truncated]"))))
	// 恰好 4096 不截断。
	exact := strings.Repeat("x", 4096)
	assert.Equal(t, exact, SanitizeACPStderr(exact, ""))
}

func TestSanitizeACPStderrURLsAndSecrets(t *testing.T) {
	// ---- ① 配对 / Google 登录 URL 整体替换 ----
	assert.Equal(t,
		"open [pairing-url] done",
		SanitizeACPStderr("open https://example.com/pair#code=abc done", ""))
	assert.Equal(t,
		"see [sign-in-url] now",
		SanitizeACPStderr("see https://accounts.google.com/o/oauth2/auth?client_id=x now", ""))

	// ---- ② 普通 URL 不变 ----
	unchanged := "GET https://example.com/path?x=1#frag"
	assert.Equal(t, unchanged, SanitizeACPStderr(unchanged, ""))
	assert.Equal(t, "http://127.0.0.1:8080/health", SanitizeACPStderr("http://127.0.0.1:8080/health", ""))

	// ---- ③ userinfo 与敏感查询参数脱敏 ----
	got := SanitizeACPStderr("GET https://user:pass@example.com/x?token=secret&a=1&api_key=k#frag", "")
	assert.NotContains(t, got, "user:pass")
	assert.NotContains(t, got, "secret")
	// 与 Python 版顺序一致：URL 脱敏先编码为 %5Bredacted%5D，随后裸键值规则
	// 再次匹配 token=/api_key=，最终落为 [redacted]。
	assert.Equal(t, "GET https://[redacted]@example.com/x?token=[redacted]&a=1&api_key=[redacted]", got)

	got = SanitizeACPStderr("https://example.com/cb?Auth=1&Signature=abc&normal=v", "")
	assert.Contains(t, got, "Auth=%5Bredacted%5D")
	assert.Contains(t, got, "Signature=%5Bredacted%5D")
	assert.Contains(t, got, "normal=v")

	// ---- ④ Bearer / Authorization 头 ----
	assert.Equal(t,
		"Authorization: Bearer [redacted]",
		SanitizeACPStderr("Authorization: Bearer abc.def_123", ""))
	assert.Equal(t,
		"authorization=Bearer [redacted]",
		SanitizeACPStderr("authorization=Bearer second-token", ""))
	assert.Equal(t,
		"Authorization: [redacted]",
		SanitizeACPStderr("Authorization: Basic dXNlcjpwYXNz", ""))
	// 已脱敏内容不得被二次改写。
	assert.Equal(t,
		"Authorization: Bearer [redacted] Authorization: [redacted]",
		SanitizeACPStderr("Authorization: Bearer [redacted] Authorization: [redacted]", ""))

	// ---- ⑤ 双引号 / 单引号 / 转义 JSON / 裸键值 ----
	assert.Equal(t,
		`{"token": "[redacted]", "password": "[redacted]"}`,
		SanitizeACPStderr(`{"token": "t0p", "password": "pw"}`, ""))
	assert.Equal(t,
		`'api_key': '[redacted]'`,
		SanitizeACPStderr(`'api_key': 'k-123'`, ""))
	assert.Equal(t,
		`{\"authorization\":\"[redacted]\",\"api_key\":\"[redacted]\"}`,
		SanitizeACPStderr(`{\"authorization\":\"Bearer zzz\",\"api_key\":\"k123\"}`, ""))
	assert.Equal(t,
		"api_key=[redacted]&x=1 token=[redacted]",
		SanitizeACPStderr("api_key=abc123&x=1 token=xyz", ""))

	// ---- ⑥ 常见令牌格式 ----
	got = SanitizeACPStderr("keys: sk-abcdef123456 ghp_abc123 xoxb-123-abc", "")
	assert.NotContains(t, got, "sk-abcdef123456")
	assert.NotContains(t, got, "ghp_abc123")
	assert.NotContains(t, got, "xoxb-123-abc")
	assert.Equal(t, "keys: [redacted] [redacted] [redacted]", got)
}
