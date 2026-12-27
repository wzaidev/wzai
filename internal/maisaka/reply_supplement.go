package maisaka

// 本文件移植 src/maisaka/reply_supplement.py 的数据结构与校验逻辑。
//
// 与正文回复并行生成富文本编排，复用实际 Planner 请求前缀。
// 真实的模型调用由 runtime 完成；这里只移植编排计划的结构与校验。

import (
	"encoding/json"
	"fmt"
	"strings"
)

// SupplementNodeType 是补充编排节点的类型。
type SupplementNodeType string

const (
	NodeReply SupplementNodeType = "reply"
	NodeAt    SupplementNodeType = "at"
	NodePic   SupplementNodeType = "pic"
	NodeEmoji SupplementNodeType = "emoji"
)

// SupplementNode 是补充编排的一个节点。
type SupplementNode struct {
	Type   SupplementNodeType `json:"type"`
	MsgID  string             `json:"msg_id,omitempty"`
	Source string             `json:"source,omitempty"`
	Index  int                `json:"index,omitempty"`
}

// SupplementPlan 是一份发送编排；reply 只能出现一次，不能携带或改写正文。
//
// 对应 Python 的 ReplySupplementPlan。
type SupplementPlan struct {
	MsgID string           `json:"msg_id,omitempty"`
	Parts []SupplementNode `json:"parts"`
}

// Validate 校验编排计划：必须有且仅有一个 reply 占位符；parts 数量在 1..16。
func (p SupplementPlan) Validate() error {
	if len(p.Parts) < 1 || len(p.Parts) > 16 {
		return fmt.Errorf("回复补充编排的 parts 数量必须在 1 到 16 之间")
	}
	replyCount := 0
	for _, part := range p.Parts {
		if part.Type == NodeReply {
			replyCount++
		}
	}
	if replyCount != 1 {
		return fmt.Errorf("回复补充编排必须且只能包含一个 reply 占位符")
	}
	if p.MsgID != "" && len(p.MsgID) < 1 {
		return fmt.Errorf("msg_id 不能为空字符串")
	}
	return nil
}

// ParseSupplementPlan 从模型 JSON 输出解析并校验编排计划。
//
// 对应 Python 的 ReplySupplementPlan.model_validate_json。
func ParseSupplementPlan(raw string) (SupplementPlan, error) {
	trimmed := strings.TrimSpace(raw)
	trimmed = stripCodeFenceSupplement(trimmed)
	var plan SupplementPlan
	if err := json.Unmarshal([]byte(trimmed), &plan); err != nil {
		return SupplementPlan{}, fmt.Errorf("回复补充编排 JSON 解析失败: %w", err)
	}
	if err := plan.Validate(); err != nil {
		return SupplementPlan{}, err
	}
	return plan, nil
}

// SupplementResources 是只允许引用本轮 Planner 已看到的资源。
//
// 对应 Python 的 SupplementResources。
type SupplementResources struct {
	MessageIDs map[string]string // displayID -> originalID
	Pictures   map[string]int    // source/displayID -> 图片数量
	Emojis     map[int]string    // 序号 -> hash
	AllowAt    bool
	AllowEmoji bool
	AllowQuote bool
}

// Inventory 返回给模型展示的资源清单，对应 SupplementResources.inventory。
func (r SupplementResources) Inventory() map[string]any {
	messageIDs := make([]string, 0, len(r.MessageIDs))
	for k := range r.MessageIDs {
		messageIDs = append(messageIDs, k)
	}
	pictures := make([]map[string]any, 0, len(r.Pictures))
	for source, count := range r.Pictures {
		indices := make([]int, count)
		for i := range indices {
			indices[i] = i
		}
		pictures = append(pictures, map[string]any{"source": source, "indices": indices})
	}
	emojiIndices := []int{}
	if r.AllowEmoji {
		for idx := range r.Emojis {
			emojiIndices = append(emojiIndices, idx)
		}
	}
	return map[string]any{
		"message_ids":   messageIDs,
		"pictures":      pictures,
		"emoji_indices": emojiIndices,
		"allow_at":      r.AllowAt,
		"allow_quote":   r.AllowQuote,
	}
}

// ResolveID 在候选中按原始 ID 或展示 ID 唯一匹配，返回原始 ID。
//
// 对应 Python 的 SupplementResources.resolve_id。
func (r SupplementResources) ResolveID(value string, candidates map[string]string) (string, error) {
	matches := []string{}
	for key, original := range candidates {
		if value == key || value == original {
			matches = append(matches, original)
		}
	}
	if len(matches) != 1 {
		return "", fmt.Errorf("回复补充器引用的资源不存在或编号有歧义：%s", value)
	}
	return matches[0], nil
}

// stripCodeFenceSupplement 剥离 markdown 代码围栏。
func stripCodeFenceSupplement(s string) string {
	if !strings.HasPrefix(s, "```") {
		return s
	}
	s = strings.TrimPrefix(s, "```")
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = s[idx+1:]
	}
	if strings.HasSuffix(s, "```") {
		s = strings.TrimSuffix(s, "```")
	}
	return strings.TrimSpace(s)
}
