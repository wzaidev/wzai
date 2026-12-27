// 入站去重器与出站回执跟踪器的单元测试（使用可注入时钟保证确定性）。
package platformio

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestMessageDeduplicatorTTL 验证 TTL 窗口内重复键被拦截、过期后可再次通过。
func TestMessageDeduplicatorTTL(t *testing.T) {
	deduper, err := NewMessageDeduplicator(time.Minute, 10)
	require.NoError(t, err)

	// 注入可控时钟，避免测试依赖真实等待。
	current := time.Unix(1_700_000_000, 0)
	deduper.now = func() time.Time { return current }

	require.True(t, deduper.MarkSeen("scope:m-1"))
	require.False(t, deduper.MarkSeen("scope:m-1"))
	require.True(t, deduper.Seen("scope:m-1"))
	require.Equal(t, 1, deduper.Len())

	// 推进到 TTL 边界之后，旧键过期，可再次标记为新消息。
	current = current.Add(time.Minute + time.Second)
	require.False(t, deduper.Seen("scope:m-1"))
	require.Equal(t, 0, deduper.Len())
	require.True(t, deduper.MarkSeen("scope:m-1"))

	// Clear 清空全部缓存。
	deduper.Clear()
	require.Equal(t, 0, deduper.Len())
	require.False(t, deduper.Seen("scope:m-1"))

	// 非法参数报错。
	_, err = NewMessageDeduplicator(0, 1)
	require.Error(t, err)
	_, err = NewMessageDeduplicator(time.Second, 0)
	require.Error(t, err)
}

// TestMessageDeduplicatorCapacityEviction 验证达到容量上限时优先淘汰最早过期的键。
func TestMessageDeduplicatorCapacityEviction(t *testing.T) {
	deduper, err := NewMessageDeduplicator(time.Minute, 2)
	require.NoError(t, err)
	current := time.Unix(1_700_000_000, 0)
	deduper.now = func() time.Time { return current }

	require.True(t, deduper.MarkSeen("a"))
	require.True(t, deduper.MarkSeen("b"))
	require.Equal(t, 2, deduper.Len())

	// 插入第三条时淘汰最早过期的 "a"（同 TTL 下按堆中顺序最早）。
	require.True(t, deduper.MarkSeen("c"))
	require.Equal(t, 2, deduper.Len())
	require.False(t, deduper.Seen("a"))
	require.True(t, deduper.Seen("b"))
	require.True(t, deduper.Seen("c"))

	// 重复标记不会刷新过期时间：仍在 TTL 内返回 false。
	current = current.Add(30 * time.Second)
	require.False(t, deduper.MarkSeen("b"))
	require.True(t, deduper.Seen("b"))
}

// TestOutboundTrackerLifecycle 验证 pending 记录的开始/结束与回执索引。
func TestOutboundTrackerLifecycle(t *testing.T) {
	tracker, err := NewOutboundTracker(time.Minute)
	require.NoError(t, err)
	current := time.Unix(1_700_000_000, 0)
	tracker.now = func() time.Time { return current }

	routeKey := MustRouteKey("qq", "bot-1", "")
	record, err := tracker.BeginTracking("int-1", routeKey, "drv-1", map[string]any{"trace": "t-1"})
	require.NoError(t, err)
	require.Equal(t, "int-1", record.InternalMessageID)
	require.Equal(t, routeKey, record.RouteKey)
	require.Equal(t, current.Add(time.Minute), record.ExpiresAt)
	require.Equal(t, 1, tracker.PendingCount())

	// 同一 (internal_message_id, driver_id) 不允许重复跟踪。
	_, err = tracker.BeginTracking("int-1", routeKey, "drv-1", nil)
	require.Error(t, err)

	require.NotNil(t, tracker.GetPending("int-1", "drv-1"))
	require.NotNil(t, tracker.GetPending("int-1", "")) // 只有一条匹配时可省略 driverID

	// 结束跟踪并写入外部消息 ID 索引。
	pending := tracker.FinishTracking(DeliveryReceipt{
		InternalMessageID: "int-1",
		DriverID:          "drv-1",
		ExternalMessageID: "ext-1",
		Status:            DeliverySent,
	})
	require.NotNil(t, pending)
	require.Equal(t, 0, tracker.PendingCount())
	require.Nil(t, tracker.GetPending("int-1", "drv-1"))

	receipt, ok := tracker.GetReceiptByExternalID("ext-1")
	require.True(t, ok)
	require.Equal(t, DeliverySent, receipt.Status)
	require.Equal(t, "drv-1", receipt.DriverID)

	// 未命中索引时返回 false。
	_, ok = tracker.GetReceiptByExternalID("ext-missing")
	require.False(t, ok)

	// 没有 pending 记录时 FinishTracking 返回 nil，但仍会保存回执。
	require.Nil(t, tracker.FinishTracking(DeliveryReceipt{
		InternalMessageID: "int-x",
		ExternalMessageID: "ext-2",
		Status:            DeliveryFailed,
	}))
	receipt, ok = tracker.GetReceiptByExternalID("ext-2")
	require.True(t, ok)
	require.Equal(t, DeliveryFailed, receipt.Status)
}

// TestOutboundTrackerExpiry 验证 pending 与回执索引都会按 TTL 过期。
func TestOutboundTrackerExpiry(t *testing.T) {
	tracker, err := NewOutboundTracker(time.Minute)
	require.NoError(t, err)
	current := time.Unix(1_700_000_000, 0)
	tracker.now = func() time.Time { return current }

	routeKey := MustRouteKey("qq", "bot-1", "")
	_, err = tracker.BeginTracking("int-1", routeKey, "drv-1", nil)
	require.NoError(t, err)
	tracker.FinishTracking(DeliveryReceipt{
		InternalMessageID: "int-1",
		DriverID:          "drv-1",
		ExternalMessageID: "ext-1",
		Status:            DeliverySent,
	})
	_, err = tracker.BeginTracking("int-2", routeKey, "drv-1", nil)
	require.NoError(t, err)
	require.Equal(t, 1, tracker.PendingCount())

	// 超过 TTL 后 pending 与回执索引都被清理。
	current = current.Add(time.Minute + time.Second)
	require.Equal(t, 0, tracker.PendingCount())
	require.Nil(t, tracker.GetPending("int-2", "drv-1"))
	_, ok := tracker.GetReceiptByExternalID("ext-1")
	require.False(t, ok)

	// Clear 同时清空两类记录。
	_, err = tracker.BeginTracking("int-3", routeKey, "drv-1", nil)
	require.NoError(t, err)
	tracker.Clear()
	require.Equal(t, 0, tracker.PendingCount())

	// 非法 TTL 报错。
	_, err = NewOutboundTracker(0)
	require.Error(t, err)
}
