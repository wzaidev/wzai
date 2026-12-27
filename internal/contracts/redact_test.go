package contracts

// 本文件验证共享的凭据脱敏函数（internal/contracts/redact.go）：
// 凭据的**值**被打码、键名与普通内容保留、没有凭据的普通文本逐字不变。
//
// 脱敏是横切关注点（凭据不能进日志/模型上下文），所以实现与测试都在
// 最底层的共享词汇层 —— platformio（IO 层）、services/send（投递层）、
// chat/replyer（回复层）三方共用同一份实现与同一张映射表。

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestRedactSensitiveMasksCredentialsInText 表驱动验证脱敏规则表：
// 凭据的值被打码、键名与普通内容保留、没有凭据的普通文本逐字不变。
func TestRedactSensitiveMasksCredentialsInText(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "URL query 里的 api_key：值打码，键名与其它参数保留",
			in:   "failed to call https://api.example.com/v1?api_key=SECRET&x=1",
			want: "failed to call https://api.example.com/v1?api_key=[REDACTED]&x=1",
		},
		{
			name: "URL query 里的 token / access_token / secret / password",
			in:   "https://api.example.com/v1?token=SECRET&access_token=SECRET&secret=SECRET&password=SECRET",
			want: "https://api.example.com/v1?token=[REDACTED]&access_token=[REDACTED]&secret=[REDACTED]&password=[REDACTED]",
		},
		{
			name: "Authorization 头：值打码，头名保留",
			in:   "Authorization: Bearer sk-abc",
			want: "Authorization: [REDACTED]",
		},
		{
			name: "通用 key=value：值打码，键名与等号保留",
			in:   "token=SECRET",
			want: "token=[REDACTED]",
		},
		{
			name: "通用 key: value：值打码，键名与冒号保留",
			in:   "password: SECRET",
			want: "password: [REDACTED]",
		},
		{
			name: "复合键名（MY_API_KEY）按后缀命中",
			in:   "env MY_API_KEY=SECRET missing",
			want: "env MY_API_KEY=[REDACTED] missing",
		},
		{
			name: "JSON 形态的键值：值打码，引号保留",
			in:   `{"api_key":"SECRET","page":2}`,
			want: `{"api_key":"[REDACTED]","page":2}`,
		},
		{
			name: "DSN 里的密码：打码，用户名与主机保留",
			in:   "dial postgres://bot:hunter2@db.internal:5432/app failed",
			want: "dial postgres://bot:[REDACTED]@db.internal:5432/app failed",
		},
		{
			name: "非敏感的 query 参数原样保留",
			in:   "https://api.example.com/v1?page=2&size=50",
			want: "https://api.example.com/v1?page=2&size=50",
		},
		{
			name: "普通文本逐字不变",
			in:   "failed to call endpoint: connection refused after 3 retries",
			want: "failed to call endpoint: connection refused after 3 retries",
		},
		{
			name: "空串逐字不变",
			in:   "",
			want: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactSensitive(tc.in)
			assert.Equal(t, tc.want, got, "脱敏结果必须与期望一致")
			assert.NotContains(t, got, "SECRET", "凭据原文不得残留")
			assert.NotContains(t, got, "hunter2", "DSN 密码不得残留")
			assert.NotContains(t, got, "sk-abc", "Bearer 凭据不得残留")
		})
	}
}
