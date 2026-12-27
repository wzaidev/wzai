package sessionsearch

// 守嘴机制在跨会话检索层的单元测试：
//   - 群聊场合检索不到私聊来源的消息（核心需求）；
//   - 私聊场合只检索私聊来源；
//   - 跨用户/跨会话不泄露。

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/visibility"
)

// newAudienceDB 建立含群聊与私聊消息的测试库。
func newAudienceDB(t *testing.T) *Searcher {
	t.Helper()
	gdb, err := db.OpenAt(filepath.Join(t.TempDir(), "audience.db"))
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	groupA, groupB := "gA", "gB"
	nameA := "部署群"
	rows := []db.Message{
		{MessageID: "g1", Timestamp: base.Add(time.Hour), Platform: "onebot", UserID: "u1",
			UserNickname: "alice", GroupID: &groupA, GroupName: &nameA,
			SessionID: "sess-group-A", ProcessedPlainText: strPtr("数据库迁移的方案是分库分表")},
		{MessageID: "g2", Timestamp: base.Add(2 * time.Hour), Platform: "onebot", UserID: "u2",
			UserNickname: "bob", GroupID: &groupB,
			SessionID: "sess-group-B", ProcessedPlainText: strPtr("另一个群也在聊数据库迁移")},
		{MessageID: "d1", Timestamp: base.Add(3 * time.Hour), Platform: "onebot", UserID: "u1",
			UserNickname: "alice",
			SessionID:    "sess-dm-alice", ProcessedPlainText: strPtr("私聊里说的数据库迁移计划不能外泄")},
	}
	for i := range rows {
		if err := gdb.Create(&rows[i]).Error; err != nil {
			t.Fatalf("写入样本消息失败: %v", err)
		}
	}
	return New(gdb)
}

// TestGroupAudienceExcludesPrivateMessages 验证群聊检索不到私聊原文。
func TestGroupAudienceExcludesPrivateMessages(t *testing.T) {
	s := newAudienceDB(t)
	hits, err := s.Search(context.Background(), "数据库迁移", Options{
		Limit:    10,
		Audience: visibility.Audience{IsGroup: true, SessionID: "sess-group-A"},
	})
	if err != nil {
		t.Fatalf("检索失败: %v", err)
	}
	for _, h := range hits {
		if h.SessionID == "sess-dm-alice" {
			t.Fatalf("群聊不应召回私聊消息: %q", h.Text)
		}
		if h.MessageID == "d1" {
			t.Fatalf("群聊不应召回私聊消息 id=d1: %q", h.Text)
		}
	}
	// 群消息仍可召回。
	foundGroup := false
	for _, h := range hits {
		if h.SessionID == "sess-group-B" {
			foundGroup = true
		}
	}
	if !foundGroup {
		t.Fatal("群聊应能召回其它群的消息")
	}
}

// TestPrivateAudienceOnlySeesPrivateMessages 验证私聊只检索私聊来源。
func TestPrivateAudienceOnlySeesPrivateMessages(t *testing.T) {
	s := newAudienceDB(t)
	hits, err := s.Search(context.Background(), "数据库迁移", Options{
		Limit:    10,
		Audience: visibility.Audience{IsGroup: false, SessionID: "sess-dm-alice"},
	})
	if err != nil {
		t.Fatalf("检索失败: %v", err)
	}
	for _, h := range hits {
		if h.SessionID != "sess-dm-alice" {
			t.Fatalf("私聊场合不应召回群消息: %s / %q", h.SessionID, h.Text)
		}
	}
	if len(hits) == 0 {
		t.Fatal("私聊应能召回自己的私聊消息")
	}
}

// TestGroupAudienceNoCrossUserLeak 验证群聊检索不会带出私聊内容片段。
func TestGroupAudienceNoCrossUserLeak(t *testing.T) {
	s := newAudienceDB(t)
	hits, err := s.Search(context.Background(), "不能外泄", Options{
		Limit:    10,
		Audience: visibility.Audience{IsGroup: true, SessionID: "sess-group-A"},
	})
	if err != nil {
		t.Fatalf("检索失败: %v", err)
	}
	if len(hits) != 0 {
		t.Fatalf("群聊不应召回私聊专属关键词的内容，实际 %d 条", len(hits))
	}
}

// TestAudienceEmptyFallsBackToPublicOnly 验证无场合信息时的保守行为。
func TestAudienceEmptyFallsBackToPublicOnly(t *testing.T) {
	s := newAudienceDB(t)
	hits, err := s.Search(context.Background(), "数据库迁移", Options{Limit: 10})
	if err != nil {
		t.Fatalf("检索失败: %v", err)
	}
	// 无场合 = 既不是群也不是私聊：按最保守处理，不放行任何来源。
	if len(hits) != 0 {
		t.Fatalf("无场合信息时不应放行任何消息，实际 %d 条", len(hits))
	}
}
