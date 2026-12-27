package db

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestOpenAndMigrate 验证数据库可创建、迁移并读写各类模型。
func TestOpenAndMigrate(t *testing.T) {
	dir := t.TempDir()
	gdb, err := OpenAt(filepath.Join(dir, "test.db"))
	require.NoError(t, err)
	require.NotNil(t, gdb)
	t.Cleanup(func() { _ = Close() })

	require.True(t, gdb.Migrator().HasTable(&Message{}))
	require.True(t, gdb.Migrator().HasTable(&ChatSession{}))
	require.True(t, gdb.Migrator().HasTable(&FileAsset{}))

	nick := "测试用户"
	group := "g1"
	name := "测试群"
	msg := Message{
		MessageID: "m1", Timestamp: time.Now(), Platform: "qq",
		UserID: "u1", UserNickname: nick, GroupID: &group, GroupName: &name,
		SessionID: "s1", RawContent: []byte{1, 2, 3},
	}
	require.NoError(t, gdb.Create(&msg).Error)
	require.NotZero(t, msg.ID)

	var got Message
	require.NoError(t, gdb.Where("message_id = ?", "m1").First(&got).Error)
	require.Equal(t, "u1", got.UserID)
	require.Equal(t, "s1", got.SessionID)

	session := ChatSession{SessionID: "s1", Platform: "qq", CreatedTimestamp: time.Now()}
	require.NoError(t, gdb.Create(&session).Error)
	var sess ChatSession
	require.NoError(t, gdb.Where("session_id = ?", "s1").First(&sess).Error)
	require.Equal(t, "qq", sess.Platform)
}

// TestPath 验证默认数据库路径位于实例 data 目录。
func TestPath(t *testing.T) {
	require.NoError(t, Close())
	require.Equal(t, DBFileName, filepath.Base(Path()))
	_, err := os.Stat(filepath.Dir(Path()))
	require.NoError(t, err)
}

// TestOpenAtSamePathReturnsSameInstance 验证同一个路径重复打开返回同一个实例。
func TestOpenAtSamePathReturnsSameInstance(t *testing.T) {
	p := filepath.Join(t.TempDir(), "same.db")
	first, err := OpenAt(p)
	require.NoError(t, err)
	t.Cleanup(func() { _ = Close() })

	second, err := OpenAt(p)
	require.NoError(t, err)
	require.Same(t, first, second, "同一路径应返回同一个实例")
}

// TestOpenAtDifferentPathIsRejected 验证换一个路径会被明确拒绝。
//
// 以前这里是静默的：已经有库打开时，OpenAt 直接返回那一个实例、
// **忽略新传入的路径** —— 某个测试忘了关库，后面所有测试都会拿到
// 同一个「上一个」数据库，断言的是别的测试的数据，却看不出任何异常。
func TestOpenAtDifferentPathIsRejected(t *testing.T) {
	dir := t.TempDir()
	_, err := OpenAt(filepath.Join(dir, "a.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = Close() })

	_, err = OpenAt(filepath.Join(dir, "b.db"))
	require.Error(t, err, "换一个路径必须报错，而不是静默复用上一个库")
	require.Contains(t, err.Error(), "b.db")
}

// TestCloseAllowsOpeningAnotherPath 验证关闭之后可以打开别的路径。
func TestCloseAllowsOpeningAnotherPath(t *testing.T) {
	dir := t.TempDir()
	_, err := OpenAt(filepath.Join(dir, "a.db"))
	require.NoError(t, err)
	require.NoError(t, Close())

	_, err = OpenAt(filepath.Join(dir, "b.db"))
	require.NoError(t, err, "关闭之后应当可以打开另一个库")
	require.NoError(t, Close())
}

// TestCloseIsIdempotent 验证重复关闭不报错。
func TestCloseIsIdempotent(t *testing.T) {
	_, err := OpenAt(filepath.Join(t.TempDir(), "a.db"))
	require.NoError(t, err)
	require.NoError(t, Close())
	require.NoError(t, Close(), "重复关闭应当无副作用")
}
