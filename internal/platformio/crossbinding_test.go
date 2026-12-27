package platformio

// 跨绑定重发的红线测试。
//
// 钉住 platformio 最重要的一条规则：
//
//   - 第一个绑定失败后**要不要试下一个绑定**，取决于这次失败
//     **确定没送到**还是**可能已经送到**；
//   - **可能已送到（超时 / 回执丢失 / 连接中断）⇒ 绝不换绑定重发** ——
//     用户会收到**两条**一样的消息；
//   - **确定没送到（限流 / 5xx / 网络抖动 / 鉴权失效 …）⇒ 可以换绑定重发** ——
//     用户只会收到一条。
//
// Hermes 口径：reference/hermes-agent-main/tools/bot_mode_dm.py:463-466
// （"the message was NOT sent; it is safe to resend"）与 :609-613
// （"Live admission outcome unknown: {cause}. Do not resend."）。

import (
	"context"
	"errors"
	"sync"
	"testing"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/contracts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// scriptedDriver 是可脚本化的假驱动：按预设顺序返回错误，之后一律成功。
type scriptedDriver struct {
	mu     sync.Mutex
	desc   DriverDescriptor
	errs   []error
	calls  int
	sends  int
	health bool
}

// newScriptedDriver 构造一个脚本化驱动。
func newScriptedDriver(driverID, platform, accountID string, errs ...error) *scriptedDriver {
	account := accountID
	scope := ""
	return &scriptedDriver{
		desc:   MustRouteKeyDesc(platform, &account, &scope, DriverKindLegacy, driverID),
		errs:   errs,
		health: true,
	}
}

func (d *scriptedDriver) Descriptor() DriverDescriptor { return d.desc }

func (d *scriptedDriver) Start(context.Context) error { return nil }

func (d *scriptedDriver) Stop(context.Context) error { return nil }

// SendOutbound 按脚本返回错误。
//
// 失败时**也**返回外部消息 ID：真实驱动可能已经拿到了平台侧 ID
// （例如平台已收下、只是回执超时）—— 回执要能查到，测试才断言得了。
func (d *scriptedDriver) SendOutbound(context.Context, string, []datamodel.Component, OutboundOptions) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls++
	d.sends++
	if len(d.errs) >= d.calls {
		return "ext-" + d.desc.DriverID, d.errs[d.calls-1]
	}
	return "ext-" + d.desc.DriverID, nil
}

func (d *scriptedDriver) Healthy() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.health
}

// sendCount 返回被调用了几次。
func (d *scriptedDriver) sendCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sends
}

// TestManagerCrossBindingResendOnlyForDefiniteFailures 验证跨绑定重发只发生在"确定未送达"时。
//
// 表驱动覆盖两类失败：
//   - **可能已送达**（超时 / 连接中断）⇒ **不换绑定、不重发**（第二个驱动一次都不该被调用）；
//   - **确定未送达**（限流 / 5xx / 网络抖动 / 鉴权失效）⇒ **换绑定重发**（第二个驱动被调用）。
//
// 每行还断言错误上携带的结构化投递结果（contracts.DeliveryError）——
// 因为 contracts.Sender 只返回 error，判定必须挂在 error 上才能跨包边界。
func TestManagerCrossBindingResendOnlyForDefiniteFailures(t *testing.T) {
	cases := []struct {
		name string
		// firstErr 是第一个绑定（精确账号）返回的错误。
		firstErr error
		// wantKind 是这次失败的投递判定。
		wantKind contracts.DeliveryKind
		// wantFallbackUsed 表示第二个绑定（平台级）是否被调用。
		wantFallbackUsed bool
	}{
		{
			name:             "超时（可能已送达）⇒ 不换绑定，不重发",
			firstErr:         context.DeadlineExceeded,
			wantKind:         contracts.DeliveryFailedAmbiguous,
			wantFallbackUsed: false,
		},
		{
			name:             "连接中断（可能已送达）⇒ 不换绑定，不重发",
			firstErr:         errors.New("connection reset by peer"),
			wantKind:         contracts.DeliveryFailedAmbiguous,
			wantFallbackUsed: false,
		},
		{
			name:             "限流（确定未送达）⇒ 换绑定重发",
			firstErr:         errors.New("429 too many requests"),
			wantKind:         contracts.DeliveryFailedDefinite,
			wantFallbackUsed: true,
		},
		{
			name:             "服务端错误（确定未送达）⇒ 换绑定重发",
			firstErr:         errors.New("503 service unavailable"),
			wantKind:         contracts.DeliveryFailedDefinite,
			wantFallbackUsed: true,
		},
		{
			name:             "网络抖动（确定未送达）⇒ 换绑定重发",
			firstErr:         errors.New("connection refused"),
			wantKind:         contracts.DeliveryFailedDefinite,
			wantFallbackUsed: true,
		},
		{
			name:             "鉴权失效（确定未送达）⇒ 换绑定重发",
			firstErr:         errors.New("401 unauthorized"),
			wantKind:         contracts.DeliveryFailedDefinite,
			wantFallbackUsed: true,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			manager := NewManager()

			// 精确绑定（{qq, bot-1}）优先于平台级绑定（{qq}）。
			specific := newScriptedDriver("drv-1", "qq", "bot-1", tc.firstErr)
			fallback := newScriptedDriver("drv-2", "qq", "")
			require.NoError(t, manager.RegisterDriver(ctx, specific))
			require.NoError(t, manager.RegisterDriver(ctx, fallback))

			externalID, err := manager.SendOutbound(ctx, "qq:bot-1", nil, OutboundOptions{})

			if tc.wantFallbackUsed {
				// 确定未送达 ⇒ 换绑定重发是安全的。
				require.NoError(t, err, "确定未送达时应当换绑定重发并成功")
				assert.Equal(t, "ext-drv-2", externalID, "应当由兜底绑定投递成功")
				assert.Equal(t, 1, specific.sendCount(), "精确绑定应当只被尝试一次")
				assert.Equal(t, 1, fallback.sendCount(), "兜底绑定应当被调用一次")
				return
			}

			// 可能已送达 ⇒ **绝不**换绑定重发。
			require.Error(t, err, "可能已送达时应当报错")
			assert.Equal(t, 0, fallback.sendCount(), "可能已送达时不得换绑定重发（否则用户收到两条）")
			assert.Equal(t, 1, specific.sendCount(), "精确绑定只应当被尝试一次")

			// 错误上必须携带结构化的投递结果（跨包边界不丢判定）。
			outcome, ok := contracts.DeliveryOutcomeOf(err)
			require.True(t, ok, "投递错误必须携带结构化的投递结果")
			assert.Equal(t, tc.wantKind, outcome.Kind, "投递判定不符")
			assert.False(t, outcome.CanResend(), "可能已送达时不得允许重发")
		})
	}
}

// TestManagerDeliveryErrorCarriesOutcomeAndRedactsSecrets 验证投递错误跨包边界不丢判定、且不泄凭据。
//
// 三条断言：
//   - 错误上挂着用 contracts.DeliveryError 携带**结构化的投递结果**
//     （因为 contracts.Sender 只返回 error，判定必须挂在 error 上才能跨包传过去）；
//   - 错误文本与回执里的错误文本都**已脱敏**（凭据不能进日志/模型上下文/回执库）；
//   - 回执状态是 failed（不是 sent）。
func TestManagerDeliveryErrorCarriesOutcomeAndRedactsSecrets(t *testing.T) {
	ctx := context.Background()
	manager := NewManager()

	// 平台错误里带着凭据（URL 里的 api_key + Authorization 头）。
	const secret = "sk-super-secret-value-123456"
	rawErr := errors.New("post https://api.example.com/send?api_key=" + secret +
		" failed: Authorization: Bearer " + secret + " (429 too many requests)")

	driver := newScriptedDriver("drv-1", "qq", "bot-1", rawErr)
	require.NoError(t, manager.RegisterDriver(ctx, driver))

	_, err := manager.SendOutbound(ctx, "qq:bot-1", nil, OutboundOptions{})
	require.Error(t, err, "投递失败应当报错")

	// ① 结构化判定跨包边界不丢。
	outcome, ok := contracts.DeliveryOutcomeOf(err)
	require.True(t, ok, "投递错误必须携带结构化的投递结果")
	assert.Equal(t, contracts.DeliveryFailedDefinite, outcome.Kind, "限流应判为确定未送达")
	assert.True(t, outcome.Retryable, "限流是瞬时错误")
	assert.True(t, outcome.CanResend(), "限流且确定未送达 ⇒ 允许重发")

	// ② 错误文本已脱敏（凭据不外泄），但错误链仍然可用。
	assert.NotContains(t, err.Error(), secret, "错误文本不得带凭据")
	assert.Contains(t, err.Error(), "[REDACTED]", "凭据应被打码")

	// ③ 回执里的错误文本同样已脱敏。
	receipt, ok := manager.Tracker().GetReceiptByExternalID("ext-drv-1")
	require.True(t, ok, "应当能按外部消息 ID 查到回执")
	assert.Equal(t, DeliveryFailed, receipt.Status, "回执状态应为失败")
	assert.Equal(t, "drv-1", receipt.DriverID, "回执应记录驱动 ID")
	assert.NotContains(t, receipt.Error, secret, "回执不得带凭据")
	assert.Contains(t, receipt.Error, "[REDACTED]", "回执里的凭据应被打码")

	// ④ 回执必须记录**投递判定**（事后查回执决定能不能重发要用它）。
	assert.Equal(t, string(contracts.DeliveryFailedDefinite), receipt.DeliveryKind,
		"回执必须记录 definite/ambiguous 判定")
	assert.True(t, receipt.Retryable, "回执必须记录错误性质")
	assert.NotEmpty(t, receipt.DeliveryReason, "回执必须记录原因")
	assert.True(t, receipt.CanResend(), "限流且确定未送达 ⇒ 回执应允许重发")
}
