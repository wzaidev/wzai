package notes

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/visibility"
)

// newTestService 建立一个临时数据库上的笔记服务。
func newTestService(t *testing.T) *Service {
	t.Helper()
	gdb, err := db.OpenAt(filepath.Join(t.TempDir(), "notes.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return New(gdb)
}

// TestAddAndGet 验证写入与读取。
func TestAddAndGet(t *testing.T) {
	s := newTestService(t)
	ctx := context.Background()

	id, err := s.Add(ctx, KindFact, "用户 A 喜欢深夜聊天", "sess1", "用户偏好,时间", 4)
	require.NoError(t, err)
	require.Greater(t, id, uint(0))

	note, err := s.Get(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "fact", note.Kind)
	assert.Equal(t, "用户 A 喜欢深夜聊天", note.Content)
	assert.Equal(t, 4, note.Importance)
	assert.False(t, note.Archived)
}

// TestAddValidation 验证非法输入被拒绝。
func TestAddValidation(t *testing.T) {
	s := newTestService(t)
	ctx := context.Background()

	_, err := s.Add(ctx, KindFact, "  ", "", "", 3)
	require.Error(t, err)

	// 非法重要度归为 3。
	long := make([]rune, 3000)
	for i := range long {
		long[i] = '好'
	}
	_, err = s.Add(ctx, KindFact, string(long), "", "", 3)
	require.Error(t, err, "超长内容应被拒绝")
}

// TestUpdateAndArchive 验证更新与归档。
func TestUpdateAndArchive(t *testing.T) {
	s := newTestService(t)
	ctx := context.Background()

	id, err := s.Add(ctx, KindTodo, "整理群规", "", "", 3)
	require.NoError(t, err)

	ok, err := s.Update(ctx, id, "整理群规并置顶", "群务", 5)
	require.NoError(t, err)
	require.True(t, ok)

	note, err := s.Get(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, 5, note.Importance)
	assert.Equal(t, "群务", note.Tags)

	ok, err = s.Delete(ctx, id)
	require.NoError(t, err)
	require.True(t, ok)

	// 归档后 Get 找不到。
	_, err = s.Get(ctx, id)
	require.Error(t, err)
}

// TestSearchAndList 验证关键词检索与列表排序。
func TestSearchAndList(t *testing.T) {
	s := newTestService(t)
	ctx := context.Background()

	id1, _ := s.Add(ctx, KindFact, "用户 A 喜欢夜晚", "s1", "偏好", 3)
	id2, _ := s.Add(ctx, KindInsight, "夜间是用户活跃时间", "s1", "偏好,时间", 5)
	_, _ = s.Add(ctx, KindTodo, "提醒用户 B", "s2", "", 2)

	// 场合：当前在 s1 会话里。
	aud := visibility.Audience{SessionID: "s1"}

	// 关键词检索。
	hits, err := s.Search(ctx, "夜晚", 10, aud)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, id1, hits[0].ID)

	// 关键词检索。
	hits, err = s.Search(ctx, "时间", 10, aud)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, id2, hits[0].ID)

	// List 按重要度排序。
	//
	// 守嘴两轴模型：别会话的笔记也会返回（agent 心里要知道），
	// 但 Quotable=false，回复里不能复述。
	list, err := s.List(ctx, ListOptions{Limit: 10, Audience: aud})
	require.NoError(t, err)
	require.Len(t, list, 3)
	assert.Equal(t, 5, list[0].Importance)
	// s1 的两条在当前会话里可引用，s2 的不可。
	quotable := 0
	for _, item := range list {
		if item.Quotable {
			quotable++
		}
	}
	assert.Equal(t, 2, quotable)

	// Kind 过滤。
	todos, err := s.List(ctx, ListOptions{Kind: KindTodo, Audience: aud})
	require.NoError(t, err)
	require.Len(t, todos, 1)
	assert.False(t, todos[0].Quotable, "别会话的笔记不可引用")
}

func TestSearchAsMemory(t *testing.T) {
	s := newTestService(t)
	ctx := context.Background()

	_, err := s.Add(ctx, KindDecision, "遇到借钱话题一律装傻", "", "红线", 5)
	require.NoError(t, err)

	hits := s.SearchAsMemory(ctx, "借钱", 5)
	require.Len(t, hits, 1)
	assert.Equal(t, "notes", hits[0].Source)
	assert.Contains(t, hits[0].Content, "decision")
	assert.Contains(t, hits[0].Content, "借钱")
}

// TestParseKind 验证类型宽容解析。
func TestParseKind(t *testing.T) {
	assert.Equal(t, KindTodo, ParseKind("todo"))
	assert.Equal(t, KindInsight, ParseKind("Insight "))
	assert.Equal(t, KindFact, ParseKind("whatever"))
	assert.Equal(t, KindFact, ParseKind(""))
}
