package core

import (
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestEventBusRoutePriorityIsDeterministic 覆盖重叠路由的派发顺序：
// 顺序必须由（优先级、路由具体度、注册顺序）决定，与 map 遍历顺序无关。
func TestEventBusRoutePriorityIsDeterministic(t *testing.T) {
	cases := []struct {
		name string
		// eventType 是事件自身的类型，routes 是层级路由（由具体到宽泛）。
		eventType string
		routes    []string
		// registered 是要注册的路由，handlers 是与之对应的处理器名字。
		registered []string
		handlers   []string
		// want 是期望的触发顺序（越具体的路由越靠前）。
		want []string
	}{
		{
			name:       "私聊路由最先",
			eventType:  "message.private",
			routes:     BuildRoutes("adapter", "message", "private"),
			registered: []string{"message", "message.private", "adapter:message"},
			handlers:   []string{"plain", "private", "adapter"},
			want:       []string{"private", "adapter", "plain"},
		},
		{
			name:       "群聊路由最先",
			eventType:  "message.group",
			routes:     BuildRoutes("adapter", "message", "group"),
			registered: []string{"message", "message.group", "adapter:message"},
			handlers:   []string{"plain", "group", "adapter"},
			want:       []string{"group", "adapter", "plain"},
		},
		{
			// 具体度阶梯：通配路由 "message.*"(3) 比前缀路由 "message"(2) 更具体。
			name:       "通配路由比前缀路由更具体",
			eventType:  "message",
			routes:     []string{"message"},
			registered: []string{"message", "message.*"},
			handlers:   []string{"exact", "wildcard"},
			want:       []string{"wildcard", "exact"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// 重复多次派发，覆盖 map 遍历顺序的各种可能。
			for round := 0; round < 20; round++ {
				bus := NewEventBus(nil)
				var order []string
				for i, route := range tc.registered {
					name := tc.handlers[i]
					bus.Register(route, func(*Event) { order = append(order, name) }, "test", 100)
				}

				bus.DispatchDirect(&Event{
					Kind:   KindMessage,
					Type:   tc.eventType,
					Routes: tc.routes,
				})

				require.Len(t, order, len(tc.want), "第 %d 轮：命中的处理器数量不符", round)
				for i := range tc.want {
					require.Equal(t, tc.want[i], order[i],
						"第 %d 轮：派发顺序不符，期望 %v，实际 %v", round, tc.want, order)
				}
			}
		})
	}
}

// TestEventBusHandlerPanicIsContained 覆盖处理器 panic 时的隔离性：
// panic 不能逃逸，其他处理器照常执行，总线之后仍可继续派发。
func TestEventBusHandlerPanicIsContained(t *testing.T) {
	t.Run("同一路由上的其他处理器照常执行", func(t *testing.T) {
		bus := NewEventBus(nil)
		var sibling, other atomic.Int64

		bus.Register("message", func(*Event) { panic("boom") }, "bad", 100)
		bus.Register("message", func(*Event) { sibling.Add(1) }, "good", 100)
		bus.Register("message.private", func(*Event) { other.Add(1) }, "good", 100)

		require.NotPanics(t, func() {
			bus.DispatchDirect(&Event{
				Kind:   KindMessage,
				Type:   "message.private",
				Routes: BuildRoutes("adapter", "message", "private"),
			})
		}, "处理器 panic 不应逃逸出派发流程")

		assert.Equal(t, int64(1), sibling.Load(), "同一路由上的其他处理器应照常执行")
		assert.Equal(t, int64(1), other.Load(), "其他路由上的处理器应照常执行")
	})

	t.Run("总线在 panic 之后仍可继续派发", func(t *testing.T) {
		bus := NewEventBus(nil)
		var healthy atomic.Int64

		bus.Register("message", func(*Event) { panic("boom") }, "bad", 100)
		bus.Register("message.private", func(*Event) { healthy.Add(1) }, "good", 100)

		require.NotPanics(t, func() {
			bus.DispatchDirect(&Event{Kind: KindMessage, Type: "message.private", Routes: []string{"message.private"}})
		})
		require.Equal(t, int64(1), healthy.Load())

		// 第二次派发：panic 的处理器依旧被隔离，健康处理器继续工作。
		require.NotPanics(t, func() {
			bus.DispatchDirect(&Event{Kind: KindMessage, Type: "message.private", Routes: []string{"message.private"}})
		})
		assert.Equal(t, int64(2), healthy.Load(), "总线在一次 panic 之后应继续可用")
	})
}
