package notes

// 笔记写路径（Update / Delete / Get）与检索路径（Search vs List）的语义测试。
//
// 关注点：
//   - 写路径必须能区分「改到了」与「没找到」，不能静默成功；
//   - Delete 是软删（archived=true），归档后 Get 必须失败；
//   - Search 与 List 对同一条笔记的命中集合、可引用标记必须一致。

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/visibility"
)

// TestNotesUpdateAndDeleteSemantics 验证写路径的可观测结果。
//
// 表驱动：每个用例描述一次写操作及其期望结果（是否命中、是否报错），
// 再由 check 断言落库后的实际状态。
func TestNotesUpdateAndDeleteSemantics(t *testing.T) {
	// 不存在的 ID：所有写路径都应报告「没找到」而不是静默成功。
	const missingID uint = 999999

	cases := []struct {
		name    string
		op      string
		wantOK  bool
		wantErr bool
		check   func(t *testing.T, s *Service, ctx context.Context, id uint)
	}{
		{
			name:   "更新内容与标签与重要度",
			op:     "update_all",
			wantOK: true,
			check: func(t *testing.T, s *Service, ctx context.Context, id uint) {
				note, err := s.Get(ctx, id)
				require.NoError(t, err)
				assert.Equal(t, "更新后的内容", note.Content)
				assert.Equal(t, "新标签", note.Tags)
				assert.Equal(t, 5, note.Importance)
			},
		},
		{
			name:   "更新时空白字段保持原值",
			op:     "update_blank",
			wantOK: true,
			check: func(t *testing.T, s *Service, ctx context.Context, id uint) {
				note, err := s.Get(ctx, id)
				require.NoError(t, err)
				assert.Equal(t, "初始内容", note.Content, "空白内容不应覆盖原值")
				assert.Equal(t, "初始标签", note.Tags, "空白标签不应覆盖原值")
				assert.Equal(t, 3, note.Importance, "非法重要度不应覆盖原值")
			},
		},
		{
			name:   "更新不存在的笔记报告未找到",
			op:     "update_missing",
			wantOK: false,
			check: func(t *testing.T, s *Service, ctx context.Context, _ uint) {
				count, err := s.Count(ctx)
				require.NoError(t, err)
				assert.Equal(t, int64(1), count, "失败的更新不应凭空造出笔记")
			},
		},
		{
			name:   "删除是软删且归档后不可见",
			op:     "delete",
			wantOK: true,
			check: func(t *testing.T, s *Service, ctx context.Context, id uint) {
				_, err := s.Get(ctx, id)
				require.Error(t, err, "归档后 Get 必须失败")

				// 软删：行仍在库里，只是 archived=true。
				var row db.Note
				require.NoError(t, s.gdb.Where("id = ?", id).First(&row).Error)
				assert.True(t, row.Archived, "Delete 应为软删")

				rows, err := s.List(ctx, ListOptions{Limit: 50})
				require.NoError(t, err)
				for _, r := range rows {
					assert.NotEqual(t, id, r.ID, "归档笔记不应出现在列表里")
				}
			},
		},
		{
			name:   "删除不存在的笔记报告未找到",
			op:     "delete_missing",
			wantOK: false,
			check: func(t *testing.T, s *Service, ctx context.Context, _ uint) {
				count, err := s.Count(ctx)
				require.NoError(t, err)
				assert.Equal(t, int64(1), count, "失败的删除不应影响其它笔记")
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			s := newTestService(t)
			ctx := context.Background()

			id, err := s.Add(ctx, KindFact, "初始内容", "s1", "初始标签", 3)
			require.NoError(t, err)

			var (
				gotOK  bool
				gotErr error
			)
			switch tc.op {
			case "update_all":
				gotOK, gotErr = s.Update(ctx, id, "更新后的内容", "新标签", 5)
			case "update_blank":
				gotOK, gotErr = s.Update(ctx, id, "   ", "", 0)
			case "update_missing":
				gotOK, gotErr = s.Update(ctx, missingID, "不该写进去", "标签", 3)
			case "delete":
				gotOK, gotErr = s.Delete(ctx, id)
			case "delete_missing":
				gotOK, gotErr = s.Delete(ctx, missingID)
			default:
				t.Fatalf("未知用例操作: %s", tc.op)
			}

			if tc.wantErr {
				require.Error(t, gotErr)
			} else {
				require.NoError(t, gotErr)
			}
			assert.Equal(t, tc.wantOK, gotOK, "写路径是否命中的结果不符：%s", tc.name)

			if tc.check != nil {
				tc.check(t, s, ctx, id)
			}
		})
	}
}

// TestNotesGetNotFound 验证 Get 对不存在的 ID 与已归档笔记都返回错误。
func TestNotesGetNotFound(t *testing.T) {
	s := newTestService(t)
	ctx := context.Background()

	_, err := s.Get(ctx, 999999)
	require.Error(t, err, "不存在的 ID 必须报错")

	id, err := s.Add(ctx, KindFact, "会被归档的笔记", "s1", "", 3)
	require.NoError(t, err)
	ok, err := s.Delete(ctx, id)
	require.NoError(t, err)
	require.True(t, ok)

	_, err = s.Get(ctx, id)
	require.Error(t, err, "归档后的笔记必须报错")
}

// TestNotesSearchMatchesList 验证 Search 与 List 的命中集合一致。
//
// Search 按内容或标签做 LIKE 匹配；List 返回全部（按场合过滤）。
// 两者对同一条笔记的 Quotable 标注必须完全一致，否则同一条笔记在
// 不同入口会有两种“可不可说”的答案，守嘴模型就自相矛盾了。
func TestNotesSearchMatchesList(t *testing.T) {
	s := newTestService(t)
	ctx := context.Background()

	// 内容里含「企鹅」，标签是「动物」。
	_, err := s.Add(ctx, KindFact, "企鹅喜欢滑冰", "s1", "动物", 4)
	require.NoError(t, err)
	// 内容里没有「工作」，但标签是「工作」。
	_, err = s.Add(ctx, KindInsight, "写代码的思路要整理", "s1", "工作,技能", 5)
	require.NoError(t, err)
	// 私聊笔记：内容含「企鹅」，用于验证场合相关的可引用标记。
	_, err = s.AddScoped(ctx, KindFact, "企鹅的私事", "dm-alice", visibility.ScopePrivate, "", 3)
	require.NoError(t, err)
	// 完全不相关的笔记。
	_, err = s.Add(ctx, KindTodo, "记得买牛奶", "s1", "生活", 2)
	require.NoError(t, err)

	groupAud := visibility.Audience{IsGroup: true, SessionID: "s1", UserID: "u-alice"}

	// 以 List 为基准，构造「按内容或标签命中」的期望集合。
	list, err := s.List(ctx, ListOptions{Audience: groupAud, Limit: 50})
	require.NoError(t, err)
	require.Len(t, list, 4, "List 应返回 agent 知道的全部笔记")

	// 期望：内容或标签里包含关键词的笔记 ID（与 Search 的 LIKE 口径一致）。
	expectIDs := func(query string) []uint {
		var out []uint
		for _, n := range list {
			if strings.Contains(n.Content, query) || strings.Contains(n.Tags, query) {
				out = append(out, n.ID)
			}
		}
		return out
	}

	cases := []struct {
		name  string
		query string
	}{
		{"命中内容", "企鹅"},
		{"只命中标签", "工作"},
		{"命中标签之一", "技能"},
		{"命中不到任何东西", "完全不存在关键词"},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			hits, err := s.Search(ctx, tc.query, 50, groupAud)
			require.NoError(t, err)

			want := expectIDs(tc.query)
			got := make([]uint, 0, len(hits))
			for _, h := range hits {
				got = append(got, h.ID)
			}
			assert.ElementsMatch(t, want, got, "Search 与 List 对关键词 %q 的命中集合应一致", tc.query)

			// 命中不到时必须返回空，而不是全部。
			if len(want) == 0 {
				assert.Empty(t, hits, "未命中时不应返回任何笔记")
			}

			// Quotable 标注必须与 List 完全一致。
			quotableByID := make(map[uint]bool, len(list))
			for _, n := range list {
				quotableByID[n.ID] = n.Quotable
			}
			for _, h := range hits {
				wantQuotable, ok := quotableByID[h.ID]
				require.True(t, ok, "Search 返回了 List 里没有的笔记 #%d", h.ID)
				assert.Equal(t, wantQuotable, h.Quotable,
					"笔记 #%d 的 Quotable 标注在 Search 与 List 之间不一致", h.ID)
			}
		})
	}
}

// indexOf 返回 needle 在 haystack 中的首个下标，找不到返回 -1。
func indexOf(haystack, needle string) int {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return i
		}
	}
	return -1
}
