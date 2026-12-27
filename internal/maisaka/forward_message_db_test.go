package maisaka

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	message "github.com/maibot/maibot/internal/common/datamodel"
)

// TestViewForwardMessageFallsBackToPersistedRawContent 验证当前 Runtime 历史已淘汰时，
// 仍可通过持久化原始组件回查；只查当前会话，错误不伪装成“消息不存在”。
func TestViewForwardMessageFallsBackToPersistedRawContent(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "session-forward-db"})
	persisted := &message.MessageSequence{Components: []message.Component{
		&message.ForwardNodeComponent{
			ForwardComponents: []message.Component{
				&message.TextComponent{Text: "持久化顶层"},
				&message.ForwardNodeComponent{
					ForwardComponents: []message.Component{
						&message.TextComponent{Text: "持久化嵌套"},
					},
				},
			},
		},
	}}
	var requestedSession, requestedID string
	rt.SetForwardMessageLookup(func(ctx context.Context, sessionID, messageID string) (*message.MessageSequence, error) {
		requestedSession, requestedID = sessionID, messageID
		return persisted, nil
	})

	content, err := rt.ViewForwardMessage("persisted-forward", []int{0, 0})
	require.NoError(t, err)
	assert.Equal(t, "session-forward-db", requestedSession, "不得跨会话回查")
	assert.Equal(t, "persisted-forward", requestedID)
	assert.Contains(t, content, "持久化嵌套")
	assert.NotContains(t, content, "持久化顶层", "path 应只展开嵌套层")
}

// TestViewForwardMessageForwardLookupErrors 验证原始组件缺失/读库失败显式报错。
func TestViewForwardMessageForwardLookupErrors(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "session-forward-db-errors"})
	rt.SetForwardMessageLookup(func(context.Context, string, string) (*message.MessageSequence, error) {
		return nil, errors.New("消息原始组件不可用")
	})
	_, err := rt.ViewForwardMessage("legacy-forward", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "读取转发消息原始内容失败")
	assert.Contains(t, err.Error(), "消息原始组件不可用")

	rt.SetForwardMessageLookup(func(context.Context, string, string) (*message.MessageSequence, error) {
		return nil, nil
	})
	_, err = rt.ViewForwardMessage("missing-forward", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "未找到目标转发消息")
}
