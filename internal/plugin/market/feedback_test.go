// Package market 本地反馈存储的单元测试。
package market

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestFeedbackStoreValidationAndPersistence 验证评分 / 评论校验、匿名处理与持久化。
func TestFeedbackStoreValidationAndPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "feedback.json")
	store, err := NewFeedbackStore(path)
	require.NoError(t, err)

	rating := 5
	first, err := store.Add(FeedbackInput{
		PluginID: "tester.demo",
		UserID:   "user-1",
		Username: "  Alice  ",
		Rating:   &rating,
		Comment:  "很好用",
	})
	require.NoError(t, err)
	require.Equal(t, "Alice", first.Username)
	require.Equal(t, 5, *first.Rating)
	require.NotEmpty(t, first.CreatedAt)

	// 评分越界。
	six := 6
	_, err = store.Add(FeedbackInput{PluginID: "tester.demo", UserID: "user-1", Rating: &six})
	require.Error(t, err)
	zero := 0
	_, err = store.Add(FeedbackInput{PluginID: "tester.demo", UserID: "user-1", Rating: &zero})
	require.Error(t, err)

	// rating 与 comment 至少提供一个。
	_, err = store.Add(FeedbackInput{PluginID: "tester.demo", UserID: "user-1"})
	require.Error(t, err)

	// 评论过长。
	_, err = store.Add(FeedbackInput{
		PluginID: "tester.demo", UserID: "user-1", Comment: strings.Repeat("x", 501),
	})
	require.Error(t, err)

	// 插件 ID / 用户 ID 必填。
	_, err = store.Add(FeedbackInput{PluginID: " ", UserID: "user-1", Comment: "hi"})
	require.Error(t, err)
	_, err = store.Add(FeedbackInput{PluginID: "tester.demo", UserID: " ", Comment: "hi"})
	require.Error(t, err)

	// 匿名评价不保存用户名。
	anonRating := 4
	anonymous, err := store.Add(FeedbackInput{
		PluginID: "tester.demo", UserID: "user-2", Username: "Bob", Anonymous: true, Rating: &anonRating,
	})
	require.NoError(t, err)
	require.Empty(t, anonymous.Username)
	require.True(t, anonymous.Anonymous)

	// 第三条用于分页。
	thirdRating := 3
	_, err = store.Add(FeedbackInput{
		PluginID: "tester.demo", UserID: "user-3", Rating: &thirdRating, Comment: "还行",
	})
	require.NoError(t, err)

	// 最新在前，分页正确。
	page, err := store.List("tester.demo", 0, 2)
	require.NoError(t, err)
	require.Equal(t, 3, page.Total)
	require.Len(t, page.Items, 2)
	require.NotNil(t, page.NextOffset)
	require.Equal(t, 2, *page.NextOffset)

	page, err = store.List("tester.demo", 2, 2)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Nil(t, page.NextOffset)

	// 其它插件没有反馈。
	page, err = store.List("tester.other", 0, 20)
	require.NoError(t, err)
	require.Empty(t, page.Items)

	// 重新打开后数据仍在。
	reopened, err := NewFeedbackStore(path)
	require.NoError(t, err)
	require.Equal(t, 3, reopened.Count("tester.demo"))
	require.Equal(t, 3, reopened.Total())
}
