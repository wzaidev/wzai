package sendservice

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/services/ratelimit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordedSend struct {
	sessionID  string
	components []datamodel.Component
	opts       contracts.OutboundOptions
}

// fakeSender 记录每次发送的组件与选项。
type fakeSender struct {
	mu    sync.Mutex
	calls []recordedSend
	id    string
	err   error
}

func (f *fakeSender) Send(_ context.Context, sessionID string, components []datamodel.Component, opts contracts.OutboundOptions) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, recordedSend{sessionID: sessionID, components: components, opts: opts})
	if f.err != nil {
		return "", f.err
	}
	return f.id, nil
}

func (f *fakeSender) snapshot() []recordedSend {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedSend(nil), f.calls...)
}

// TestSendTextSingle 覆盖单条文本发送与结果字段。
func TestSendTextSingle(t *testing.T) {
	sender := &fakeSender{id: "pm-1"}
	svc := NewService(sender, nil, 100)

	res, err := svc.SendText(context.Background(), "hello", SendOptions{StreamID: "s1"})
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.True(t, res.Sent)
	assert.Equal(t, "pm-1", res.PlatformMessageID)

	calls := sender.snapshot()
	require.Len(t, calls, 1)
	assert.Equal(t, "s1", calls[0].sessionID)
	assert.Empty(t, calls[0].opts.ReplyTo)
	require.Len(t, calls[0].components, 1)
	text, ok := calls[0].components[0].(*datamodel.TextComponent)
	require.True(t, ok)
	assert.Equal(t, "hello", text.Text)

	require.Len(t, res.Components, 1)
}

// TestSendTextSplittingWithReply 覆盖长文本拆分与引用仅附加在最后一条。
func TestSendTextSplittingWithReply(t *testing.T) {
	firstPart := strings.Repeat("甲", 60) + "。"
	secondPart := strings.Repeat("乙", 60) + "。"
	longText := firstPart + secondPart

	sender := &fakeSender{id: "pm-2"}
	svc := NewService(sender, nil, 100)

	res, err := svc.SendText(context.Background(), longText, SendOptions{StreamID: "s2", ReplyTo: "reply-1"})
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.Equal(t, "pm-2", res.PlatformMessageID)

	calls := sender.snapshot()
	require.Len(t, calls, 2)

	// 第一条不带引用。
	first := calls[0]
	assert.Empty(t, first.opts.ReplyTo)
	require.Len(t, first.components, 1)
	firstText, ok := first.components[0].(*datamodel.TextComponent)
	require.True(t, ok)
	assert.Equal(t, firstPart, firstText.Text)

	// 最后一条带引用组件与 reply_to 选项。
	last := calls[1]
	assert.Equal(t, "reply-1", last.opts.ReplyTo)
	require.Len(t, last.components, 2)
	reply, ok := last.components[0].(*datamodel.ReplyComponent)
	require.True(t, ok)
	assert.Equal(t, "reply-1", reply.TargetMessageID)
	lastText, ok := last.components[1].(*datamodel.TextComponent)
	require.True(t, ok)
	assert.Equal(t, secondPart, lastText.Text)

	// 返回值是最后一次发送的结果。
	require.Len(t, res.Components, 2)
}

// TestSendEmoji 覆盖表情发送与 base64 载荷。
func TestSendEmoji(t *testing.T) {
	sender := &fakeSender{id: "emoji-1"}
	svc := NewService(sender, nil, 100)

	res, err := svc.SendEmoji(context.Background(), "Zm9v", SendOptions{StreamID: "s", ReplyTo: "r1"})
	require.NoError(t, err)
	assert.True(t, res.Sent)
	assert.Equal(t, "emoji-1", res.PlatformMessageID)

	calls := sender.snapshot()
	require.Len(t, calls, 1)
	assert.Equal(t, "r1", calls[0].opts.ReplyTo)
	require.Len(t, calls[0].components, 2)
	_, ok := calls[0].components[0].(*datamodel.ReplyComponent)
	require.True(t, ok)

	emoji, ok := calls[0].components[1].(*datamodel.EmojiComponent)
	require.True(t, ok)
	assert.Equal(t, "Zm9v", emoji.Content)
	assert.Equal(t, []byte("foo"), emoji.BinaryData)
	assert.Equal(t, "Zm9v", emoji.ToSeg().Data)

	_, err = svc.SendEmoji(context.Background(), "   ", SendOptions{})
	require.Error(t, err)
}

// TestSendImage 覆盖图片发送与 base64 载荷。
func TestSendImage(t *testing.T) {
	sender := &fakeSender{id: "image-1"}
	svc := NewService(sender, nil, 100)

	res, err := svc.SendImage(context.Background(), "aW1n", SendOptions{StreamID: "s", ReplyTo: "r2"})
	require.NoError(t, err)
	assert.True(t, res.Sent)
	assert.Equal(t, "image-1", res.PlatformMessageID)

	calls := sender.snapshot()
	require.Len(t, calls, 1)
	assert.Equal(t, "r2", calls[0].opts.ReplyTo)
	require.Len(t, calls[0].components, 2)

	img, ok := calls[0].components[1].(*datamodel.ImageComponent)
	require.True(t, ok)
	assert.Equal(t, "aW1n", img.Content)
	assert.Equal(t, []byte("img"), img.BinaryData)
	assert.Equal(t, "aW1n", img.ToSeg().Data)

	_, err = svc.SendImage(context.Background(), "", SendOptions{})
	require.Error(t, err)
}

// TestSendTextEmpty 覆盖空文本校验。
func TestSendTextEmpty(t *testing.T) {
	svc := NewService(&fakeSender{}, nil, 100)
	_, err := svc.SendText(context.Background(), "  \n ", SendOptions{})
	require.Error(t, err)
}

// TestSendError 覆盖发送失败时的结果。
func TestSendError(t *testing.T) {
	sender := &fakeSender{err: errors.New("boom")}
	svc := NewService(sender, nil, 100)

	res, err := svc.SendText(context.Background(), "hello", SendOptions{StreamID: "s"})
	require.Error(t, err)
	// 失败时**也**返回结果（Sent=false）：结构化的投递结果（outcome）
	// 必须拿得到 —— 否则上层分不出"确定没发"与"可能已发"。
	require.NotNil(t, res)
	assert.False(t, res.Sent)
	assert.True(t, res.Outcome.Failed())
	assert.False(t, res.Outcome.CanResend(), "未知错误按最坏情况处理：不确定就不重发")
}

// TestLimiterBurstAndRefill 覆盖令牌桶的突发与补充。
func TestLimiterBurstAndRefill(t *testing.T) {
	lim := ratelimit.NewLimiter(2, 1000) // 容量 2，每秒补 1000 个（约 1ms 一个）

	assert.True(t, lim.Allow())
	assert.True(t, lim.Allow())
	assert.False(t, lim.Allow(), "突发额度用完后应拒绝")

	time.Sleep(10 * time.Millisecond)
	assert.True(t, lim.Allow(), "等待后应补充令牌")
}
