package core

import (
	"sync"
)

// Next continues the dispatch chain. Calling it is optional: a middleware
// that returns without calling Next consumes the event (koishi-style).
type Next func()

// Middleware is a pre-dispatch hook. It runs before any route handler and may
// short-circuit by not calling next().
type Middleware func(*Event, Next)

// maxChainDepth guards against runaway middleware recursion.
const maxChainDepth = 64

type middlewareEntry struct {
	fn     Middleware
	source string
	order  int
}

// Use registers a middleware. Ordering is registration order; passing
// prepend=true inserts it at the front (infrastructure before features).
func (b *EventBus) Use(fn Middleware, source string, prepend bool) func() {
	b.mu.Lock()
	b.mwOrder++
	e := &middlewareEntry{fn: fn, source: source, order: b.mwOrder}
	if prepend {
		b.middlewares = append([]*middlewareEntry{e}, b.middlewares...)
	} else {
		b.middlewares = append(b.middlewares, e)
	}
	b.mu.Unlock()
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		for i, x := range b.middlewares {
			if x == e {
				b.middlewares = append(b.middlewares[:i], b.middlewares[i+1:]...)
				return
			}
		}
	}
}

// runMiddlewares executes the chain and then the route handlers unless a
// middleware consumed the event.
func (b *EventBus) runMiddlewares(ev *Event) {
	b.mu.RLock()
	mws := make([]*middlewareEntry, len(b.middlewares))
	copy(mws, b.middlewares)
	b.mu.RUnlock()

	var chain func(i int)
	chain = func(i int) {
		if i >= len(mws) || i >= maxChainDepth {
			b.dispatchHandlers(ev)
			return
		}
		mw := mws[i]
		advanced := false
		panicked := false
		// next 只允许生效一次，避免中间件误调用导致事件被重复派发。
		next := func() {
			if advanced {
				return
			}
			advanced = true
			chain(i + 1)
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					panicked = true
					if b.logger != nil {
						b.logger.Error("middleware panic", "source", mw.source, "err", r)
					}
				}
			}()
			mw.fn(ev, next)
		}()
		// 中间件 panic 时继续走后面的中间件，而不是让整条事件被静默丢弃。
		if panicked && !advanced {
			chain(i + 1)
		}
	}
	chain(0)
}

// MiddlewareStats reports registered middleware count.
func (b *EventBus) MiddlewareStats() []string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make([]string, 0, len(b.middlewares))
	for _, m := range b.middlewares {
		out = append(out, m.source)
	}
	return out
}

// syncOnce is a tiny helper used by adapters that need a one-shot.
type syncOnce = sync.Once
