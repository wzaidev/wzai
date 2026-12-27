package maisaka

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	message "github.com/maibot/maibot/internal/common/datamodel"
	maisakaCtx "github.com/maibot/maibot/internal/maisaka/context"
)

func addForwardHistoryMessage(rt *Runtime, id string, components ...message.Component) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.chatHistory = append(rt.chatHistory, &maisakaCtx.SessionBackedMessage{
		ContentMessage: maisakaCtx.ContentMessage{
			RawMessage: maisakaCtx.MessageSequence{Components: components},
			MessageID:  id,
			TS:         time.Now(),
		},
	})
}

// TestViewForwardMessageSearchCallRoundTrip 验证内置 deferred 工具从检索到真实历史展开的闭环。
func TestViewForwardMessageSearchCallRoundTrip(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "session-forward"})
	addForwardHistoryMessage(rt, "forward-1", &message.ForwardNodeComponent{
		Sender: &message.UserInfo{UserID: "alice", UserNickname: "Alice"},
		ForwardComponents: []message.Component{
			&message.TextComponent{Text: "顶层正文"},
			&message.ForwardNodeComponent{
				Sender: &message.UserInfo{UserID: "bob", UserNickname: "Bob"},
				ForwardComponents: []message.Component{
					&message.TextComponent{Text: "嵌套正文"},
				},
			},
		},
	})

	surface := pluginToolNames(rt.allToolOptions())
	assert.True(t, surface["tool_search"], "内置 deferred 存在时必须暴露检索入口")
	assert.True(t, surface["tool_call"], "内置 deferred 存在时必须暴露调用入口")
	assert.False(t, surface["view_forward_message"], "deferred 工具本身不直接进 prompt")

	searchOut := rt.executeBuiltinTool(context.Background(), "tool_search", map[string]any{
		"query": "view_forward_message",
	})
	require.Contains(t, searchOut, "view_forward_message")
	require.Contains(t, searchOut, "msg_id")

	top := rt.executeBuiltinTool(context.Background(), "tool_call", map[string]any{
		"name":      "view_forward_message",
		"arguments": map[string]any{"msg_id": "forward-1"},
	})
	assert.Contains(t, top, "Alice")
	assert.Contains(t, top, "顶层正文")
	assert.Contains(t, top, "path=[0,0]")
	assert.NotContains(t, top, "嵌套正文")

	nested := rt.executeBuiltinTool(context.Background(), "tool_call", map[string]any{
		"name": "view_forward_message",
		"arguments": map[string]any{
			"msg_id": "forward-1",
			"path":   []any{float64(0), float64(0)},
		},
	})
	assert.Contains(t, nested, "Bob")
	assert.Contains(t, nested, "嵌套正文")
}

// TestViewForwardMessageReportsHistoryAndPathErrors 验证不存在、非转发与路径越界均明确失败。
func TestViewForwardMessageReportsHistoryAndPathErrors(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "session-forward-errors"})
	addForwardHistoryMessage(rt, "plain-1", &message.TextComponent{Text: "普通消息"})

	_, err := rt.ViewForwardMessage("missing", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "未找到目标转发消息")

	_, err = rt.ViewForwardMessage("plain-1", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "不是可展开查看的转发消息")

	addForwardHistoryMessage(rt, "forward-2", &message.ForwardNodeComponent{
		ForwardComponents: []message.Component{&message.TextComponent{Text: "只有顶层"}},
	})
	_, err = rt.ViewForwardMessage("forward-2", []int{0, 0})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "第 2 级索引 0 超出范围")
}
