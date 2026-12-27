package core

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRouteMatchingIsExactAndOrdered 覆盖路由匹配与派发顺序：
// 匹配必须是精确的（不做前缀/子串匹配），
// 并且最具体的路由先执行（段数更多的精确路由 > 通配路由 > 前缀路由）。
func TestRouteMatchingIsExactAndOrdered(t *testing.T) {
	// 1) 匹配语义：精确匹配 + 通配规则。
	matchCases := []struct {
		name   string
		route  string
		target string
		want   bool
	}{
		{name: "完全相同才命中", route: "message.group", target: "message.group", want: true},
		{name: "不是前缀匹配", route: "message", target: "message.group", want: false},
		{name: "不是子串匹配", route: "message.grou", target: "message.group", want: false},
		{name: "更长的路由不会命中更短的", route: "message.group.poke", target: "message.group", want: false},
		{name: "通配命中自身层级", route: "message.*", target: "message", want: true},
		{name: "通配命中下一层级", route: "message.*", target: "message.group", want: true},
		{name: "通配命中更深层级", route: "message.*", target: "message.group.poke", want: true},
		{name: "通配不命中其它命名空间", route: "message.*", target: "notice.group", want: false},
		{name: "全匹配路由命中一切", route: "*", target: "anything.at.all", want: true},
		{name: "适配器命名空间互相隔离", route: "adapter-a:message.group", target: "adapter-b:message.group", want: false},
	}

	for _, tc := range matchCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, routeMatches(tc.route, tc.target), "路由匹配结果不符")
		})
	}

	// 2) 竞争路由：断言每一对里谁先执行。
	orderCases := []struct {
		name        string
		routeA      string
		routeB      string
		eventType   string
		eventRoutes []string
		wantOrder   []string
	}{
		{
			name:        "段数更多的精确路由胜过通配路由",
			routeA:      "message.group.poke",
			routeB:      "message.*",
			eventType:   "message.group.poke",
			eventRoutes: BuildRoutes("adapter", "message", "group", "poke"),
			wantOrder:   []string{"a", "b"},
		},
		{
			name:        "通配路由胜过前缀路由",
			routeA:      "message",
			routeB:      "message.*",
			eventType:   "message.group",
			eventRoutes: BuildRoutes("adapter", "message", "group"),
			wantOrder:   []string{"b", "a"},
		},
		{
			name:        "适配器命名空间的路由比同名普通路由更具体",
			routeA:      "message.group",
			routeB:      "adapter:message.group",
			eventType:   "message.group",
			eventRoutes: BuildRoutes("adapter", "message", "group"),
			wantOrder:   []string{"b", "a"},
		},
		{
			name:        "全匹配路由是最宽泛的兜底",
			routeA:      "message.group",
			routeB:      "*",
			eventType:   "message.group",
			eventRoutes: BuildRoutes("adapter", "message", "group"),
			wantOrder:   []string{"a", "b"},
		},
		{
			name:        "只命中段数更多的那个",
			routeA:      "message.group.poke",
			routeB:      "message.group",
			eventType:   "message.group",
			eventRoutes: BuildRoutes("adapter", "message", "group"),
			wantOrder:   []string{"b"},
		},
		{
			name:        "子串路由不参与竞争",
			routeA:      "message.grou",
			routeB:      "message.group",
			eventType:   "message.group",
			eventRoutes: BuildRoutes("adapter", "message", "group"),
			wantOrder:   []string{"b"},
		},
	}

	for _, tc := range orderCases {
		t.Run(tc.name, func(t *testing.T) {
			bus := NewEventBus(nil)
			var order []string
			bus.Register(tc.routeA, func(*Event) { order = append(order, "a") }, "test", 100)
			bus.Register(tc.routeB, func(*Event) { order = append(order, "b") }, "test", 100)

			bus.DispatchDirect(&Event{
				Kind:   KindMessage,
				Type:   tc.eventType,
				Routes: tc.eventRoutes,
			})

			require.Equal(t, tc.wantOrder, order, "竞争路由的触发顺序不符")
		})
	}
}

// TestEmptyRouteDoesNotMatchEverything 覆盖空路由：
// 空路由不是兜底路由，事件带非空路由时不会投递给空路由处理器，反之亦然。
func TestEmptyRouteDoesNotMatchEverything(t *testing.T) {
	t.Run("非空路由的事件不会投递给空路由处理器", func(t *testing.T) {
		bus := NewEventBus(nil)
		var emptyHits, normalHits int
		bus.Register("", func(*Event) { emptyHits++ }, "empty", 100)
		bus.Register("message.group", func(*Event) { normalHits++ }, "normal", 100)

		bus.DispatchDirect(&Event{
			Kind:   KindMessage,
			Type:   "message.group",
			Routes: BuildRoutes("adapter", "message", "group"),
		})

		assert.Equal(t, 0, emptyHits, "空路由处理器不应收到非空路由的事件")
		assert.Equal(t, 1, normalHits, "正常路由处理器应收到事件")
	})

	t.Run("空路由的事件不会投递给非空路由处理器", func(t *testing.T) {
		bus := NewEventBus(nil)
		var emptyHits, normalHits int
		bus.Register("", func(*Event) { emptyHits++ }, "empty", 100)
		bus.Register("message.group", func(*Event) { normalHits++ }, "normal", 100)

		bus.DispatchDirect(&Event{
			Kind:   KindMessage,
			Type:   "",
			Routes: nil,
		})

		assert.Equal(t, 0, normalHits, "非空路由处理器不应收到空路由的事件")
		assert.Equal(t, 0, emptyHits, "空路由不是兜底路由，空路由事件不应命中任何处理器")
	})

	t.Run("空路由不参与通配匹配", func(t *testing.T) {
		bus := NewEventBus(nil)
		var wildcardHits int
		bus.Register("message.*", func(*Event) { wildcardHits++ }, "wildcard", 100)

		bus.DispatchDirect(&Event{Kind: KindMessage, Type: "", Routes: nil})
		assert.Equal(t, 0, wildcardHits, "通配路由不应命中空路由")

		bus.DispatchDirect(&Event{Kind: KindMessage, Type: "message.group", Routes: []string{"message.group"}})
		assert.Equal(t, 1, wildcardHits, "通配路由应命中正常路由")
	})
}
