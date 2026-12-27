package core

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCapabilityRegistryLookupIsDeterministic 覆盖能力查找（Has/Invoke）的确定性：
// 精确目标优先、适配器级兜底、跨适配器不可见、未知能力返回未找到，
// 以及同名重复注册的实际语义。
func TestCapabilityRegistryLookupIsDeterministic(t *testing.T) {
	newRegistry := func() *CapabilityRegistry {
		r := NewCapabilityRegistry()
		// 精确到 bot 的能力。
		r.Register(DefineCapability("message.send", 1), CapabilityTarget{Adapter: "adapter-a", BotID: "bot-1"},
			func(any) (any, error) { return "bot-1", nil })
		// 适配器级（不限 bot）的能力。
		r.Register(DefineCapability("message.send", 1), CapabilityTarget{Adapter: "adapter-a"},
			func(any) (any, error) { return "adapter-a", nil })
		return r
	}

	cases := []struct {
		name      string
		capName   string
		target    CapabilityTarget
		wantFound bool
		wantValue string
	}{
		{
			name:      "命中精确到 bot 的能力",
			capName:   "message.send",
			target:    CapabilityTarget{Adapter: "adapter-a", BotID: "bot-1"},
			wantFound: true,
			wantValue: "bot-1",
		},
		{
			name:      "回退到适配器级能力",
			capName:   "message.send",
			target:    CapabilityTarget{Adapter: "adapter-a", BotID: "bot-2"},
			wantFound: true,
			wantValue: "adapter-a",
		},
		{
			name:      "其它适配器的能力不可见",
			capName:   "message.send",
			target:    CapabilityTarget{Adapter: "adapter-b", BotID: "bot-1"},
			wantFound: false,
		},
		{
			name:      "未知能力名返回未找到",
			capName:   "unknown.cap",
			target:    CapabilityTarget{Adapter: "adapter-a", BotID: "bot-1"},
			wantFound: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRegistry()
			target := tc.target
			assert.Equal(t, tc.wantFound, r.Has(target, tc.capName), "Has 的结果不符")

			out, err := r.Invoke(target, DefineCapability(tc.capName, 1), nil)
			if !tc.wantFound {
				require.Error(t, err, "未知能力应返回错误")
				assert.Nil(t, out)
				assert.Contains(t, err.Error(), tc.capName, "错误信息应包含能力名")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantValue, out, "查找到的能力不符")
		})
	}

	t.Run("重复注册同一个名字", func(t *testing.T) {
		r := NewCapabilityRegistry()
		cap := DefineCapability("dup.cap", 1)
		target := CapabilityTarget{Adapter: "adapter-a", BotID: "bot-1"}

		unregFirst := r.Register(cap, target, func(any) (any, error) { return "first", nil })
		unregSecond := r.Register(cap, target, func(any) (any, error) { return "second", nil })

		// 代码的实际语义：同名同目标重复注册是“替换”，后注册者生效。
		out, err := r.Invoke(target, cap, nil)
		require.NoError(t, err)
		assert.Equal(t, "second", out, "重复注册应以后注册者为准")

		// 旧的注销函数按注册 id 精确删除，不会误删新处理器。
		unregFirst()
		out, err = r.Invoke(target, cap, nil)
		require.NoError(t, err)
		assert.Equal(t, "second", out, "注销旧注册不应删除新处理器")

		// 注销新的之后能力彻底消失。
		unregSecond()
		assert.False(t, r.Has(target, cap.Name), "注销后能力应消失")
		_, err = r.Invoke(target, cap, nil)
		require.Error(t, err, "注销后调用应返回未找到")

		// 版本号不参与索引：同名同目标再次注册仍然是替换。
		unregThird := r.Register(DefineCapability("dup.cap", 2), target, func(any) (any, error) { return "v2", nil })
		out, err = r.Invoke(target, cap, nil)
		require.NoError(t, err)
		assert.Equal(t, "v2", out, "版本号不参与索引，后注册者覆盖前者")
		unregThird()
		assert.False(t, r.Has(target, cap.Name))
	})
}

// TestCapabilityRegistryConcurrentAccessIsSafe 覆盖能力注册表的并发安全：
// 并发注册/查询在 -race 下必须干净，且并发注册的能力不能丢失。
func TestCapabilityRegistryConcurrentAccessIsSafe(t *testing.T) {
	r := NewCapabilityRegistry()
	const workers = 16
	const perWorker = 32

	// 先注册一个稳定能力，供并发读使用。
	stable := DefineCapability("stable.cap", 1)
	stableTarget := CapabilityTarget{Adapter: "adapter-a", BotID: "bot-1"}
	r.Register(stable, stableTarget, func(any) (any, error) { return "stable", nil })

	var (
		wg       sync.WaitGroup
		failures atomic.Int64
	)

	// 并发注册：每个 worker 注册一批互不相同的能力。
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				name := fmt.Sprintf("cap.%d.%d", w, i)
				target := CapabilityTarget{Adapter: "adapter-a", BotID: fmt.Sprintf("bot-%d", w)}
				r.Register(DefineCapability(name, 1), target, func(any) (any, error) { return name, nil })
			}
		}(w)
	}

	// 并发读：查稳定能力、查不存在的能力。
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				out, err := r.Invoke(stableTarget, stable, nil)
				if err != nil || out != "stable" {
					failures.Add(1)
				}
				if !r.Has(stableTarget, stable.Name) {
					failures.Add(1)
				}
				if r.Has(stableTarget, "missing.cap") {
					failures.Add(1)
				}
			}
		}()
	}
	wg.Wait()

	assert.Equal(t, int64(0), failures.Load(), "并发读写不应出现错误")

	// 所有并发注册的能力都必须可见，不能出现丢失注册。
	for w := 0; w < workers; w++ {
		for i := 0; i < perWorker; i++ {
			name := fmt.Sprintf("cap.%d.%d", w, i)
			target := CapabilityTarget{Adapter: "adapter-a", BotID: fmt.Sprintf("bot-%d", w)}
			require.True(t, r.Has(target, name), "并发注册的能力 %s 丢失了", name)
			out, err := r.Invoke(target, DefineCapability(name, 1), nil)
			require.NoError(t, err)
			require.Equal(t, name, out)
		}
	}

	t.Run("同一个 key 并发注册", func(t *testing.T) {
		shared := DefineCapability("shared.cap", 1)
		sharedTarget := CapabilityTarget{Adapter: "adapter-b", BotID: "bot-1"}

		var (
			mu     sync.Mutex
			unregs []func()
		)
		var wg2 sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg2.Add(1)
			go func(w int) {
				defer wg2.Done()
				u := r.Register(shared, sharedTarget, func(any) (any, error) { return w, nil })
				mu.Lock()
				unregs = append(unregs, u)
				mu.Unlock()
			}(w)
		}
		wg2.Wait()

		require.True(t, r.Has(sharedTarget, shared.Name), "并发注册后能力应存在")
		out, err := r.Invoke(sharedTarget, shared, nil)
		require.NoError(t, err)
		require.NotNil(t, out, "并发注册后调用应命中某个处理器")

		// 每个注销函数只删除自己那次注册，全部执行完后能力消失。
		for _, u := range unregs {
			u()
		}
		assert.False(t, r.Has(sharedTarget, shared.Name), "全部注销后能力应消失")
	})
}
