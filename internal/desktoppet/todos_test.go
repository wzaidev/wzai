// 本文件覆盖待办存储的 CRUD、持久化、顺序与到期提醒。
package desktoppet

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// fakeClock 是可控时钟。
type fakeClock struct {
	current time.Time
}

func (c *fakeClock) Now() time.Time { return c.current }

func (c *fakeClock) Advance(d time.Duration) { c.current = c.current.Add(d) }

// newTestStore 创建带假时钟的存储。
func newTestStore(t *testing.T) (*TodoStore, *fakeClock) {
	t.Helper()
	clock := &fakeClock{current: time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)}
	store, err := NewTodoStore(filepath.Join(t.TempDir(), "todos.json"))
	require.NoError(t, err)
	store.SetClock(clock.Now)
	return store, clock
}

// TestTodoStoreCRUD 验证新增/修改/完成/删除。
func TestTodoStoreCRUD(t *testing.T) {
	store, _ := newTestStore(t)

	first, err := store.Add("买牛奶")
	require.NoError(t, err)
	require.Equal(t, "买牛奶", first.Text)
	require.Equal(t, 0, first.Order)
	require.False(t, first.Completed)

	second, err := store.Add("写周报")
	require.NoError(t, err)
	require.Equal(t, 1, second.Order)

	require.Len(t, store.List(), 2)

	updated, err := store.Update(first.ID, "买两盒牛奶")
	require.NoError(t, err)
	require.Equal(t, "买两盒牛奶", updated.Text)
	require.Equal(t, first.CreatedAt, updated.CreatedAt)

	completed, err := store.Complete(second.ID)
	require.NoError(t, err)
	require.True(t, completed.Completed)
	require.NotNil(t, completed.CompletedAt)

	items := store.List()
	require.True(t, items[1].Completed)

	require.NoError(t, store.Delete(first.ID))
	require.Len(t, store.List(), 1)
	require.Equal(t, 0, store.List()[0].Order, "删除后重新编号")

	// 重复删除报错。
	require.Error(t, store.Delete(first.ID))
	// 不存在的 ID 报错。
	_, err = store.Update(first.ID, "x")
	require.Error(t, err)
	_, err = store.Complete(first.ID)
	require.Error(t, err)
}

// TestTodoStoreValidation 验证文本长度限制。
func TestTodoStoreValidation(t *testing.T) {
	store, _ := newTestStore(t)
	_, err := store.Add("   ")
	require.Error(t, err)
	_, err = store.Add(string(make([]rune, 201)))
	require.Error(t, err)
	item, err := store.Add("  正常  ")
	require.NoError(t, err)
	require.Equal(t, "正常", item.Text)
}

// TestTodoStorePersistenceRoundTrip 验证重启后状态恢复。
func TestTodoStorePersistenceRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "todos.json")
	first, err := NewTodoStore(path)
	require.NoError(t, err)
	itemA, err := first.Add("任务 A")
	require.NoError(t, err)
	itemB, err := first.Add("任务 B")
	require.NoError(t, err)
	_, err = first.Complete(itemB.ID)
	require.NoError(t, err)
	require.NoError(t, first.Move(itemA.ID, 1))

	// 重新加载同一文件。
	second, err := NewTodoStore(path)
	require.NoError(t, err)
	items := second.List()
	require.Len(t, items, 2)
	require.Equal(t, "任务 B", items[0].Text)
	require.Equal(t, "任务 A", items[1].Text)
	require.True(t, items[0].Completed)
	require.False(t, items[1].Completed)
	require.Equal(t, itemA.ID, items[1].ID)

	// 损坏的 JSON 报错而不是静默清空。
	require.NoError(t, os.WriteFile(path, []byte("{broken"), 0o644))
	_, err = NewTodoStore(path)
	require.Error(t, err)
}

// TestTodoStoreOrdering 验证 Move 改变顺序。
func TestTodoStoreOrdering(t *testing.T) {
	store, _ := newTestStore(t)
	a, _ := store.Add("A")
	b, _ := store.Add("B")
	c, _ := store.Add("C")

	require.NoError(t, store.Move(c.ID, 0))
	items := store.List()
	require.Equal(t, []string{c.ID, a.ID, b.ID}, []string{items[0].ID, items[1].ID, items[2].ID})
	require.Equal(t, []int{0, 1, 2}, []int{items[0].Order, items[1].Order, items[2].Order})

	require.NoError(t, store.Move(a.ID, 99))
	items = store.List()
	require.Equal(t, []string{c.ID, b.ID, a.ID}, []string{items[0].ID, items[1].ID, items[2].ID})
}

// TestTodoRemindersWithFakeClock 验证到期提醒只触发一次。
func TestTodoRemindersWithFakeClock(t *testing.T) {
	store, clock := newTestStore(t)
	due := clock.current.Add(30 * time.Minute)
	item, err := store.AddWithDue("开会", &due)
	require.NoError(t, err)
	require.NotNil(t, item.DueAt)

	// 未到期：无提醒。
	fired := store.CheckReminders(clock.current)
	require.Empty(t, fired)

	// 到期后：触发一次提醒。
	clock.Advance(31 * time.Minute)
	fired = store.CheckReminders(clock.current)
	require.Len(t, fired, 1)
	require.Equal(t, item.ID, fired[0].ID)
	select {
	case got := <-store.Reminders():
		require.Equal(t, item.ID, got.ID)
	default:
		t.Fatal("提醒通道应收到事件")
	}

	// 再次扫描不会重复提醒。
	fired = store.CheckReminders(clock.current)
	require.Empty(t, fired)

	// 修改到期时间后重新提醒。
	newDue := clock.current.Add(5 * time.Minute)
	_, err = store.UpdateDue(item.ID, &newDue)
	require.NoError(t, err)
	fired = store.CheckReminders(clock.current)
	require.Empty(t, fired, "尚未到期")

	clock.Advance(6 * time.Minute)
	fired = store.CheckReminders(clock.current)
	require.Len(t, fired, 1)
}

// TestTodoReminderLoopStopsOnCancel 验证提醒循环随 ctx 取消退出。
func TestTodoReminderLoopStopsOnCancel(t *testing.T) {
	store, clock := newTestStore(t)
	due := clock.current.Add(time.Minute)
	_, err := store.AddWithDue("稍后提醒", &due)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		store.StartReminderLoop(ctx, 10*time.Millisecond)
		close(done)
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("提醒循环未退出")
	}
}

// TestTodoConcurrentAccess 验证并发读写安全。
func TestTodoConcurrentAccess(t *testing.T) {
	store, _ := newTestStore(t)
	done := make(chan struct{})
	for i := 0; i < 8; i++ {
		go func(n int) {
			defer func() { done <- struct{}{} }()
			for j := 0; j < 20; j++ {
				item, err := store.Add("并发")
				if err != nil {
					t.Errorf("并发新增失败: %v", err)
					return
				}
				_ = store.List()
				_, _ = store.Complete(item.ID)
				_ = store.Delete(item.ID)
			}
		}(i)
	}
	for i := 0; i < 8; i++ {
		<-done
	}
	require.Equal(t, 0, len(store.List()))
}
