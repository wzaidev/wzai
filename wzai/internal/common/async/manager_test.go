package async

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestFuncTaskTicksAndCancel 覆盖周期执行与取消。
func TestFuncTaskTicksAndCancel(t *testing.T) {
	var count int64
	m := NewManager()
	m.Add(context.Background(), FuncTask{
		TaskName: "tick",
		Every:    20 * time.Millisecond,
		Fn: func(_ context.Context) error {
			atomic.AddInt64(&count, 1)
			return nil
		},
	})

	require.Eventually(t, func() bool {
		return atomic.LoadInt64(&count) >= 3
	}, 2*time.Second, 5*time.Millisecond)

	m.Cancel("tick")
	require.Equal(t, 0, m.Count())

	// 取消后计数应稳定下来。
	time.Sleep(60 * time.Millisecond)
	first := atomic.LoadInt64(&count)
	time.Sleep(60 * time.Millisecond)
	require.Equal(t, first, atomic.LoadInt64(&count))
}

// TestAddReplacesSameName 覆盖同名任务替换。
func TestAddReplacesSameName(t *testing.T) {
	var oldCount, newCount int64
	m := NewManager()

	m.Add(context.Background(), FuncTask{
		TaskName: "same",
		Every:    10 * time.Millisecond,
		Fn: func(_ context.Context) error {
			atomic.AddInt64(&oldCount, 1)
			return nil
		},
	})
	m.Add(context.Background(), FuncTask{
		TaskName: "same",
		Every:    10 * time.Millisecond,
		Fn: func(_ context.Context) error {
			atomic.AddInt64(&newCount, 1)
			return nil
		},
	})

	require.Equal(t, 1, m.Count())
	require.Eventually(t, func() bool {
		return atomic.LoadInt64(&newCount) >= 1
	}, time.Second, 5*time.Millisecond)

	// 旧任务应已停止。
	time.Sleep(50 * time.Millisecond)
	oldNow := atomic.LoadInt64(&oldCount)
	time.Sleep(60 * time.Millisecond)
	require.Equal(t, oldNow, atomic.LoadInt64(&oldCount))

	m.StopAll()
}

// TestStopAllWaits 覆盖 StopAll 取消并等待任务退出。
func TestStopAllWaits(t *testing.T) {
	var started, stopped int32
	m := NewManager()
	m.Add(context.Background(), FuncTask{
		TaskName: "slow",
		Every:    10 * time.Millisecond,
		Fn: func(ctx context.Context) error {
			atomic.StoreInt32(&started, 1)
			<-ctx.Done()
			atomic.StoreInt32(&stopped, 1)
			return nil
		},
	})

	require.Eventually(t, func() bool {
		return atomic.LoadInt32(&started) == 1
	}, time.Second, 5*time.Millisecond)

	m.StopAll()
	require.Equal(t, int32(1), atomic.LoadInt32(&stopped), "StopAll 应等待任务退出")
	require.Equal(t, 0, m.Count())

	// 关闭后 Add 应被忽略。
	m.Add(context.Background(), FuncTask{
		TaskName: "ignored",
		Every:    10 * time.Millisecond,
		Fn:       func(_ context.Context) error { return nil },
	})
	require.Equal(t, 0, m.Count())
}

// TestCount 覆盖任务计数。
func TestCount(t *testing.T) {
	m := NewManager()
	m.Add(context.Background(), FuncTask{
		TaskName: "a",
		Every:    time.Hour,
		Fn:       func(_ context.Context) error { return nil },
	})
	m.Add(context.Background(), FuncTask{
		TaskName: "b",
		Every:    time.Hour,
		Fn:       func(_ context.Context) error { return nil },
	})
	require.Equal(t, 2, m.Count())

	m.Cancel("a")
	require.Equal(t, 1, m.Count())

	m.StopAll()
	require.Equal(t, 0, m.Count())
}
