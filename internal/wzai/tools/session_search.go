package tools

// 本文件实现跨会话检索工具 session_search，对应 Hermes tools/session_search_tool.py。
//
// 与 note_search 的分工：
//   - note_search 查“主动写下的长期笔记”；
//   - session_search 查“历史聊天原文”，可以跨群、跨私聊、跨时间。
//
// 典型用途：用户问“我们上周在另一个群里是不是聊过这个”，
// 模型先用 session_search 找到原话，再回答或引用。

import (
	"context"
	"fmt"
	"strings"

	"github.com/maibot/maibot/internal/visibility"
)

// SessionSearchSpec 返回 session_search 工具声明。
func SessionSearchSpec() Spec {
	return Spec{
		Name: "session_search",
		Description: "跨会话检索历史聊天原文（不限当前群/私聊）。当用户提到“之前说过/上次聊过/别的群”时使用，" +
			"可限定时间范围。返回命中的会话、说话人、时间与原文片段。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string", "description": "检索关键词，支持空格分词。"},
				"limit": map[string]any{"type": "integer", "description": "最多返回条数，默认 8。", "default": 8},
				"days": map[string]any{
					"type":        "integer",
					"description": "只检索最近多少天（0 表示不限），默认 0。",
					"default":     0,
				},
				"include_current": map[string]any{
					"type":        "boolean",
					"description": "是否包含当前会话（默认 false，避免重复当前上下文）。",
					"default":     false,
				},
			},
			"required": []string{"query"},
		},
	}
}

// HandleSessionSearch 执行 session_search。
func HandleSessionSearch(ctx *RuntimeContext, inv Invocation) Result {
	if ctx.SessionSearch == nil {
		return BuildFailure("session_search", "跨会话检索未启用。", nil, nil)
	}
	query := strings.TrimSpace(getString(inv.Arguments, "query"))
	if query == "" {
		return BuildFailure("session_search", "query 不能为空。", nil, nil)
	}
	limit := CoerceInt(inv.Arguments["limit"], 8)
	if limit <= 0 || limit > 20 {
		limit = 8
	}
	days := CoerceInt(inv.Arguments["days"], 0)
	if days < 0 {
		days = 0
	}
	includeCurrent := false
	if v, ok := inv.Arguments["include_current"].(bool); ok {
		includeCurrent = v
	}

	exclude := ctx.SessionID
	if includeCurrent {
		exclude = ""
	}
	// 守嘴：当前发言场合决定能检索到哪些来源的消息。
	// 群聊场合会排除私聊来源——私聊里说的话不该在群里被引用。
	audience := visibility.Audience{IsGroup: ctx.IsGroupChat, SessionID: ctx.SessionID}
	if ctx.Audience != nil {
		if a, ok := ctx.Audience(); ok {
			audience = a
		}
	}
	hits, err := ctx.SessionSearch.SearchSessions(context.Background(), query, limit, days, exclude, audience)
	if err != nil {
		return BuildFailure("session_search", fmt.Sprintf("跨会话检索失败：%s", err.Error()), nil, nil)
	}
	if len(hits) == 0 {
		return BuildSuccess("session_search", "没有找到相关的历史消息。", map[string]any{"count": 0}, nil)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "找到 %d 条历史消息：\n", len(hits))
	structured := make([]map[string]any, 0, len(hits))
	for _, h := range hits {
		where := h.GroupName
		if where == "" {
			where = "私聊"
		}
		fmt.Fprintf(&b, "- [%s] %s（%s / %s）：%s\n",
			h.Timestamp.Format("2006-01-02 15:04"), h.UserName, where, h.SessionID, h.Text)
		structured = append(structured, map[string]any{
			"session_id": h.SessionID,
			"platform":   h.Platform,
			"user":       h.UserName,
			"group":      h.GroupName,
			"time":       h.Timestamp.Format("2006-01-02 15:04"),
			"text":       h.Text,
		})
	}
	return BuildSuccess("session_search", strings.TrimSpace(b.String()),
		map[string]any{"count": len(hits), "hits": structured}, nil)
}
