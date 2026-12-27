package sendservice

// 本文件验证**续传路径的接线**（投递侧暂存 + 人工触发续传）。
//
// 关注点三条：
//
//  1. **部分投递失败** ⇒ outcome 带 SegmentRefs + ResumeToken ✓，
//     暂存里有**全部段正文** ✓ ⇒ 而 **outcome 的 JSON 里绝不能出现正文** ✓；
//  2. **人为触发**续传 ⇒ 只发**剩下**的那几段 ✓ ⇒ 已送达的段**一个都不重发** ✓；
//  3. **未触发 ⇒ 一条都不发** ✓ —— 钉死「不自动重发」这条红线 ✓✓
//     （自动续传 ⇒ 用户先看到报错、随后又收到消息 ✗ —— 那比不重试更糟 ✗）。
//
// ⚠️ 每个测试都有界：context 超时 + require/assert 立即失败；**绝不用固定 sleep** ✓。

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/services/ratelimit"
	"github.com/maibot/maibot/internal/services/retry"
)

// fakeSegmentSender 是可控的出站投递桩：第 failAt 次尝试失败。
//
// 它把「每次尝试的正文」与「成功送达的正文」分开记 ——
// 这样「未触发 ⇒ 一条都不发」这条断言才有意义 ✓（尝试次数停在失败那次 ✓）。
type fakeSegmentSender struct {
	mu       sync.Mutex
	attempts []string // 每次尝试的正文（含失败那次 ✓）
	sent     []string // 成功送达的正文（按顺序 ✓）
	failAt   int      // 第几次尝试失败（1 起；0 = 永不失败）
}

// Send 实现 PlatformSender。
func (f *fakeSegmentSender) Send(_ context.Context, _ string, components []datamodel.Component, _ contracts.OutboundOptions) (string, error) {
	text := ""
	for _, comp := range components {
		if tc, ok := comp.(*datamodel.TextComponent); ok {
			text += tc.Text
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attempts = append(f.attempts, text)
	if f.failAt > 0 && len(f.attempts) == f.failAt {
		return "", errors.New("平台投递失败（测试桩）")
	}
	f.sent = append(f.sent, text)
	return "msg-" + strconv.Itoa(len(f.sent)), nil
}

// snapshot 返回发送记录的快照（避免测试与投递并发时读竞态 ✓）。
func (f *fakeSegmentSender) snapshot() (attempts, sent []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.attempts...), append([]string(nil), f.sent...)
}

// resumeTestText 造一条会被拆成**五段**的文本（每句 ~70 字 ⇒ 每句自成一段 ✓）。
//
// ⚠️ 每段的文字**必须互不相同** ✓ —— 否则「已送达的段不许重发」这条断言
// 会因为文字相同而失去意义（分不清是哪一段）✗。
func resumeTestText() string {
	var sb strings.Builder
	for i := 1; i <= 5; i++ {
		sb.WriteString("第")
		sb.WriteString(strconv.Itoa(i))
		sb.WriteString("段续传正文")
		sb.WriteString(strings.Repeat("甲", 60))
		sb.WriteString("。")
	}
	return sb.String()
}

// TestPartialDeliveryStoresSegmentsAndEnablesResume 验证：
// 部分投递失败 ⇒ outcome 带 refs + token ✓ ⇒ 暂存里有正文 ✓
// ⇒ 而 **outcome 的 JSON 里没有正文** ✓。
func TestPartialDeliveryStoresSegmentsAndEnablesResume(t *testing.T) {
	cases := []struct {
		name   string
		failAt int
	}{
		{name: "第 2 段失败（已送达 1 段）", failAt: 2},
		{name: "第 3 段失败（已送达 2 段）", failAt: 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			staging := retry.NewSegmentStaging(time.Minute, 8, 64*1024)
			platform := &fakeSegmentSender{failAt: tc.failAt}
			svc := NewService(platform, nil, 100)
			svc.SetStaging(staging)

			text := resumeTestText()
			parts := ratelimit.SplitResponse(text, 100, 5)
			require.GreaterOrEqual(t, len(parts), 4, "测试文本必须能拆出足够的段")
			require.Greater(t, len(parts), tc.failAt, "失败段之后必须还有剩余段（否则没有续传可言）")

			res, err := svc.SendText(ctx, text, SendOptions{StreamID: "sess-resume"})
			require.Error(t, err, "第 %d 段失败 ⇒ 这次投递必须报错", tc.failAt)
			require.NotNil(t, res)

			outcome := res.Outcome
			// ① 部分投递 ⇒ outcome 带 **refs + token** ✓
			require.NotEmpty(t, outcome.ResumeToken, "部分投递必须留下续传 token")
			require.Len(t, outcome.SegmentRefs, len(parts), "段引用必须与分段数一致")
			require.Equal(t, len(parts), outcome.Total, "总段数必须写进 outcome")
			require.Equal(t, tc.failAt-1, outcome.Segments, "已送达段数必须写进 outcome")
			require.True(t, outcome.CanResume(), "有 refs + token + 剩余段 ⇒ 必须可续传")

			// 错误里带的那份 outcome 也要有续传材料（跨包边界不丢 ✓）。
			errOutcome, ok := contracts.DeliveryOutcomeOf(err)
			require.True(t, ok, "投递错误必须带结构化结果")
			require.Equal(t, outcome.ResumeToken, errOutcome.ResumeToken, "错误里的 outcome 必须带同一个 token")

			// ② 暂存里有**全部段正文** ✓（续传要发的是「已送达之后的每一段」✓）。
			bodies, refs, err := staging.Get(outcome.ResumeToken)
			require.NoError(t, err, "暂存必须能取回正文")
			require.Equal(t, parts, bodies, "暂存里必须是全部段的正文")
			require.Equal(t, outcome.SegmentRefs, refs, "暂存的段引用必须与 outcome 一致")

			// ③ **正文绝不在 outcome 的 JSON 里** ✓（它会被序列化、进日志、进回执库 ⇒ 泄正文）。
			raw, err := json.Marshal(outcome)
			require.NoError(t, err)
			for _, part := range parts {
				assert.NotContains(t, string(raw), part, "outcome 的 JSON 里绝不能出现段正文")
			}
			assert.NotContains(t, string(raw), "续传正文", "outcome 的 JSON 里绝不能出现正文片段")
			assert.Contains(t, string(raw), outcome.ResumeToken, "token 应当在 outcome 里（它是不透明的钥匙）")
		})
	}
}

// TestResumeSendsOnlyRemainingSegmentsWhenTriggered 验证：
// **人为触发**续传 ⇒ 只发剩下几段 ✓ ⇒ 已送达的段不重发 ✓
// ⇒ 且 **未触发 ⇒ 一条都不发** ✓（钉死「不自动重发」✓）。
func TestResumeSendsOnlyRemainingSegmentsWhenTriggered(t *testing.T) {
	cases := []struct {
		name   string
		failAt int
	}{
		{name: "第 2 段失败：续传只发剩下的段", failAt: 2},
		{name: "第 3 段失败：续传只发剩下的段", failAt: 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			staging := retry.NewSegmentStaging(time.Minute, 8, 64*1024)
			platform := &fakeSegmentSender{failAt: tc.failAt}
			svc := NewService(platform, nil, 100)
			svc.SetStaging(staging)

			text := resumeTestText()
			parts := ratelimit.SplitResponse(text, 100, 5)
			require.GreaterOrEqual(t, len(parts), 4, "测试文本必须能拆出足够的段")
			require.Greater(t, len(parts), tc.failAt, "失败段之后必须还有剩余段")

			res, err := svc.SendText(ctx, text, SendOptions{StreamID: "sess-resume"})
			require.Error(t, err, "第 %d 段失败 ⇒ 这次投递必须报错", tc.failAt)
			require.NotNil(t, res)
			require.NotEmpty(t, res.Outcome.ResumeToken, "部分投递必须留下续传 token")
			require.NotEmpty(t, res.DeliveryID, "结果必须带投递标识（续传按它触发）")

			// ③ **未触发 ⇒ 一条都不发** ✓ —— 失败之后系统**不会自动重发** ✓
			// （自动重发 ⇒ 用户先看到报错、随后又收到消息 ✗ —— 比不重试更糟 ✗）。
			attempts, sent := platform.snapshot()
			require.Len(t, attempts, tc.failAt, "失败后不得自动再试（尝试次数必须停在失败那次）")
			require.Len(t, sent, tc.failAt-1, "失败后不得自动重发（一条都不许多发）")
			assert.Equal(t, parts[:tc.failAt-1], sent, "已送达的就是前几段")

			// ④ **人为触发** ⇒ 只发剩下几段 ✓
			out, err := svc.ResumeDelivery(ctx, res.DeliveryID)
			require.NoError(t, err, "人工触发后必须能续传")
			require.Equal(t, len(parts)-(tc.failAt-1), out.ResumedSegments, "续传只发剩下的段")
			require.Equal(t, "sess-resume", out.SessionID, "续传必须发回原会话")

			attempts, sent = platform.snapshot()
			require.Len(t, attempts, len(parts)+1, "续传只多发剩下的那几段（失败那次也算一次尝试）")
			assert.Equal(t, parts[tc.failAt-1:], sent[tc.failAt-1:], "续传的内容必须正好是剩下的段")
			// 已送达的段**一个都不重发** ✓
			for _, delivered := range parts[:tc.failAt-1] {
				assert.NotContains(t, sent[tc.failAt-1:], delivered, "已送达的段不许重发")
			}

			// 续传成功后暂存被回收 ⇒ 再点一次也发不出去（fail closed ✓）。
			_, _, err = staging.Get(res.Outcome.ResumeToken)
			assert.ErrorIs(t, err, retry.ErrStagingNotFound, "续传成功后暂存必须被回收")
		})
	}
}
