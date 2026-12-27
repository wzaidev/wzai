package app

// 多组件投递的**部分投递**测试。
//
// 钉住 app 层最危险的一条规则：一条回复可能是「文本 + 图片」两个组件，
// 文本成功、图片失败时，**不能**只返回一个光秃秃的 error ——
//
//   - 上层会以为「整条都没发」⇒ 重发会**重复送达文本**
//     （用户看到两遍同样的文字 + 一张图）；
//   - 正确做法：报出「已经发出去了几段 / 共几段」，并把整条标记成
//     **failed_ambiguous**（部分送达 ⇒ 送达情况不确定 ⇒ **禁止整条重发**）。
//
// 口径对齐 Hermes：确定未投递才允许重发；部分投递 ⇒ 整条不可重发。

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/contracts"
	sendservice "github.com/maibot/maibot/internal/services/send"
)

// componentSender 是按脚本失败的假平台发送器。
//
// failAt 表示"第 N 次调用开始失败"（1 起）；0 表示不失败。
type componentSender struct {
	mu     sync.Mutex
	calls  int
	failAt int
	err    error
	id     string
}

// Send 按脚本返回错误。
func (s *componentSender) Send(context.Context, string, []datamodel.Component, contracts.OutboundOptions) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.failAt > 0 && s.calls >= s.failAt {
		return "", s.err
	}
	return s.id, nil
}

// callCount 返回被调用了几次。
func (s *componentSender) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// TestMultiComponentSendReportsPartialDelivery 验证多组件路径会报出分段进度，
// 并明确"整条不可重发"。
//
// 表驱动覆盖三种情形：
//   - **文本成功 + 图片失败** ⇒ 整条 ambiguous（部分送达）⇒ 禁止整条重发；
//   - **第一个组件就失败** ⇒ 什么都没发出去 ⇒ 沿用底层判定（确定未送达 ⇒ 可重发）；
//   - **全部成功** ⇒ 没有错误（基线，确认前两行不是因为"总是报错"）。
func TestMultiComponentSendReportsPartialDelivery(t *testing.T) {
	cases := []struct {
		name string
		// failAt 是失败发生的调用序号（1 起；0 表示不失败）。
		failAt int
		// sendErr 是平台返回的错误。
		sendErr error
		// wantErr 表示是否应当报错。
		wantErr bool
		// wantSegments 是期望的"已发出段数"。
		wantSegments int
		// wantTotal 是期望的"总段数"。
		wantTotal int
		// wantKind 是期望的整条投递判定（"" 表示不检查）。
		wantKind contracts.DeliveryKind
		// wantCanResend 是期望的重发许可。
		wantCanResend bool
	}{
		{
			name:          "文本成功 + 图片失败 ⇒ 部分送达，整条禁止重发",
			failAt:        2,
			sendErr:       errors.New("429 too many requests"),
			wantErr:       true,
			wantSegments:  1,
			wantTotal:     2,
			wantKind:      contracts.DeliveryFailedAmbiguous,
			wantCanResend: false,
		},
		{
			name:          "第一个组件就失败 ⇒ 确定未送达，可重发",
			failAt:        1,
			sendErr:       errors.New("429 too many requests"),
			wantErr:       true,
			wantSegments:  0,
			wantTotal:     2,
			wantKind:      contracts.DeliveryFailedDefinite,
			wantCanResend: true,
		},
		{
			name:         "全部成功 ⇒ 无错误",
			failAt:       0,
			wantErr:      false,
			wantSegments: 2,
			wantTotal:    2,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			platform := &componentSender{failAt: tc.failAt, err: tc.sendErr, id: "pm-1"}
			svc := sendservice.NewService(platform, nil, 100)
			sender := &contractsSender{svc: svc}

			components := []datamodel.Component{
				&datamodel.TextComponent{Text: "看这张图"},
				&datamodel.ImageComponent{
					ByteComponent: datamodel.ByteComponent{BinaryData: []byte{0x89, 0x50, 0x4e, 0x47}},
				},
			}

			_, err := sender.Send(context.Background(), "s1", components, contracts.OutboundOptions{})
			if !tc.wantErr {
				require.NoError(t, err, "全部成功时不应报错")
				assert.Equal(t, 2, platform.callCount(), "两个组件都应被投递")
				return
			}

			require.Error(t, err, "失败时必须报错")

			// 错误上必须携带结构化的投递结果（跨包边界不丢判定）。
			outcome, ok := contracts.DeliveryOutcomeOf(err)
			require.True(t, ok, "投递错误必须携带结构化的投递结果")

			// ① 分段进度反映真实情况。
			assert.Equal(t, tc.wantSegments, outcome.Segments, "已发出段数必须准确")
			assert.Equal(t, tc.wantTotal, outcome.Total, "总段数必须准确")

			// ② 整条判定。
			if tc.wantKind != "" {
				assert.Equal(t, tc.wantKind, outcome.Kind, "整条投递判定不符")
			}
			assert.Equal(t, tc.wantCanResend, outcome.CanResend(), "重发许可不符")
		})
	}
}

// TestAggregateComponentOutcomeDerivesPartialDelivery 验证分段进度的**推导规则**
// 本身（不经过真实的发送服务，纯函数层）。
//
// 三条规则：
//   - **一个都没发出去**（sent=0）⇒ 沿用底层判定（确定未送达 ⇒ 可重发）；
//   - **前组件已发出**（sent>0）⇒ 整条 forced 成 **failed_ambiguous**、
//     Retryable=false（重发会重复已送达的那些组件）；
//   - **分段进度被如实填上**（Segments/Total）。
func TestAggregateComponentOutcomeDerivesPartialDelivery(t *testing.T) {
	cases := []struct {
		name string
		// res 是发送服务的结果（nil 表示"没有结果"）。
		res *sendservice.SendResult
		// err 是失败错误。
		err error
		// sent / total 是分段进度。
		sent, total int
		// wantKind 是期望的整条判定。
		wantKind contracts.DeliveryKind
		// wantRetryable 是期望的错误性质。
		wantRetryable bool
		// wantCanResend 是期望的重发许可。
		wantCanResend bool
	}{
		{
			name: "什么都没发出去 + 限流 ⇒ 确定未送达，可重发",
			res: &sendservice.SendResult{Sent: false, Outcome: contracts.DeliveryOutcome{
				Kind: contracts.DeliveryFailedDefinite, Reason: "平台限流", Retryable: true,
			}},
			err:           errors.New("429 too many requests"),
			sent:          0,
			total:         2,
			wantKind:      contracts.DeliveryFailedDefinite,
			wantRetryable: true,
			wantCanResend: true,
		},
		{
			name: "前组件已发出 + 限流 ⇒ 整条 ambiguous，禁止重发",
			res: &sendservice.SendResult{Sent: false, Outcome: contracts.DeliveryOutcome{
				Kind: contracts.DeliveryFailedDefinite, Reason: "平台限流", Retryable: true,
			}},
			err:           errors.New("429 too many requests"),
			sent:          1,
			total:         2,
			wantKind:      contracts.DeliveryFailedAmbiguous,
			wantRetryable: false,
			wantCanResend: false,
		},
		{
			name: "没有结果对象时从错误里取判定（仍尊重部分投递规则）",
			err: &contracts.DeliveryError{
				Outcome: contracts.DeliveryOutcome{
					Kind: contracts.DeliveryFailedDefinite, Reason: "确定未送达", Retryable: true,
				},
				Err: errors.New("boom"),
			},
			sent:          1,
			total:         3,
			wantKind:      contracts.DeliveryFailedAmbiguous,
			wantRetryable: false,
			wantCanResend: false,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			outcome := aggregateComponentOutcome(tc.res, tc.err, tc.sent, tc.total)
			assert.Equal(t, tc.wantKind, outcome.Kind, "整条判定不符")
			assert.Equal(t, tc.wantRetryable, outcome.Retryable, "错误性质不符")
			assert.Equal(t, tc.wantCanResend, outcome.CanResend(), "重发许可不符")
			assert.Equal(t, tc.sent, outcome.Segments, "已发出段数必须如实填上")
			assert.Equal(t, tc.total, outcome.Total, "总段数必须如实填上")
		})
	}
}
