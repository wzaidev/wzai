package app

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/db"
)

// newTriggerService 建立临时库上的触发器服务。
func newTriggerService(t *testing.T) *TriggerService {
	t.Helper()
	gdb, err := db.OpenAt(filepath.Join(t.TempDir(), "trig.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return NewTriggerService(gdb)
}

// TestTriggerAddOnce 验证 once 触发器创建与解析。
func TestTriggerAddOnce(t *testing.T) {
	s := newTriggerService(t)
	ctx := context.Background()

	runAt := time.Now().Add(time.Hour)
	id, err := s.Add(ctx, "once", "拉仓库", "sess1", "git pull 并总结新提交", &runAt, 0, "")
	require.NoError(t, err)
	require.Greater(t, id, uint(0))

	records, err := s.ListRecords(ctx, "sess1")
	require.NoError(t, err)
	require.Len(t, records, 1)
	assert.Equal(t, "拉仓库", records[0].Name)
	require.NotNil(t, records[0].RunAt)
	assert.True(t, records[0].NextRunAt == nil, "once 用 run_at 不用 next_run_at")
}

// TestTriggerAddIntervalAndDaily 验证 interval/daily 的 next_run_at 计算。
func TestTriggerAddIntervalAndDaily(t *testing.T) {
	s := newTriggerService(t)
	ctx := context.Background()

	_, err := s.Add(ctx, "interval", "巡检", "", "看看有没有新消息", nil, 300, "")
	require.NoError(t, err)
	records, _ := s.ListRecords(ctx, "")
	require.Len(t, records, 1)
	require.NotNil(t, records[0].NextRunAt)
	assert.WithinDuration(t, time.Now().Add(300*time.Second), *records[0].NextRunAt, 5*time.Second)

	_, err = s.Add(ctx, "daily", "早安", "", "说早安", nil, 0, "08:30")
	records, _ = s.ListRecords(ctx, "")
	require.Len(t, records, 2)
	// ListRecords 按 created_at DESC 排序，后插入的排前面；
	// created_at 同秒内可能并列，按 Kind 断言避免顺序抖动。
	kinds := []string{records[0].Kind, records[1].Kind}
	assert.ElementsMatch(t, []string{"interval", "daily"}, kinds)

	// 非法间隔被拒绝。
	_, err = s.Add(ctx, "interval", "太快", "", "x", nil, 10, "")
	require.Error(t, err)
	// 非法时间被拒绝。
	_, err = s.Add(ctx, "daily", "坏时间", "", "x", nil, 0, "25:99")
	require.Error(t, err)
	// once 缺时间被拒绝。
	_, err = s.Add(ctx, "once", "缺时间", "", "x", nil, 0, "")
	require.Error(t, err)
	// 空 instruction 被拒绝。
	_, err = s.Add(ctx, "once", "空指令", "", "  ", nil, 0, "")
	require.Error(t, err)
}

// TestTriggerFiresAndOnceDisables 验证到期触发、回调执行、once 自动停用。
func TestTriggerFiresAndOnceDisables(t *testing.T) {
	s := newTriggerService(t)
	ctx := context.Background()

	var fired int32
	var gotName, gotInstr string
	s.SetFireCallback(func(sessionID, name, instruction string) {
		atomic.AddInt32(&fired, 1)
		gotName = name
		gotInstr = instruction
	})

	// 直接写一条已到期的 once 触发器。
	past := time.Now().Add(-time.Minute)
	rec := db.Trigger{
		Kind: "once", Name: "到期任务", SessionID: "s1",
		Instruction: "执行检查", RunAt: &past, Enabled: true, CreatedAt: time.Now(),
	}
	require.NoError(t, s.gdb.Create(&rec).Error)

	// 手动执行一次扫描。
	require.NoError(t, s.tick(ctx))
	assert.Equal(t, int32(1), atomic.LoadInt32(&fired))
	assert.Equal(t, "到期任务", gotName)
	assert.Equal(t, "执行检查", gotInstr)

	// once 触发后应停用。
	records, _ := s.ListRecords(ctx, "s1")
	assert.Empty(t, records, "once 触发后应停用")
}

// TestTriggerIntervalRepeats 验证 interval 触发后推进 next_run_at 且保持启用。
func TestTriggerIntervalRepeats(t *testing.T) {
	s := newTriggerService(t)
	ctx := context.Background()

	var fired int32
	s.SetFireCallback(func(string, string, string) { atomic.AddInt32(&fired, 1) })

	next := time.Now().Add(-time.Second)
	rec := db.Trigger{
		Kind: "interval", Name: "轮询", SessionID: "s1",
		Instruction: "看看新消息", EverySeconds: 300,
		NextRunAt: &next, Enabled: true, CreatedAt: time.Now(),
	}
	require.NoError(t, s.gdb.Create(&rec).Error)

	require.NoError(t, s.tick(ctx))
	assert.Equal(t, int32(1), atomic.LoadInt32(&fired))

	records, _ := s.ListRecords(ctx, "s1")
	require.Len(t, records, 1, "interval 触发后仍启用")
	require.NotNil(t, records[0].NextRunAt)
	assert.WithinDuration(t, time.Now().Add(300*time.Second), *records[0].NextRunAt, 10*time.Second)
}

// TestNextDailyTime 验证每日时刻推进。
func TestNextDailyTime(t *testing.T) {
	from := time.Date(2026, 11, 4, 9, 0, 0, 0, time.Local)
	next := nextDailyTime("08:30", from)
	// 今天的 08:30 已过，应是明天。
	assert.Equal(t, 5, next.Day())
	assert.Equal(t, 8, next.Hour())
	assert.Equal(t, 30, next.Minute())

	next2 := nextDailyTime("10:00", from)
	// 今天的 10:00 未到，应是今天。
	assert.Equal(t, 4, next2.Day())
	assert.Equal(t, 10, next2.Hour())
}

// TestTriggerRemove 验证停用。
func TestTriggerRemove(t *testing.T) {
	s := newTriggerService(t)
	ctx := context.Background()
	runAt := time.Now().Add(time.Hour)
	id, err := s.Add(ctx, "once", "取消我", "s1", "x", &runAt, 0, "")
	require.NoError(t, err)

	ok, err := s.Remove(ctx, id)
	require.NoError(t, err)
	require.True(t, ok)

	records, _ := s.ListRecords(ctx, "s1")
	assert.Empty(t, records)
}
