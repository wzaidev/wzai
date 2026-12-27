package tools

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	message "github.com/maibot/maibot/internal/common/datamodel"
)

func forwardTestUser(id, nickname string) *message.UserInfo {
	return &message.UserInfo{UserID: id, UserNickname: nickname}
}

func forwardTestComponents() []message.Component {
	return []message.Component{
		&message.TextComponent{Text: "转发前的普通正文"},
		&message.ForwardNodeComponent{
			Sender: forwardTestUser("alice", "Alice"),
			ForwardComponents: []message.Component{
				&message.TextComponent{Text: "顶层正文"},
				&message.ForwardNodeComponent{
					Sender: forwardTestUser("bob", "Bob"),
					ForwardComponents: []message.Component{
						&message.TextComponent{Text: "嵌套正文"},
					},
				},
			},
		},
	}
}

// TestExpandForwardMessageComponentsNestedAndPath 验证逐层展开与 path 语义。
func TestExpandForwardMessageComponentsNestedAndPath(t *testing.T) {
	components := forwardTestComponents()

	top, err := ExpandForwardMessageComponents(components, nil)
	require.NoError(t, err)
	assert.Contains(t, top, "Alice")
	assert.Contains(t, top, "顶层正文")
	assert.Contains(t, top, "path=[0,0]")
	assert.NotContains(t, top, "嵌套正文", "顶层不能把嵌套正文一次性倾倒出来")

	nested, err := ExpandForwardMessageComponents(components, []int{0, 0})
	require.NoError(t, err)
	assert.Contains(t, nested, "Bob")
	assert.Contains(t, nested, "嵌套正文")
	assert.NotContains(t, nested, "顶层正文")
}

// TestExpandForwardMessageComponentsRejectsInvalidTargets 验证路径越界与非转发目标。
func TestExpandForwardMessageComponentsRejectsInvalidTargets(t *testing.T) {
	components := forwardTestComponents()

	_, err := ExpandForwardMessageComponents(components, []int{1})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "第 1 级索引 1 超出范围")

	_, err = ExpandForwardMessageComponents(components, []int{0, 1})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "第 2 级索引 1 超出范围")

	_, err = ExpandForwardMessageComponents([]message.Component{
		&message.TextComponent{Text: "普通消息"},
	}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "不是可展开查看的转发消息")
}
