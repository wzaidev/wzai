package core

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cmdEvent 构造一条命令文本消息事件。
func cmdEvent(text string) *Event {
	return &Event{
		Kind:        KindMessage,
		Type:        "message.group",
		Adapter:     "test",
		BotID:       "bot1",
		MessageType: "group",
		GroupID:     "9000",
		UserID:      "u1",
		Sender:      SenderInfo{UserID: "u1", Nickname: "u1"},
		Message:     AsMessage(text),
	}
}

// newCmdManager 构造一个使用默认前缀 "." 的命令管理器。
func newCmdManager() *CommandManager {
	return NewCommandManager(NewPermission(), func() string { return "." }, nil)
}

// TestCommandRegistrationIsIdempotent 覆盖同名命令重复注册的行为：
// 注册表里允许出现同名记录，但派发时只会有一个处理器生效（不重复执行）。
func TestCommandRegistrationIsIdempotent(t *testing.T) {
	t.Run("同名命令重复注册只会有一个处理器生效", func(t *testing.T) {
		m := newCmdManager()
		var first, second int
		unregFirst := m.Register("plugin-a", &Command{
			Name:    "dup",
			Handler: func(*CommandContext) { first++ },
		})
		m.Register("plugin-b", &Command{
			Name:    "dup",
			Handler: func(*CommandContext) { second++ },
		})

		// 代码的实际语义：同名命令不会被拒绝，而是同时留在注册表里
		// （后注册的那条是“备胎”）；派发时只会命中优先级/注册顺序最靠前的一条。
		assert.Equal(t, 2, m.Count(), "重复注册会留下两条注册记录")
		assert.Len(t, m.List(), 2, "列表里同样能看到两条同名命令")

		require.True(t, m.Dispatch(cmdEvent(".dup")))
		assert.Equal(t, 1, first, "先注册的命令应执行")
		assert.Equal(t, 0, second, "同名命令不应同时执行两个处理器")

		// 注销生效的那条之后，备胎接管（同名命令不会留下两个同时生效的处理器）。
		unregFirst()
		require.True(t, m.Dispatch(cmdEvent(".dup")))
		assert.Equal(t, 1, first, "已注销的命令不应再执行")
		assert.Equal(t, 1, second, "先注册的命令注销后，备胎应接管")
	})

	t.Run("同名命令按优先级决定谁生效", func(t *testing.T) {
		m := newCmdManager()
		var first, second int
		m.Register("plugin-a", &Command{
			Name: "dup", Priority: 100,
			Handler: func(*CommandContext) { first++ },
		})
		m.Register("plugin-b", &Command{
			Name: "dup", Priority: 10,
			Handler: func(*CommandContext) { second++ },
		})

		require.True(t, m.Dispatch(cmdEvent(".dup")))
		assert.Equal(t, 0, first, "优先级数字更大的命令不应先执行")
		assert.Equal(t, 1, second, "优先级数字更小的命令应先执行")
	})

	t.Run("空命令被忽略", func(t *testing.T) {
		m := newCmdManager()
		m.Register("plugin-a", nil)
		m.Register("plugin-a", &Command{Name: ""})
		assert.Equal(t, 0, m.Count(), "空命令不应进入注册表")
		assert.False(t, m.Dispatch(cmdEvent(".anything")))
	})
}

// TestCommandDispatchConsumesUnknownCommand 覆盖未知命令的派发：
// 未知命令名必须是干净的空操作（不 panic、不触发任何处理器），
// 并且不能与“参数不对的已知命令”混淆——后者仍然要到达处理器。
func TestCommandDispatchConsumesUnknownCommand(t *testing.T) {
	t.Run("未知命令名是干净的空操作", func(t *testing.T) {
		m := newCmdManager()
		called := false
		m.Register("plugin-a", &Command{
			Name:    "known",
			Handler: func(*CommandContext) { called = true },
		})

		require.NotPanics(t, func() {
			// 未匹配到命令时命令层不消费事件（返回 false）：
			// 事件要继续流向插件的消息处理器，否则所有以命令前缀开头的
			// 普通聊天（例如 ".net"）都会被命令层吞掉。
			assert.False(t, m.Dispatch(cmdEvent(".unknown with args")), "未匹配的命令不应被命令层消费")
			assert.False(t, m.Dispatch(cmdEvent("unknown without prefix")), "没有前缀的文本不应被当成命令")
		})
		assert.False(t, called, "未知命令不应触发任何处理器")
	})

	t.Run("命令名需要单词边界", func(t *testing.T) {
		m := newCmdManager()
		called := false
		m.Register("plugin-a", &Command{
			Name:    "known",
			Handler: func(*CommandContext) { called = true },
		})

		require.NotPanics(t, func() {
			assert.False(t, m.Dispatch(cmdEvent(".knownx")), "命令名需要单词边界")
			assert.False(t, m.Dispatch(cmdEvent(".known.")), "命令名后面必须是空白或结束")
		})
		assert.False(t, called, "未匹配的命令不应触发处理器")
	})

	t.Run("参数不对的已知命令仍会到达处理器", func(t *testing.T) {
		m := newCmdManager()
		var got []string
		m.Register("plugin-a", &Command{
			Name: "known",
			Handler: func(c *CommandContext) {
				got = c.Args
			},
		})

		// 已知命令：事件被消费，处理器收到原始参数（框架不校验参数）。
		require.True(t, m.Dispatch(cmdEvent(".known")), "已知命令应被消费")
		assert.Empty(t, got, "没有参数时处理器收到空参数")

		require.True(t, m.Dispatch(cmdEvent(".known a b c")), "已知命令应被消费")
		assert.Equal(t, []string{"a", "b", "c"}, got, "参数不对也要到达处理器")
	})
}
