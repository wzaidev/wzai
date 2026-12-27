package replydedup

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/db"
)

// newTestStore 建立隔离数据库上的持久化去重存储。
func newTestStore(t *testing.T, limit int) *Store {
	t.Helper()
	gdb, err := db.OpenAt(filepath.Join(t.TempDir(), "reply-dedup.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return NewWithLimit(gdb, limit)
}

// TestReserveIsAtomicAndReleaseRestoresKey 验证原子占位、重复拒绝与 definite 释放。
func TestReserveIsAtomicAndReleaseRestoresKey(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t, 8)

	reserved, err := store.Reserve(ctx, "s1", "s1\x00m1")
	require.NoError(t, err)
	require.True(t, reserved, "第一次占位应成功")

	reserved, err = store.Reserve(ctx, "s1", "s1\x00m1")
	require.NoError(t, err)
	require.False(t, reserved, "同一键第二次占位必须被拒")

	count, err := store.Count(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(1), count)

	// definite 失败后必须删除占位，恢复“可安全重发”。
	require.NoError(t, store.Release(ctx, "s1", "s1\x00m1"))
	reserved, err = store.Reserve(ctx, "s1", "s1\x00m1")
	require.NoError(t, err)
	require.True(t, reserved)
}

// TestStoreIsBoundedAndPrunesOldestKeys 验证长期运行不会无界增长。
func TestStoreIsBoundedAndPrunesOldestKeys(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t, 4)
	for i := 0; i < 6; i++ {
		key := "s" + string(rune('a'+i)) + "\x00m"
		reserved, err := store.Reserve(ctx, "s"+string(rune('a'+i)), key)
		require.NoError(t, err)
		require.True(t, reserved)
		// 淘汰按 id 破平；手动推进 created_at，保证旧键最先被删。
		if err := store.gdb.Exec("UPDATE reply_dedup_keys SET created_at = ? WHERE dedup_key = ?",
			time.Now().UTC().Add(time.Duration(i)*time.Minute), key).Error; err != nil {
			require.NoError(t, err)
		}
	}

	count, err := store.Count(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(4), count, "必须执行硬上限淘汰")

	// 最老 a/b 两条应被淘汰；最新 e/f 保留。
	reserved, err := store.Reserve(ctx, "sa", "sa\x00m")
	require.NoError(t, err)
	assert.True(t, reserved, "被淘汰的最老键可再次占位")
	reserved, err = store.Reserve(ctx, "se", "se\x00m")
	require.NoError(t, err)
	assert.False(t, reserved, "仍在上限内的最新键不得重复占位")
}

// TestForgetSessionAndReset 验证会话清空与全量清空。
func TestForgetSessionAndReset(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t, 8)
	for i := 0; i < 3; i++ {
		sessionID := "s1"
		if i == 2 {
			sessionID = "s2"
		}
		key := sessionID + "\x00m" + string(rune('1'+i))
		reserved, err := store.Reserve(ctx, sessionID, key)
		require.NoError(t, err)
		require.True(t, reserved)
	}

	require.NoError(t, store.ForgetSession(ctx, "s1"))
	count, err := store.Count(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(1), count)

	require.NoError(t, store.Reset(ctx))
	count, err = store.Count(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(0), count)
}

// TestEmptyKeyDoesNotReserve 验证无键时遵循“宁可多回，不可漏回”。
func TestEmptyKeyDoesNotReserve(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t, 8)
	reserved, err := store.Reserve(ctx, "s1", "")
	require.NoError(t, err)
	assert.True(t, reserved)
	count, err := store.Count(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(0), count)
}

// TestNilStoreFailsClosed 验证装配缺失时数据库错误不会被吞掉。
func TestNilStoreFailsClosed(t *testing.T) {
	ctx := context.Background()
	var store *Store
	_, err := store.Reserve(ctx, "s1", "s1\x00m1")
	require.ErrorContains(t, err, "未初始化")
	require.ErrorContains(t, store.Release(ctx, "s1", "s1\x00m1"), "未初始化")
}
