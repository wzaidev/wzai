package sessionsearch

// 对应 Hermes tests/tools/test_session_search_tool.py 的核心契约：
// 跨会话命中、排除当前会话、时间过滤、空查询、LIKE 通配符不被当模式。

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/visibility"
)

// newTestDB 打开临时数据库并写入跨会话样本消息。
func newTestDB(t *testing.T) *Searcher {
	t.Helper()
	gdb, err := db.OpenAt(filepath.Join(t.TempDir(), "sessionsearch.db"))
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	groupA, groupB := "gA", "gB"
	nameA, nameB := "部署群", "闲聊群"
	card := "小明"
	rows := []db.Message{
		{MessageID: "m1", Timestamp: base.Add(1 * time.Hour), Platform: "onebot", UserID: "u1",
			UserNickname: "alice", UserCardname: &card, GroupID: &groupA, GroupName: &nameA,
			SessionID: "sA", ProcessedPlainText: strPtr("我们把数据库迁移到了 PostgreSQL 16")},
		{MessageID: "m2", Timestamp: base.Add(2 * time.Hour), Platform: "onebot", UserID: "u2",
			UserNickname: "bob", GroupID: &groupB, GroupName: &nameB,
			SessionID: "sB", ProcessedPlainText: strPtr("数据库迁移脚本放在 scripts 目录")},
		{MessageID: "m3", Timestamp: base.Add(3 * time.Hour), Platform: "onebot", UserID: "u3",
			UserNickname: "carol", SessionID: "sC", ProcessedPlainText: strPtr("今天天气不错")},
		{MessageID: "m4", Timestamp: base.Add(4 * time.Hour), Platform: "onebot", UserID: "u4",
			UserNickname: "dave", SessionID: "sD", ProcessedPlainText: strPtr("100% 完成度")},
	}
	for i := range rows {
		if err := gdb.Create(&rows[i]).Error; err != nil {
			t.Fatalf("写入样本消息失败: %v", err)
		}
	}
	return New(gdb)
}

func strPtr(s string) *string { return &s }

// TestSearchAcrossSessions 验证能跨会话命中并按相关性排序。
func TestSearchAcrossSessions(t *testing.T) {
	s := newTestDB(t)
	hits, err := s.Search(context.Background(), "数据库迁移", Options{Limit: 10, Audience: visibility.Audience{IsGroup: true, SessionID: "sA"}})
	if err != nil {
		t.Fatalf("检索失败: %v", err)
	}
	if len(hits) != 2 {
		t.Fatalf("应命中 2 条，实际 %d", len(hits))
	}
	for _, h := range hits {
		if h.SessionID != "sA" && h.SessionID != "sB" {
			t.Fatalf("命中了无关会话: %s", h.SessionID)
		}
		if h.Text == "" {
			t.Fatal("命中文本不应为空")
		}
	}
	// BM25 对更短的文档给更高分（词密度），因此这里只断言两条都命中、
	// 分数降序，以及元信息解析正确。
	if hits[0].Score < hits[1].Score {
		t.Fatalf("结果应按分数降序: %v", []float64{hits[0].Score, hits[1].Score})
	}
	var foundA bool
	for _, h := range hits {
		if h.SessionID == "sA" {
			foundA = true
			if h.UserName != "小明" {
				t.Fatalf("应优先用群名片作为展示名，实际 %q", h.UserName)
			}
			if h.GroupName != "部署群" {
				t.Fatalf("群名解析错误: %q", h.GroupName)
			}
		}
	}
	if !foundA {
		t.Fatal("应命中会话 sA")
	}
}

// TestSearchExcludesCurrentSession 验证排除当前会话。
func TestSearchExcludesCurrentSession(t *testing.T) {
	s := newTestDB(t)
	hits, err := s.Search(context.Background(), "数据库迁移", Options{ExcludeSessionID: "sA", Audience: visibility.Audience{IsGroup: true, SessionID: "sB"}})
	if err != nil {
		t.Fatalf("检索失败: %v", err)
	}
	for _, h := range hits {
		if h.SessionID == "sA" {
			t.Fatal("不应返回被排除的会话")
		}
	}
	if len(hits) != 1 {
		t.Fatalf("应只剩 1 条，实际 %d", len(hits))
	}
}

// TestSearchTimeRange 验证时间过滤。
func TestSearchTimeRange(t *testing.T) {
	s := newTestDB(t)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	since := base.Add(90 * time.Minute)
	hits, err := s.Search(context.Background(), "数据库", Options{Since: &since, Audience: visibility.Audience{IsGroup: true, SessionID: "sB"}})
	if err != nil {
		t.Fatalf("检索失败: %v", err)
	}
	if len(hits) != 1 || hits[0].SessionID != "sB" {
		t.Fatalf("时间过滤结果错误: %#v", hits)
	}
}

// TestSearchEmptyQuery 验证空查询返回空。
func TestSearchEmptyQuery(t *testing.T) {
	s := newTestDB(t)
	for _, q := range []string{"", "   "} {
		hits, err := s.Search(context.Background(), q, Options{})
		if err != nil || len(hits) != 0 {
			t.Fatalf("空查询应返回空: hits=%v err=%v", hits, err)
		}
	}
}

// TestSearchEscapesWildcards 验证 % 不会被当成通配符。
func TestSearchEscapesWildcards(t *testing.T) {
	s := newTestDB(t)
	hits, err := s.Search(context.Background(), "%", Options{Audience: visibility.Audience{IsGroup: true, SessionID: "sA"}})
	if err != nil {
		t.Fatalf("检索失败: %v", err)
	}
	// 只有真正包含 "%" 字符的消息才应命中。
	for _, h := range hits {
		if h.MessageID != "m4" {
			t.Fatalf("通配符被当成模式了，命中 %s: %q", h.MessageID, h.Text)
		}
	}
}

// TestNilSearcherFailsOpen 验证未注入数据库时安全返回空。
func TestNilSearcherFailsOpen(t *testing.T) {
	var s *Searcher
	hits, err := s.Search(context.Background(), "数据库", Options{})
	if err != nil || hits != nil {
		t.Fatalf("nil 检索器应返回 nil,nil，实际 %v,%v", hits, err)
	}
}
