package core

import (
	"errors"
	"log/slog"
	"sort"
	"strings"
	"sync"
)

var ErrNoBot = errors.New("wzai: no bot available for event")

type Handler func(*Event)

type handlerEntry struct {
	route    string
	handler  Handler
	source   string
	priority int
	order    int
}

// EventBus dispatches events to handlers registered on routes.
// Routes support exact match, "*" and "foo.*" prefix wildcards.
//
// 派发顺序：优先级升序 → 路由具体度（精确路由优先、越具体越靠前）→ 注册顺序。
// 事件路由按“由具体到宽泛”排列（见 BuildRoutes），事件 Type 排在最前，
// 所以更具体的路由上的处理器先执行；具体度相同的处理器属于同一组，
// 组与组之间顺序执行，组内并发执行。
type EventBus struct {
	mu          sync.RWMutex
	handlers    map[string][]*handlerEntry
	middlewares []*middlewareEntry
	counter     int
	mwOrder     int
	logger      *slog.Logger
}

func NewEventBus(logger *slog.Logger) *EventBus {
	return &EventBus{handlers: make(map[string][]*handlerEntry), logger: logger}
}

// Stats returns per-route handler counts.
func (b *EventBus) Stats() map[string]any {
	b.mu.RLock()
	defer b.mu.RUnlock()
	routes := map[string]int{}
	total := 0
	for route, list := range b.handlers {
		routes[route] = len(list)
		total += len(list)
	}
	return map[string]any{
		"routeCount":   len(routes),
		"handlerCount": total,
		"routes":       routes,
	}
}
func (b *EventBus) Register(route string, h Handler, source string, priority int) func() {
	if h == nil {
		// 空处理器会在派发时触发 panic，直接忽略并返回一个空注销函数。
		return func() {}
	}
	b.mu.Lock()
	b.counter++
	e := &handlerEntry{route: route, handler: h, source: source, priority: priority, order: b.counter}
	list := append(b.handlers[route], e)
	// stable sort by priority, then registration order
	for i := 1; i < len(list); i++ {
		for j := i; j > 0 && lessEntry(list[j], list[j-1]); j-- {
			list[j], list[j-1] = list[j-1], list[j]
		}
	}
	b.handlers[route] = list
	b.mu.Unlock()
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		l := b.handlers[route]
		for i, x := range l {
			if x == e {
				rest := append(l[:i], l[i+1:]...)
				if len(rest) == 0 {
					// 注销最后一个处理器时删除路由键，避免空路由残留。
					delete(b.handlers, route)
				} else {
					b.handlers[route] = rest
				}
				return
			}
		}
	}
}

func lessEntry(a, b *handlerEntry) bool {
	if a.priority != b.priority {
		return a.priority < b.priority
	}
	return a.order < b.order
}

// Dispatch runs the middleware chain, then fires the event at its Type and
// each of its Routes. Errors in handlers are recovered and logged; dispatch
// never aborts.
func (b *EventBus) Dispatch(ev *Event) {
	if ev == nil {
		return
	}
	b.runMiddlewares(ev)
}

// DispatchDirect skips middlewares and fans the event out to route handlers.
// Useful for internal control events (bot:connected, runtime:ready).
func (b *EventBus) DispatchDirect(ev *Event) {
	if ev == nil {
		return
	}
	b.dispatchHandlers(ev)
}

// dispatchHandlers matches routes and runs handlers in priority groups.
//
// 派发顺序：优先级升序 → 路由具体度降序（见 routeRank）→ 命中层级 → 注册顺序。
// 具体度阶梯：段数更多的精确路由 > 通配路由 > 段数更少的前缀路由 > "*"。
// 例如 "message.group"(4) > "message.*"(3) > "message"(2) > "*"(1)。
// 同一优先级、同一具体度的处理器属于同一组，组与组之间顺序执行，组内并发执行。
// 整个顺序只依赖 (优先级, 路由, 注册顺序)，与 map 遍历顺序无关，因此可复现。
func (b *EventBus) dispatchHandlers(ev *Event) {
	routes := append([]string{ev.Type}, ev.Routes...)
	seen := map[*handlerEntry]bool{}
	var matched []handlerMatch
	b.mu.RLock()
	for index, r := range routes {
		for route, list := range b.handlers {
			if !routeMatches(route, r) {
				continue
			}
			for _, e := range list {
				if seen[e] {
					continue
				}
				seen[e] = true
				matched = append(matched, handlerMatch{entry: e, rank: routeRank(route), index: index})
			}
		}
	}
	b.mu.RUnlock()

	// 命中项来自多个路由，路由之间没有全局顺序；
	// 这里统一按 (优先级, 具体度, 命中层级, 注册顺序) 排序，
	// 保证派发顺序稳定可复现。
	sort.SliceStable(matched, func(i, j int) bool {
		a, c := matched[i], matched[j]
		if a.entry.priority != c.entry.priority {
			return a.entry.priority < c.entry.priority
		}
		if a.rank != c.rank {
			return a.rank > c.rank
		}
		if a.index != c.index {
			return a.index < c.index
		}
		if len(a.entry.route) != len(c.entry.route) {
			return len(a.entry.route) > len(c.entry.route)
		}
		return a.entry.order < c.entry.order
	})

	// 按优先级与具体度分组：组间顺序执行，组内并发执行。
	for len(matched) > 0 {
		first := matched[0]
		i := 0
		for i < len(matched) &&
			matched[i].entry.priority == first.entry.priority &&
			matched[i].rank == first.rank &&
			matched[i].index == first.index {
			i++
		}
		group := matched[:i]
		matched = matched[i:]
		var wg sync.WaitGroup
		for _, m := range group {
			wg.Add(1)
			go func(e *handlerEntry) {
				defer wg.Done()
				defer func() {
					if r := recover(); r != nil && b.logger != nil {
						b.logger.Error("handler panic", "route", e.route, "source", e.source, "err", r)
					}
				}()
				e.handler(ev)
			}(m.entry)
		}
		wg.Wait()
		if ev.Stopped {
			break
		}
	}
}

// handlerMatch 记录一次命中的处理器及其路由具体度。
type handlerMatch struct {
	entry *handlerEntry
	// rank 是注册路由的具体度（越大越具体）。
	rank int
	// index 是命中的事件路由下标，越小表示命中的层级越具体。
	index int
}

// routeRank 计算注册路由的具体度（数值越大越具体）：
// 精确路由按段数计（2*段数），通配路由取前缀段数*2+1，
// 因此 "message.*" 比 "message" 具体、比 "message.group" 宽泛，
// 而 "*" 是最宽泛的兜底路由。
func routeRank(route string) int {
	switch {
	case route == "":
		return 0
	case route == "*":
		return 1
	case strings.HasSuffix(route, ".*"):
		return countRouteSegments(strings.TrimSuffix(route, ".*"))*2 + 1
	default:
		return countRouteSegments(route) * 2
	}
}

// countRouteSegments 统计路由的段数（'.' 与 ':' 都算分隔符，
// 这样 "adapter:message.group" 比 "message.group" 多一段、更具体）。
func countRouteSegments(route string) int {
	if route == "" {
		return 0
	}
	n := 1
	for _, r := range route {
		if r == '.' || r == ':' {
			n++
		}
	}
	return n
}

// routeMatches 判断注册路由是否命中事件路由。
// 匹配必须是精确的：不做前缀/子串匹配，只有通配路由（"*" 与 "foo.*"）例外。
// 空路由不是兜底路由：注册在空路由上的处理器不会收到任何事件，
// 事件路由为空时也不会命中任何非空路由。
func routeMatches(route, target string) bool {
	if route == "" || target == "" {
		return false
	}
	if route == target || route == "*" {
		return true
	}
	if strings.HasSuffix(route, ".*") {
		prefix := strings.TrimSuffix(route, ".*")
		// "message.*" matches both "message" and "message.group".
		return target == prefix || strings.HasPrefix(target, prefix+".")
	}
	return false
}
