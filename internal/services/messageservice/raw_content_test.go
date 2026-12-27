package messageservice

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
)

func forwardStoredMessage(id, sessionID string) *datamodel.SessionMessage {
	return &datamodel.SessionMessage{
		MessageID:          id,
		Timestamp:          time.Now(),
		Platform:           "test",
		MessageInfo:        datamodel.MessageInfo{UserInfo: datamodel.UserInfo{UserID: "u1", UserNickname: "小明"}},
		SessionID:          sessionID,
		ProcessedPlainText: strPtr("[合并转发]"),
		RawMessage: &datamodel.MessageSequence{Components: []datamodel.Component{
			&datamodel.ForwardNodeComponent{
				Sender: &datamodel.UserInfo{UserID: "alice", UserNickname: "Alice"},
				ForwardComponents: []datamodel.Component{
					&datamodel.TextComponent{Text: "顶层正文"},
					&datamodel.ForwardNodeComponent{
						ForwardComponents: []datamodel.Component{
							&datamodel.TextComponent{Text: "嵌套正文"},
						},
					},
				},
			},
		}},
	}
}

func strPtr(s string) *string { return &s }

// TestSaveAndDecodeForwardRawContent 验证 raw_content 字段真正可写回读。
func TestSaveAndDecodeForwardRawContent(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()
	msg := forwardStoredMessage("forward-raw-1", "sess-raw")

	require.NoError(t, SaveMessage(ctx, msg))
	seq, err := GetRawMessageByID(ctx, "forward-raw-1", "sess-raw")
	require.NoError(t, err)
	require.NotNil(t, seq)
	require.Len(t, seq.Components, 1)

	root, ok := seq.Components[0].(*datamodel.ForwardNodeComponent)
	require.True(t, ok)
	require.Equal(t, "Alice", root.Sender.UserNickname)
	require.Equal(t, "顶层正文", root.ForwardComponents[0].(*datamodel.TextComponent).Text)
	nested, ok := root.ForwardComponents[1].(*datamodel.ForwardNodeComponent)
	require.True(t, ok)
	require.Equal(t, "嵌套正文", nested.ForwardComponents[0].(*datamodel.TextComponent).Text)
}

// TestGetRawMessageByIDSessionBoundary 验证回查不跨会话；缺原始内容/未知格式显式失败。
func TestGetRawMessageByIDSessionBoundary(t *testing.T) {
	newTestDB(t)
	ctx := context.Background()
	msg := forwardStoredMessage("forward-raw-2", "sess-raw")
	require.NoError(t, SaveMessage(ctx, msg))

	rows, err := FindMessages(ctx, FindOptions{MessageID: "forward-raw-2"})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.NotEmpty(t, rows[0].RawContent, "包含转发的消息应保存可解码原始组件")

	plain := testMessage("plain-raw-2", "sess-raw", "普通消息", false)
	plain.RawMessage = &datamodel.MessageSequence{Components: []datamodel.Component{
		&datamodel.TextComponent{Text: "普通消息"},
	}}
	require.NoError(t, SaveMessage(ctx, plain))
	rows, err = FindMessages(ctx, FindOptions{MessageID: "plain-raw-2"})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Empty(t, rows[0].RawContent, "普通消息不扩张 raw_content 保存面")

	seq, err := GetRawMessageByID(ctx, "forward-raw-2", "other-session")
	require.NoError(t, err)
	assert.Nil(t, seq, "不得跨会话读取原始组件")

	seq, err = GetRawMessageByID(ctx, "forward-raw-2", "sess-raw")
	require.NoError(t, err)
	require.NotNil(t, seq)

	_, err = DecodeRawContent(nil)
	require.ErrorIs(t, err, ErrRawContentUnavailable)
	_, err = DecodeRawContent([]byte("not-ours"))
	require.ErrorIs(t, err, ErrRawContentUnavailable)
	_, err = DecodeRawContent([]byte(rawContentPrefix + "\xff"))
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrRawContentUnavailable))
}
