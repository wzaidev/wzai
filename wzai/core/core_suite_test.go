package core

import (
	"errors"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// suiteEvent 构造一个群聊消息事件。
func suiteEvent(text, userID string) *Event {
	return &Event{
		Kind:        KindMessage,
		Type:        "message.group",
		Routes:      BuildRoutes("test", "message", "group"),
		Adapter:     "test",
		BotID:       "bot1",
		MessageType: "group",
		GroupID:     "9000",
		UserID:      userID,
		Sender:      SenderInfo{UserID: userID, Nickname: "u" + userID},
		Message:     AsMessage(text),
	}
}

// suiteManager 构造带主人/管理员名单的命令管理器。
func suiteManager() (*CommandManager, *Permission) {
	perm := NewPermission()
	perm.SetOwners([]any{"10001"})
	perm.SetAdmins([]any{"10002"})
	return NewCommandManager(perm, func() string { return "." }, nil), perm
}

// TestCommandDispatchMatching 覆盖前缀、命令名、别名与参数解析。
func TestCommandDispatchMatching(t *testing.T) {
	cases := []struct {
		name       string
		command    Command
		text       string
		wantMatch  bool
		wantArgs   []string
		wantPrefix string
	}{
		{
			name:       "命令名匹配",
			command:    Command{Name: "help"},
			text:       ".help",
			wantMatch:  true,
			wantArgs:   []string{},
			wantPrefix: ".",
		},
		{
			name:       "命令名带参数",
			command:    Command{Name: "echo"},
			text:       ".echo a b",
			wantMatch:  true,
			wantArgs:   []string{"a", "b"},
			wantPrefix: ".",
		},
		{
			name:       "别名匹配",
			command:    Command{Name: "help", Aliases: []string{"h", "帮助"}},
			text:       ".帮助 x",
			wantMatch:  true,
			wantArgs:   []string{"x"},
			wantPrefix: ".",
		},
		{
			name:      "缺少前缀不匹配",
			command:   Command{Name: "help"},
			text:      "help",
			wantMatch: false,
		},
		{
			name:       "前缀后带空格",
			command:    Command{Name: "help"},
			text:       ". help",
			wantMatch:  true,
			wantArgs:   []string{},
			wantPrefix: ".",
		},
		{
			name:      "单词边界不匹配",
			command:   Command{Name: "help"},
			text:      ".helper",
			wantMatch: false,
		},
		{
			name:      "空正文不匹配",
			command:   Command{Name: "help"},
			text:      ".",
			wantMatch: false,
		},
		{
			name:       "自定义前缀",
			command:    Command{Name: "help", Prefixes: []string{"/"}},
			text:       "/help",
			wantMatch:  true,
			wantArgs:   []string{},
			wantPrefix: "/",
		},
		{
			name:       "允许无前缀调用",
			command:    Command{Name: "help", Prefixes: []string{""}},
			text:       "help",
			wantMatch:  true,
			wantArgs:   []string{},
			wantPrefix: "",
		},
		{
			name:       "多前缀取最长",
			command:    Command{Name: "help", Prefixes: []string{"!", "!!"}},
			text:       "!!help",
			wantMatch:  true,
			wantArgs:   []string{},
			wantPrefix: "!!",
		},
		{
			name:       "正则捕获组作为参数",
			command:    Command{Name: "echo", Match: regexp.MustCompile(`^echo (\S+)$`)},
			text:       ".echo hi",
			wantMatch:  true,
			wantArgs:   []string{"hi"},
			wantPrefix: ".",
		},
		{
			name:      "正则不匹配",
			command:   Command{Name: "echo", Match: regexp.MustCompile(`^echo (\S+)$`)},
			text:      ".other hi",
			wantMatch: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, _ := suiteManager()
			var got *CommandContext
			cmd := tc.command
			cmd.Handler = func(c *CommandContext) { got = c }
			m.Register("demo", &cmd)

			ok := m.Dispatch(suiteEvent(tc.text, "1"))
			require.Equal(t, tc.wantMatch, ok, "派发结果不符")
			if !tc.wantMatch {
				assert.Nil(t, got, "未匹配的命令不应执行处理器")
				return
			}
			require.NotNil(t, got)
			assert.Equal(t, tc.wantArgs, got.Args, "参数解析不符")
			assert.Equal(t, tc.wantPrefix, got.Prefix, "命中的前缀不符")
		})
	}
}

// TestCommandContextArgs 覆盖 Arg/Rest 的边界行为。
func TestCommandContextArgs(t *testing.T) {
	m, _ := suiteManager()
	var got *CommandContext
	m.Register("demo", &Command{
		Name: "echo",
		Handler: func(c *CommandContext) {
			got = c
		},
	})
	require.True(t, m.Dispatch(suiteEvent(".echo a b c", "1")))
	require.NotNil(t, got)

	assert.Equal(t, "a", got.Arg(0))
	assert.Equal(t, "c", got.Arg(2))
	assert.Equal(t, "", got.Arg(3), "越界下标应返回空串")
	assert.Equal(t, "", got.Arg(-1), "负数下标应返回空串")
	assert.Equal(t, "b c", got.Rest(1))
	assert.Equal(t, "a b c", got.Rest(0))
	assert.Equal(t, "", got.Rest(9), "越界起点应返回空串")
	assert.Equal(t, "a b c", got.Rest(-3), "负数起点按 0 处理")
}

// TestRoleHierarchy 覆盖角色阶梯以及主人/管理员/群角色的优先级。
func TestRoleHierarchy(t *testing.T) {
	cases := []struct {
		name        string
		setup       func(p *Permission, e *Event)
		clearUserID bool
		want        Role
	}{
		{
			name:  "配置主人是 master",
			setup: func(p *Permission, e *Event) { p.SetOwners([]any{e.UserID}) },
			want:  RoleMaster,
		},
		{
			name:  "配置管理员是 admin",
			setup: func(p *Permission, e *Event) { p.SetAdmins([]any{e.UserID}) },
			want:  RoleAdmin,
		},
		{
			name:  "群主是 owner",
			setup: func(p *Permission, e *Event) { e.Sender.Role = "owner" },
			want:  RoleOwner,
		},
		{
			name:  "群管理员是 admin",
			setup: func(p *Permission, e *Event) { e.Sender.Role = "admin" },
			want:  RoleAdmin,
		},
		{
			name:  "普通成员是 member",
			setup: func(p *Permission, e *Event) {},
			want:  RoleMember,
		},
		{
			name: "主人优先于群主",
			setup: func(p *Permission, e *Event) {
				p.SetOwners([]any{e.UserID})
				e.Sender.Role = "owner"
			},
			want: RoleMaster,
		},
		{
			name: "群主优先于配置管理员",
			setup: func(p *Permission, e *Event) {
				p.SetAdmins([]any{e.UserID})
				e.Sender.Role = "owner"
			},
			want: RoleOwner,
		},
		{
			name: "私聊里的群角色不生效",
			setup: func(p *Permission, e *Event) {
				e.MessageType = "private"
				e.Sender.Role = "owner"
			},
			want: RoleMember,
		},
		{
			name:        "Sender.UserID 作为兜底身份",
			setup:       func(p *Permission, e *Event) { p.SetOwners([]any{"42"}) },
			clearUserID: true,
			want:        RoleMaster,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := NewPermission()
			e := suiteEvent("hi", "42")
			if tc.clearUserID {
				e.UserID = ""
			}
			tc.setup(p, e)
			assert.Equal(t, tc.want, p.RoleOf(e), "角色解析不符")
		})
	}
}

// TestRoleAllowsOrdering 覆盖角色比较的顺序。
func TestRoleAllowsOrdering(t *testing.T) {
	cases := []struct {
		name string
		role Role
		need Role
		want bool
	}{
		{name: "成员满足空要求", role: RoleMember, need: "", want: true},
		{name: "成员满足成员要求", role: RoleMember, need: RoleMember, want: true},
		{name: "成员不满足管理员要求", role: RoleMember, need: RoleAdmin, want: false},
		{name: "管理员满足管理员要求", role: RoleAdmin, need: RoleAdmin, want: true},
		{name: "管理员不满足群主要求", role: RoleAdmin, need: RoleOwner, want: false},
		{name: "群主满足管理员要求", role: RoleOwner, need: RoleAdmin, want: true},
		{name: "群主不满足主人要求", role: RoleOwner, need: RoleMaster, want: false},
		{name: "主人满足群主要求", role: RoleMaster, need: RoleOwner, want: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.role.Allows(tc.need))
		})
	}
}

// TestPermissionGateRejectsUnderprivileged 覆盖权限闸门：权限不足时命令被消费但不执行。
func TestPermissionGateRejectsUnderPrivileged(t *testing.T) {
	cases := []struct {
		name       string
		need       Role
		userID     string
		groupRole  string
		wantCalled bool
	}{
		{name: "成员执行成员命令", need: RoleMember, userID: "500", wantCalled: true},
		{name: "成员执行管理员命令被拒", need: RoleAdmin, userID: "500", wantCalled: false},
		{name: "群管理员执行管理员命令", need: RoleAdmin, userID: "500", groupRole: "admin", wantCalled: true},
		{name: "群主执行群主命令", need: RoleOwner, userID: "500", groupRole: "owner", wantCalled: true},
		{name: "配置管理员不满足群主命令", need: RoleOwner, userID: "10002", wantCalled: false},
		{name: "配置主人执行群主命令", need: RoleOwner, userID: "10001", wantCalled: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, _ := suiteManager()
			called := false
			m.Register("demo", &Command{
				Name:       "cmd",
				Permission: tc.need,
				Handler:    func(*CommandContext) { called = true },
			})
			e := suiteEvent(".cmd", tc.userID)
			e.Sender.Role = tc.groupRole

			// 无论是否放行，命令行都应被消费（不暴露命令是否存在）。
			require.True(t, m.Dispatch(e), "被拒绝的命令也应消费事件")
			assert.Equal(t, tc.wantCalled, called, "权限闸门结果不符")
		})
	}
}

// TestPermissionAllowedResolvesScope 覆盖 user > group > global 的解析顺序。
func TestPermissionAllowedResolvesScope(t *testing.T) {
	p := NewPermission()
	p.SetAccess(&AccessControl{
		Version: 1,
		Global: AccessScope{
			Plugins: map[string]AccessAction{"chat": ActionAllow},
		},
		Groups: map[string]AccessScope{
			"9000": {Plugins: map[string]AccessAction{"chat": ActionBlock}},
		},
		Users: map[string]AccessScope{
			"42": {Plugins: map[string]AccessAction{"chat": ActionAllow}},
		},
	})

	blocked := suiteEvent("hi", "43")
	assert.False(t, p.Allowed(blocked, "chat", ""), "群级黑名单应拦截普通成员")
	assert.True(t, p.Allowed(suiteEvent("hi", "42"), "chat", ""), "用户级规则优先于群级规则")
	assert.True(t, p.Allowed(suiteEvent("hi", "43"), "help", ""), "无关插件应放行")

	// 空事件不应 panic。
	assert.NotPanics(t, func() { _ = p.Allowed(nil, "chat", "") })
}

// TestEventBusRouteDispatch 覆盖路由匹配表。
func TestEventBusRouteDispatch(t *testing.T) {
	cases := []struct {
		name      string
		route     string
		eventType string
		routes    []string
		wantHit   bool
	}{
		{name: "精确路由", route: "message.group", eventType: "message.group", wantHit: true},
		{name: "类型不匹配", route: "message.group", eventType: "message.private", wantHit: false},
		{name: "层级路由命中", route: "message", eventType: "message.group", routes: []string{"message"}, wantHit: true},
		{name: "通配符命中自身", route: "message.*", eventType: "message", wantHit: true},
		{name: "通配符命中子级", route: "message.*", eventType: "message.group", wantHit: true},
		{name: "通配符不命中兄弟路由", route: "message.*", eventType: "notice.group", wantHit: false},
		{name: "全匹配路由", route: "*", eventType: "anything", wantHit: true},
		{name: "事件 Routes 命中", route: "notice.group.poke", eventType: "other", routes: []string{"notice.group.poke"}, wantHit: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bus := NewEventBus(nil)
			hits := 0
			bus.Register(tc.route, func(*Event) { hits++ }, "test", 100)

			bus.DispatchDirect(&Event{Type: tc.eventType, Routes: tc.routes})
			if tc.wantHit {
				assert.Equal(t, 1, hits, "路由应命中一次")
			} else {
				assert.Equal(t, 0, hits, "路由不应命中")
			}
		})
	}
}

// TestEventBusUnsubscribe 覆盖注销后不再收到事件，且空路由被清理。
func TestEventBusUnsubscribe(t *testing.T) {
	bus := NewEventBus(nil)
	hits := 0
	unsub := bus.Register("message", func(*Event) { hits++ }, "test", 100)

	bus.DispatchDirect(&Event{Type: "message"})
	require.Equal(t, 1, hits)

	unsub()
	bus.DispatchDirect(&Event{Type: "message"})
	assert.Equal(t, 1, hits, "注销后不应再收到事件")

	// 重复注销必须安全。
	assert.NotPanics(t, func() { unsub() })

	stats, ok := bus.Stats()["routes"].(map[string]int)
	require.True(t, ok)
	assert.NotContains(t, stats, "message", "注销后不应残留空路由")
}

// TestEventBusPriorityAcrossRoutes 覆盖跨路由的优先级顺序（数字小者优先）。
func TestEventBusPriorityAcrossRoutes(t *testing.T) {
	// 路由遍历顺序来自 map，重复多次以覆盖各种顺序。
	for i := 0; i < 50; i++ {
		bus := NewEventBus(nil)
		var order []string
		bus.Register("message", func(*Event) { order = append(order, "low-prio-route") }, "a", 10)
		bus.Register("message.group", func(*Event) { order = append(order, "high-prio-route") }, "b", 100)

		bus.DispatchDirect(&Event{Type: "message.group", Routes: []string{"message"}})
		require.Len(t, order, 2)
		require.Equal(t, "low-prio-route", order[0], "低优先级处理器应先执行")
		require.Equal(t, "high-prio-route", order[1])
	}
}

// TestEventBusDispatchNilEvent 覆盖空事件不会 panic。
func TestEventBusDispatchNilEvent(t *testing.T) {
	bus := NewEventBus(nil)
	assert.NotPanics(t, func() {
		bus.Dispatch(nil)
		bus.DispatchDirect(nil)
	})
}

// TestAdapterContextSelfEchoSuppression 覆盖适配器自回声抑制。
func TestAdapterContextSelfEchoSuppression(t *testing.T) {
	cases := []struct {
		name       string
		userID     string
		senderID   string
		suppress   bool
		wantHits   int
		useRaw     bool
		registerID string
	}{
		{name: "开启抑制后丢弃自己的消息", userID: "bot1", suppress: true, wantHits: 0, registerID: "bot1"},
		{name: "开启抑制后保留他人消息", userID: "user2", suppress: true, wantHits: 1, registerID: "bot1"},
		{name: "关闭抑制后保留自己的消息", userID: "bot1", suppress: false, wantHits: 1, registerID: "bot1"},
		{name: "仅 Sender.UserID 时同样抑制", senderID: "bot1", suppress: true, wantHits: 0, registerID: "bot1"},
		{name: "DispatchRaw 不做抑制", userID: "bot1", suppress: true, wantHits: 1, useRaw: true, registerID: "bot1"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bus := NewEventBus(nil)
			actx := NewAdapterContext("test", bus, NewCapabilityRegistry(), nil)
			actx.RegisterBot(&Bot{ID: tc.registerID, Adapter: "test"})
			actx.SetSuppressSelf(tc.suppress)

			hits := 0
			bus.Register("message", func(*Event) { hits++ }, "test", 100)

			ev := &Event{
				Kind:        KindMessage,
				Type:        "message.group",
				Routes:      []string{"message"},
				Adapter:     "test",
				MessageType: "group",
				GroupID:     "9000",
				UserID:      tc.userID,
				Sender:      SenderInfo{UserID: tc.senderID},
				Message:     AsMessage("echo"),
			}
			if tc.useRaw {
				actx.DispatchRaw(ev)
			} else {
				actx.Dispatch(ev)
			}
			assert.Equal(t, tc.wantHits, hits, "自回声抑制结果不符")
		})
	}
}

// TestEventReplyWithoutBot 覆盖没有机器人时 Reply/Send 返回错误而不是 panic。
func TestEventReplyWithoutBot(t *testing.T) {
	cases := []struct {
		name  string
		event *Event
	}{
		{name: "空事件", event: nil},
		{name: "没有 Bot 的事件", event: &Event{Message: AsMessage("hi")}},
		{name: "没有 Bot 也没有消息的事件", event: &Event{}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				sent *SentMessage
				err  error
			)
			require.NotPanics(t, func() {
				sent, err = tc.event.Reply("hello", false)
			})
			assert.Nil(t, sent)
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrNoBot), "应返回 ErrNoBot，实际: %v", err)
		})
	}

	// Send 同样不能 panic。
	var err error
	require.NotPanics(t, func() {
		_, err = (&Event{}).Send(MessageTarget{Type: "private", UserID: "1"}, "hi")
	})
	assert.True(t, errors.Is(err, ErrNoBot), "应返回 ErrNoBot，实际: %v", err)
}

// TestEventReplyWithBot 覆盖有机器人时的发送与引用行为。
func TestEventReplyWithBot(t *testing.T) {
	var gotTarget MessageTarget
	var gotMessage *Message
	bot := &Bot{
		ID:      "bot1",
		Adapter: "test",
		SendMessage: func(target MessageTarget, m *Message) (*SentMessage, error) {
			gotTarget = target
			gotMessage = m
			return &SentMessage{MessageID: "s1"}, nil
		},
	}
	e := &Event{
		Kind:        KindMessage,
		Type:        "message.group",
		MessageType: "group",
		GroupID:     "9000",
		UserID:      "42",
		MessageID:   "m1",
		Bot:         bot,
		Message:     AsMessage("hi"),
	}

	sent, err := e.Reply("pong", true)
	require.NoError(t, err)
	require.NotNil(t, sent)
	assert.Equal(t, "s1", sent.MessageID)
	assert.Equal(t, "group", gotTarget.Type)
	assert.Equal(t, "9000", gotTarget.GroupID)
	require.NotNil(t, gotMessage)
	assert.Equal(t, "m1", gotMessage.QuoteID(), "引用消息应带上被引用的消息 ID")
	assert.Equal(t, "pong", gotMessage.Text())
}

// TestBotNilCallbacks 覆盖缺少适配器回调时返回错误而不是 panic。
func TestBotNilCallbacks(t *testing.T) {
	var bot *Bot
	var err error
	require.NotPanics(t, func() {
		_, err = bot.SendToUser("1", "hi")
	})
	assert.True(t, errors.Is(err, ErrBotUnavailable))

	empty := &Bot{ID: "bot1"}
	require.NotPanics(t, func() {
		_, err = empty.SendToGroup("1", "hi")
	})
	assert.True(t, errors.Is(err, ErrBotUnavailable))

	require.NotPanics(t, func() {
		err = empty.RecallMessage("m1")
	})
	assert.True(t, errors.Is(err, ErrBotUnavailable))

	require.NotPanics(t, func() {
		_, err = empty.GetMessage("m1")
	})
	assert.True(t, errors.Is(err, ErrBotUnavailable))
}
