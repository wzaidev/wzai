package internalchatprofile

// 内部聊天昵称的单元测试（internalchatprofile.go）。
//
// 重点是一条**死锁回归测试**：GetUserName 在「文件不存在 + 给了初始昵称」时
// 曾经调用 SetUserName，而 GetUserName 自己已经持有那把不可重入的互斥锁 ——
// 进程会永久挂起。这里用超时保护把它钉住。

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// useTempProfile 把昵称文件指向临时目录。
func useTempProfile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "internal_chat_profile.json")
	setProfilePathForTest(p)
	return p
}

// TestGetUserNameCreatesProfileFromInitialName 验证首次读取会用初始昵称建档。
//
// 这是死锁回归点：旧实现在这里调用 SetUserName，而 SetUserName 会再拿一次
// 已经持有的锁 → 永久挂起。超时保护让失败立刻暴露。
func TestGetUserNameCreatesProfileFromInitialName(t *testing.T) {
	p := useTempProfile(t)

	type result struct {
		name string
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		name, err := GetUserName("初始昵称")
		ch <- result{name, err}
	}()

	select {
	case r := <-ch:
		require.NoError(t, r.err)
		assert.Equal(t, "初始昵称", r.name)
	case <-time.After(3 * time.Second):
		t.Fatal("GetUserName 卡住了（疑似在已持有的锁上二次加锁导致死锁）")
	}

	// 文件确实被建出来了。
	data, err := os.ReadFile(p)
	require.NoError(t, err)
	assert.Contains(t, string(data), "初始昵称")
}

// TestGetUserNameDefault 验证没有文件也没有初始昵称时返回默认昵称。
func TestGetUserNameDefault(t *testing.T) {
	useTempProfile(t)
	name, err := GetUserName("")
	require.NoError(t, err)
	assert.Equal(t, DefaultUserName, name)
}

// TestSetUserNameRoundTrip 验证设置后能读回。
func TestSetUserNameRoundTrip(t *testing.T) {
	useTempProfile(t)
	saved, err := SetUserName("小明")
	require.NoError(t, err)
	assert.Equal(t, "小明", saved)

	name, err := GetUserName("")
	require.NoError(t, err)
	assert.Equal(t, "小明", name)
}

// TestSetUserNameValidation 验证昵称校验。
func TestSetUserNameValidation(t *testing.T) {
	useTempProfile(t)
	_, err := SetUserName("")
	assert.Error(t, err, "空昵称应被拒绝")
	_, err = SetUserName("   ")
	assert.Error(t, err, "纯空白昵称应被拒绝")
	long := make([]rune, 65)
	for i := range long {
		long[i] = '名'
	}
	_, err = SetUserName(string(long))
	assert.Error(t, err, "超过 64 字的昵称应被拒绝")
}

// TestSetUserNameTrimsWhitespace 验证首尾空白被去掉。
func TestSetUserNameTrimsWhitespace(t *testing.T) {
	useTempProfile(t)
	saved, err := SetUserName("  小明 \n")
	require.NoError(t, err)
	assert.Equal(t, "小明", saved)
}

// TestSetUserNameTrimsUnicodeWhitespace 验证全角空格也被去掉。
func TestSetUserNameTrimsUnicodeWhitespace(t *testing.T) {
	useTempProfile(t)
	// U+3000 是表意空格，普通的 ASCII 空白判断处理不了它。
	saved, err := SetUserName("　小明　")
	require.NoError(t, err)
	assert.Equal(t, "小明", saved)
}
