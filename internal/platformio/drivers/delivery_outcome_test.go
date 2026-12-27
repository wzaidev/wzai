package drivers

// 驱动层**结构化投递错误**的测试。
//
// 钉住驱动层最重要的一条规则：**驱动层直接抛结构化的投递结果**
// （contracts.DeliveryError），而不是让上层去猜中文错误文本。
//
// 背景：驱动层的错误哨兵是**中文**的（"适配器拒绝发送" / "等待适配器回执超时"），
// 而共享分类器的正则是**英文**的 ⇒ 靠文本猜的话：
//   - 适配器**明确拒绝**（确定没送到）会被判成"结果未知"⇒ **不重发 ⇒ 回复静默丢失**；
//   - 回执**超时**（可能已送达）恰好也被判成"结果未知"⇒ 这次蒙对了，但那是运气。
//
// 所以驱动层必须**自己知道**每种失败的确切语义，并直接把它写进错误里。

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/platformio"
)

// TestDriverErrorsCarryStructuredDeliveryOutcome 验证驱动层的每种失败
// 都携带**结构化的投递结果**。
//
// 表驱动覆盖三条主路径：
//   - **适配器明确拒绝** ⇒ 确定没送到（failed_definite）⇒ **不是** ambiguous；
//     限流（429）时是瞬时的（Retryable=true），其它情况永久（false）。
//   - **适配器回执超时** ⇒ 可能已送达（failed_ambiguous）⇒ **禁止重发**。
//   - **服务端未启动 / 没有可用连接** ⇒ 请求根本没发出去 ⇒ 确定没送达。
//
// 每行断言 Kind、Retryable、CanResend 三件事 —— 这三个正是上层决定
// "要不要重发 / 会不会重复送达"所需的全部信息。
func TestDriverErrorsCarryStructuredDeliveryOutcome(t *testing.T) {
	cases := []struct {
		name string
		// adapterError 是适配器回报的错误文本（"" 表示不回执，走超时）。
		adapterError string
		// timeout 表示适配器不回执（等待回执超时）。
		timeout bool
		// wantKind 是期望的投递判定。
		wantKind contracts.DeliveryKind
		// wantRetryable 是期望的错误性质（瞬时 vs 永久）。
		wantRetryable bool
		// wantCanResend 是期望的重发许可。
		wantCanResend bool
	}{
		{
			name:          "适配器明确拒绝（永久性失败）⇒ 确定未送达，不可重发",
			adapterError:  "平台拒绝：内容违规",
			wantKind:      contracts.DeliveryFailedDefinite,
			wantRetryable: false,
			wantCanResend: false,
		},
		{
			name:          "适配器明确拒绝（429 限流）⇒ 确定未送达，可重发",
			adapterError:  "429 too many requests",
			wantKind:      contracts.DeliveryFailedDefinite,
			wantRetryable: true,
			wantCanResend: true,
		},
		{
			name:          "适配器明确拒绝（5xx 服务端错误）⇒ 确定未送达，可重发",
			adapterError:  "503 service unavailable",
			wantKind:      contracts.DeliveryFailedDefinite,
			wantRetryable: true,
			wantCanResend: true,
		},
		{
			name:          "适配器明确拒绝（401 鉴权失效）⇒ 确定未送达，不可重发",
			adapterError:  "401 unauthorized",
			wantKind:      contracts.DeliveryFailedDefinite,
			wantRetryable: false,
			wantCanResend: false,
		},
		{
			name:          "等待回执超时 ⇒ 可能已送达，禁止重发",
			timeout:       true,
			wantKind:      contracts.DeliveryFailedAmbiguous,
			wantRetryable: true,
			wantCanResend: false,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			driver, _ := startServerDriver(t, LegacyServerConfig{
				Platform: "qq", ResponseTimeout: 300 * time.Millisecond,
			})
			adapter := driver.dial(t, "")
			waitForConns(t, driver, 1)

			type result struct {
				id  string
				err error
			}
			done := make(chan result, 1)
			go func() {
				id, err := driver.SendOutbound(context.Background(), "qq:bot-1",
					[]datamodel.Component{&datamodel.TextComponent{Text: "你好"}},
					platformio.OutboundOptions{})
				done <- result{id: id, err: err}
			}()

			frame := adapter.nextFrame(3 * time.Second)
			if tc.timeout {
				// 不回执 ⇒ 走超时分支。
				got := <-done
				require.Error(t, got.err, "回执超时应报错")
				assertOutcome(t, got.err, tc.wantKind, tc.wantRetryable, tc.wantCanResend)
				return
			}
			// 回执一个失败。
			adapter.write(map[string]any{
				"type":       "send_response",
				"request_id": frame["request_id"],
				"status":     "failed",
				"error":      tc.adapterError,
			})
			got := <-done
			require.Error(t, got.err, "适配器拒绝应报错")
			assertOutcome(t, got.err, tc.wantKind, tc.wantRetryable, tc.wantCanResend)
		})
	}

	// 服务端未启动 ⇒ 请求根本没发出去 ⇒ 确定未送达。
	t.Run("服务端未启动 ⇒ 确定未送达", func(t *testing.T) {
		driver := NewLegacyServerDriver(LegacyServerConfig{Platform: "qq"})
		_, err := driver.SendOutbound(context.Background(), "qq:bot-1",
			[]datamodel.Component{&datamodel.TextComponent{Text: "你好"}},
			platformio.OutboundOptions{})
		require.Error(t, err, "服务端未启动应报错")
		assertOutcome(t, err, contracts.DeliveryFailedDefinite, true, true)
	})

	// 没有可用连接 ⇒ 请求根本没发出去 ⇒ 确定未送达。
	t.Run("没有可用连接 ⇒ 确定未送达", func(t *testing.T) {
		driver, _ := startServerDriver(t, LegacyServerConfig{Platform: "qq"})
		// 故意不建立适配器连接。
		_, err := driver.SendOutbound(context.Background(), "qq:bot-1",
			[]datamodel.Component{&datamodel.TextComponent{Text: "你好"}},
			platformio.OutboundOptions{})
		require.Error(t, err, "没有连接应报错")
		assertOutcome(t, err, contracts.DeliveryFailedDefinite, true, true)
	})
}

// assertOutcome 断言错误携带的结构化投递结果。
func assertOutcome(t *testing.T, err error, wantKind contracts.DeliveryKind, wantRetryable, wantCanResend bool) {
	t.Helper()
	outcome, ok := contracts.DeliveryOutcomeOf(err)
	require.True(t, ok, "驱动错误必须携带结构化的投递结果（contracts.DeliveryError）")
	assert.Equal(t, wantKind, outcome.Kind, "投递判定不符")
	assert.Equal(t, wantRetryable, outcome.Retryable, "错误性质不符")
	assert.Equal(t, wantCanResend, outcome.CanResend(), "重发许可不符")
	assert.NotEmpty(t, outcome.Reason, "必须给出人类可读的原因")
}

// TestDriverStatusCodeDrivesRetryability 验证**状态码**决定"值不值得重试"。
//
// 为什么状态码比文本可靠：适配器的错误文本是**中文**的
// （"适配器拒绝发送"），共享分类器的英文正则压根匹配不上；
// 但错误里的 **HTTP 状态码**（429 / 5xx / 401）是通用的、
// 且比任何自然语言都可靠 ⇒ 驱动层用它来判定 Retryable。
//
// 表驱动覆盖：
//   - 状态码能被抠出来（含 "status_code=429" / "code: 503" 这类写法）；
//   - 429 / 5xx ⇒ 瞬时（可重试）；
//   - 401 / 404 / 4xx ⇒ 永久（重试也没用）；
//   - 没有状态码 ⇒ 抠不出来（不瞎猜）。
func TestDriverStatusCodeDrivesRetryability(t *testing.T) {
	cases := []struct {
		name string
		// text 是适配器回报的错误文本。
		text string
		// wantCode 是期望抠出的状态码（0 表示抠不出来）。
		wantCode int
		// wantRetryable 是期望的错误性质（仅在抠出状态码时有意义）。
		wantRetryable bool
	}{
		{name: "限流 429 ⇒ 瞬时，可重试", text: "429 too many requests", wantCode: 429, wantRetryable: true},
		{name: "服务端错误 503 ⇒ 瞬时，可重试", text: "503 service unavailable", wantCode: 503, wantRetryable: true},
		{name: "鉴权失效 401 ⇒ 永久，不可重试", text: "401 unauthorized", wantCode: 401, wantRetryable: false},
		{name: "目标不存在 404 ⇒ 永久，不可重试", text: "404 chat not found", wantCode: 404, wantRetryable: false},
		{name: "请求非法 400 ⇒ 永久，不可重试", text: "400 bad request", wantCode: 400, wantRetryable: false},
		{name: "status_code= 写法也能抠出来", text: "send failed: status_code=429", wantCode: 429, wantRetryable: true},
		{name: "code: 写法也能抠出来", text: "send failed: code: 503", wantCode: 503, wantRetryable: true},
		{name: "没有状态码 ⇒ 抠不出来", text: "适配器拒绝发送：内容违规", wantCode: 0},
		{name: "非状态码数字不被误判", text: "message id 12345 rejected", wantCode: 0},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			code, ok := extractDriverStatusCode(tc.text)
			if tc.wantCode == 0 {
				assert.False(t, ok, "不该抠出状态码，实际抠出 %d", code)
				return
			}
			require.True(t, ok, "应当抠出状态码")
			assert.Equal(t, tc.wantCode, code, "状态码不符")

			// 状态码 ⇒ 瞬时/永久。
			retryable := code == 429 || (code >= 500 && code <= 599)
			assert.Equal(t, tc.wantRetryable, retryable, "状态码对应的重试性质不符")
		})
	}
}
