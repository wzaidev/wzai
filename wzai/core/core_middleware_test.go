package core

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMiddlewareOrderIsDeterministic 覆盖中间件链的执行顺序：
// 按注册顺序执行（prepend=true 的插到最前），不调用 next() 的中间件会截断链。
func TestMiddlewareOrderIsDeterministic(t *testing.T) {
	// 表驱动：注册顺序与 prepend 的组合。
	cases := []struct {
		name string
		// prepend 表示最后注册的中间件使用 prepend=true（插到链首）。
		prepend bool
		want    []string
	}{
		{
			name: "按注册顺序执行",
			want: []string{"first", "second", "third", "handler"},
		},
		{
			name:    "prepend 的中间件插到链首",
			prepend: true,
			want:    []string{"prepended", "first", "second", "third", "handler"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bus := NewEventBus(nil)
			var calls []string

			bus.Use(func(_ *Event, next Next) {
				calls = append(calls, "first")
				next()
			}, "first", false)
			bus.Use(func(_ *Event, next Next) {
				calls = append(calls, "second")
				next()
			}, "second", false)
			bus.Use(func(_ *Event, next Next) {
				calls = append(calls, "third")
				next()
			}, "third", false)
			if tc.prepend {
				bus.Use(func(_ *Event, next Next) {
					calls = append(calls, "prepended")
					next()
				}, "prepended", true)
			}
			bus.Register("message", func(*Event) { calls = append(calls, "handler") }, "test", 100)

			bus.Dispatch(&Event{
				Kind:    KindMessage,
				Type:    "message",
				Routes:  []string{"message"},
				Message: AsMessage("hi"),
			})

			assert.Equal(t, tc.want, calls, "中间件执行顺序不符")
		})
	}

	t.Run("不调用 next 的中间件截断链", func(t *testing.T) {
		bus := NewEventBus(nil)
		var calls []string

		bus.Use(func(_ *Event, next Next) {
			calls = append(calls, "first")
			next()
		}, "first", false)
		// 故意不调用 next：事件到此被消费。
		bus.Use(func(_ *Event, _ Next) {
			calls = append(calls, "stop")
		}, "stop", false)
		bus.Use(func(_ *Event, next Next) {
			calls = append(calls, "third")
			next()
		}, "third", false)
		bus.Register("message", func(*Event) { calls = append(calls, "handler") }, "test", 100)

		bus.Dispatch(&Event{
			Kind:    KindMessage,
			Type:    "message",
			Routes:  []string{"message"},
			Message: AsMessage("hi"),
		})

		assert.Equal(t, []string{"first", "stop"}, calls, "不调用 next 之后不应再执行中间件与处理器")
	})

	t.Run("注销后的中间件不再执行", func(t *testing.T) {
		bus := NewEventBus(nil)
		var calls []string

		bus.Use(func(_ *Event, next Next) {
			calls = append(calls, "first")
			next()
		}, "first", false)
		unreg := bus.Use(func(_ *Event, next Next) {
			calls = append(calls, "second")
			next()
		}, "second", false)
		bus.Register("message", func(*Event) { calls = append(calls, "handler") }, "test", 100)

		unreg()
		bus.Dispatch(&Event{
			Kind:    KindMessage,
			Type:    "message",
			Routes:  []string{"message"},
			Message: AsMessage("hi"),
		})

		assert.Equal(t, []string{"first", "handler"}, calls, "注销掉的中间件不应再执行")
	})
}

// TestMiddlewarePanicIsContainedAndChainContinues 覆盖中间件 panic：
// panic 必须被隔离（不逃逸、不挂死），并且链要继续走到后面的中间件与处理器。
func TestMiddlewarePanicIsContainedAndChainContinues(t *testing.T) {
	t.Run("panic 被隔离且链继续执行", func(t *testing.T) {
		bus := NewEventBus(nil)
		var calls []string

		bus.Use(func(_ *Event, next Next) {
			calls = append(calls, "first")
			next()
		}, "first", false)
		// panic 的中间件：不调用 next，直接抛异常。
		bus.Use(func(_ *Event, _ Next) {
			calls = append(calls, "boom")
			panic("middleware panic")
		}, "boom", false)
		bus.Use(func(_ *Event, next Next) {
			calls = append(calls, "third")
			next()
		}, "third", false)
		bus.Register("message", func(*Event) { calls = append(calls, "handler") }, "test", 100)

		// 派发必须正常返回，且不能有 panic 逃逸、不能挂死。
		result := make(chan any, 1)
		go func() {
			defer func() {
				if r := recover(); r != nil {
					result <- r
					return
				}
				result <- nil
			}()
			bus.Dispatch(&Event{
				Kind:    KindMessage,
				Type:    "message",
				Routes:  []string{"message"},
				Message: AsMessage("hi"),
			})
		}()

		select {
		case r := <-result:
			assert.Nil(t, r, "中间件 panic 不应逃逸出派发流程")
		case <-time.After(5 * time.Second):
			t.Fatal("中间件 panic 后派发挂死了")
		}

		// 代码的实际语义：panic 的中间件被跳过，链继续往后走。
		assert.Equal(t, []string{"first", "boom", "third", "handler"}, calls,
			"中间件 panic 被隔离后，后面的中间件与处理器仍应执行")
	})

	t.Run("先 next 再 panic 不会重复派发", func(t *testing.T) {
		bus := NewEventBus(nil)
		var calls []string

		// 已经推进过链之后才 panic：不能把链再跑一遍。
		bus.Use(func(_ *Event, next Next) {
			calls = append(calls, "first")
			next()
			panic("late panic")
		}, "first", false)
		bus.Use(func(_ *Event, next Next) {
			calls = append(calls, "second")
			next()
		}, "second", false)
		bus.Register("message", func(*Event) { calls = append(calls, "handler") }, "test", 100)

		require.NotPanics(t, func() {
			bus.Dispatch(&Event{
				Kind:    KindMessage,
				Type:    "message",
				Routes:  []string{"message"},
				Message: AsMessage("hi"),
			})
		})

		assert.Equal(t, []string{"first", "second", "handler"}, calls, "链不应被重复执行")
	})

	t.Run("next 被重复调用只推进一次", func(t *testing.T) {
		bus := NewEventBus(nil)
		var calls []string

		bus.Use(func(_ *Event, next Next) {
			calls = append(calls, "first")
			next()
			next()
		}, "first", false)
		bus.Use(func(_ *Event, next Next) {
			calls = append(calls, "second")
			next()
		}, "second", false)
		bus.Register("message", func(*Event) { calls = append(calls, "handler") }, "test", 100)

		bus.Dispatch(&Event{
			Kind:    KindMessage,
			Type:    "message",
			Routes:  []string{"message"},
			Message: AsMessage("hi"),
		})

		assert.Equal(t, []string{"first", "second", "handler"}, calls, "next 重复调用不应导致重复派发")
	})
}
