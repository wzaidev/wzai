package app

// 本文件实现 `internal/agent.SessionDirectory`（外接 Agent 的聊天流目录接缝）。
//
// ⚠️ **为什么以前没有实现** ✓：`internal/agent` 的 `AgentToolProvider` 有一个
// `SetSessionDirectory` 注入口 ✓，但**全仓没有任何实现** ✓ ⇒
// `agent_chats` / `agent_recent` 两个工具**永远**返回「未配置聊天流目录」✗
// ⇒ 即使把它们接进工具面，模型也只拿到一个明确的失败 ✗。
// ⇒ 这里补上实现 ✓：数据来自 `chat_sessions` / `mai_messages` 两张表 ✓
// （与聊天流水线写的是同一份数据 ✓）。

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/maibot/maibot/internal/agent"
	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/services/messageservice"
)

// chatSessionDirectory 是基于数据库的聊天流目录实现。
//
// ⚠️ **可见性** ✓：它列的是**真实聊天流**（会话 id / 昵称 / 群名）✓，
// 只被 admin 会话的工具面使用 ✓（见 runtime.go 的 `isAdmin` 判定 ✓）⇒
// 不会把别人的聊天流暴露给普通用户 ✓✓。
type chatSessionDirectory struct {
	gdb *gorm.DB
	log *logger.Logger
	// now 可注入（测试用）；nil 时用 time.Now。
	now func() time.Time
}

// newChatSessionDirectory 创建聊天流目录实现。
func newChatSessionDirectory(gdb *gorm.DB) *chatSessionDirectory {
	return &chatSessionDirectory{gdb: gdb, log: logger.Get("app.agent")}
}

// ListSessions 列出已加载的聊天流（按最近活跃倒序）。
//
// ⚠️ **有界** ✓：聊天流数量随时间增长 ⇒ 必须有上限 ✓
// （否则模型一次拿到几千条 ⇒ prompt 爆掉 ✗）。默认 200 条 ✓。
func (d *chatSessionDirectory) ListSessions() []agent.ChatDirectoryInfo {
	if d == nil || d.gdb == nil {
		return nil
	}
	const limit = 200
	var sessions []db.ChatSession
	q := d.gdb.Model(&db.ChatSession{}).
		Order("COALESCE(last_active_timestamp, created_timestamp) DESC").
		Limit(limit)
	if err := q.Find(&sessions).Error; err != nil {
		if d.log != nil {
			d.log.Warnf("列聊天流失败: %v", err)
		}
		return nil
	}

	type activityRow struct {
		SessionID      string
		Platform       string
		LastActiveUnix int64
	}
	var activities []activityRow
	// 有些历史消息没有对应的 chat_sessions 行；按会话聚合最新消息，
	// 两路各取有界候选再合并，避免 N+1 查询和无界结果集。
	// SQLite 的 MAX(timestamp) 是字符串，转成 Unix 秒后才能稳定扫描和排序。
	if err := d.gdb.Model(&db.Message{}).
		Select("session_id, platform, CAST(strftime('%s', MAX(timestamp)) AS INTEGER) AS last_active_unix").
		Where("session_id <> ''").
		Group("session_id, platform").
		Order("last_active_unix DESC").
		Limit(limit).
		Scan(&activities).Error; err != nil && d.log != nil {
		d.log.Warnf("读取聊天流消息活跃时间失败: %v", err)
	}

	type directoryEntry struct {
		info       agent.ChatDirectoryInfo
		lastActive time.Time
	}
	entries := make(map[string]*directoryEntry, len(sessions)+len(activities))
	for _, s := range sessions {
		active := s.CreatedTimestamp
		if s.LastActiveTimestamp != nil && s.LastActiveTimestamp.After(active) {
			active = *s.LastActiveTimestamp
		}
		entries[s.SessionID] = &directoryEntry{
			info: agent.ChatDirectoryInfo{
				SessionID: s.SessionID,
				Name:      sessionDisplayName(s),
				Platform:  s.Platform,
			},
			lastActive: active,
		}
	}
	for _, activity := range activities {
		active := time.Unix(activity.LastActiveUnix, 0).UTC()
		if strings.TrimSpace(activity.SessionID) == "" {
			continue
		}
		entry, ok := entries[activity.SessionID]
		if !ok {
			entries[activity.SessionID] = &directoryEntry{
				info: agent.ChatDirectoryInfo{
					SessionID: activity.SessionID,
					Name:      activity.SessionID,
					Platform:  activity.Platform,
				},
				lastActive: active,
			}
			continue
		}
		if active.After(entry.lastActive) {
			entry.lastActive = active
		}
		if entry.info.Platform == "" {
			entry.info.Platform = activity.Platform
		}
	}

	ordered := make([]*directoryEntry, 0, len(entries))
	for _, entry := range entries {
		ordered = append(ordered, entry)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].lastActive.Equal(ordered[j].lastActive) {
			return ordered[i].info.SessionID < ordered[j].info.SessionID
		}
		return ordered[i].lastActive.After(ordered[j].lastActive)
	})
	if len(ordered) > limit {
		ordered = ordered[:limit]
	}
	out := make([]agent.ChatDirectoryInfo, 0, len(ordered))
	for _, entry := range ordered {
		entry.info.LastActive = entry.lastActive.UTC().Format(time.RFC3339)
		out = append(out, entry.info)
	}
	return out
}

// RecentMessages 读取指定聊天流的历史消息（可读文本）。
//
// ⚠️ **上限** ✓：limit<=0 表示「全部」⇒ 但**必须有绝对上限** ✓
// （一条会话可能几万条 ⇒ 全量返回会撑爆 prompt ✗）。
func (d *chatSessionDirectory) RecentMessages(sessionID string, limit int) (string, error) {
	if d == nil || d.gdb == nil {
		return "", fmt.Errorf("聊天流目录未就绪")
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return "", fmt.Errorf("缺少聊天流 id")
	}
	// 「全部」也要有上限 ✓（模型上下文是有限的 ⇒ 不设上限等于自爆 ✗）。
	const maxMessages = 200
	if limit <= 0 || limit > maxMessages {
		limit = maxMessages
	}
	messages, err := messageservice.FindMessages(context.Background(), messageservice.FindOptions{
		SessionID: sessionID,
		Limit:     limit,
	})
	if err != nil {
		return "", fmt.Errorf("读取聊天流 %s 失败: %w", sessionID, err)
	}
	if len(messages) == 0 {
		return "", nil
	}
	// FindMessages 按时间**倒序**返回 ⇒ 这里**翻转**成时间正序 ✓
	// （模型读历史应当从头到尾 ✓）。
	ordered := make([]db.Message, 0, len(messages))
	for i := len(messages) - 1; i >= 0; i-- {
		ordered = append(ordered, messages[i])
	}
	return messageservice.BuildReadableMessages(ordered, messageservice.ReadableLineOptions{
		TimestampMode: "normal",
		ShowMessageID: true,
	}, time.Time{}, false), nil
}

// sessionDisplayName 生成聊天流的显示名（群名 > 用户昵称 > 会话 id）。
func sessionDisplayName(s db.ChatSession) string {
	if s.GroupName != nil && strings.TrimSpace(*s.GroupName) != "" {
		return *s.GroupName
	}
	if s.UserNickname != nil && strings.TrimSpace(*s.UserNickname) != "" {
		return *s.UserNickname
	}
	if s.UserCardname != nil && strings.TrimSpace(*s.UserCardname) != "" {
		return *s.UserCardname
	}
	return s.SessionID
}
