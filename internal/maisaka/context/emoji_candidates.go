package context

// 本文件移植 src/maisaka/context/emoji_candidates.py。
//
// 保存原始拼图和编号映射，后续请求直接复用，避免重绘历史破坏缓存。

import "time"

// EmojiCandidateMessage 是追加到 Planner 历史的固定表情候选快照。
type EmojiCandidateMessage struct {
	Item        Item
	EmojiHashes map[int]string // 序号 -> 表情哈希
	VisibleText string
	TS          time.Time
	SessionID   string
}

// Timestamp 实现 Message。
func (m *EmojiCandidateMessage) Timestamp() time.Time { return m.TS }

// Role 实现 Message。
func (m *EmojiCandidateMessage) Role() Role { return RoleUser }

// ProcessedPlainText 实现 Message。
func (m *EmojiCandidateMessage) ProcessedPlainText() string { return m.VisibleText }

// CountInContext 实现 Message。
func (m *EmojiCandidateMessage) CountInContext() bool { return false }

// Source 实现 Message。
func (m *EmojiCandidateMessage) Source() string { return "emoji_candidates" }

// ReceivedAt 实现 Message。
func (m *EmojiCandidateMessage) ReceivedAt() *time.Time { return nil }

// ConsumeOnce 实现 Message。
func (m *EmojiCandidateMessage) ConsumeOnce() bool { return true }

// ToItem 实现 Message：视觉关闭时退化纯文本。
func (m *EmojiCandidateMessage) ToItem(enableVisual bool) *Item {
	if !enableVisual {
		return &Item{
			Meta:  ItemMeta{ItemID: m.Item.Meta.ItemID, Timestamp: m.TS},
			Role:  RoleUser,
			Parts: []Part{TextPart(m.VisibleText)},
		}
	}
	item := m.Item
	return &item
}
