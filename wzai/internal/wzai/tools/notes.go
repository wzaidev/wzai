package tools

// 本文件实现长期笔记工具：note_add / note_search / note_manage。
//
// 与 A_Memorix 对话记忆不同，笔记是 Agent 主动写下的结构化知识，
// 用于跨会话持久化"事实 / 决策 / 待办 / 领悟"。
// 对应 interface NotesAccess（由 app 层注入 internal/notes.Service）。

import (
	"context"
	"fmt"
	"strings"
)

// ---- 规格 ----

// NoteAddSpec 返回 note_add 工具规格。
func NoteAddSpec() Spec {
	return Spec{
		Name:        "note_add",
		Description: "写下一条长期笔记。当你想记住用户偏好、约定、待办或自己的决定时使用。笔记会跨会话保留。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"content": map[string]any{
					"type":        "string",
					"description": "笔记内容，一句话说清，不超过 2000 字。",
				},
				"kind": map[string]any{
					"type":        "string",
					"description": "类型：fact（事实）/ decision（行为决策）/ todo（待办）/ insight（领悟）。默认 fact。",
					"enum":        []string{"fact", "decision", "todo", "insight"},
					"default":     "fact",
				},
				"tags": map[string]any{
					"type":        "string",
					"description": "逗号分隔的标签，便于以后检索，例如 '用户偏好,时间'。",
				},
				"importance": map[string]any{
					"type":        "integer",
					"description": "重要度 1-5，5 最重要。默认 3。",
					"minimum":     1,
					"maximum":     5,
					"default":     3,
				},
			},
			"required": []string{"content"},
		},
	}
}

// NoteSearchSpec 返回 note_search 工具规格。
func NoteSearchSpec() Spec {
	return Spec{
		Name:        "note_search",
		Description: "检索你以前写下的笔记。想回忆用户偏好、之前的约定或待办时使用。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string", "description": "关键词；留空则按重要度列出最近的笔记。"},
				"limit": map[string]any{"type": "integer", "description": "最多返回条数，默认 8。", "default": 8},
			},
		},
	}
}

// NoteManageSpec 返回 note_manage 工具规格。
func NoteManageSpec() Spec {
	return Spec{
		Name:        "note_manage",
		Description: "修改或归档已存在的笔记。用 note_search 拿到 id 后再操作。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id": map[string]any{"type": "integer", "description": "笔记 id。"},
				"action": map[string]any{
					"type":        "string",
					"description": "操作：update（更新）/ delete（归档）。默认 update。",
					"enum":        []string{"update", "delete"},
					"default":     "update",
				},
				"content":    map[string]any{"type": "string", "description": "新的内容（仅 update）。"},
				"tags":       map[string]any{"type": "string", "description": "新的标签（仅 update）。"},
				"importance": map[string]any{"type": "integer", "description": "新的重要度 1-5（仅 update）。"},
			},
			"required": []string{"id"},
		},
	}
}

// ---- 处理器 ----

// HandleNoteAdd 执行 note_add。
func HandleNoteAdd(ctx *RuntimeContext, inv Invocation) Result {
	if ctx.Notes == nil {
		return BuildFailure("note_add", "笔记能力未启用。", nil, nil)
	}
	content := strings.TrimSpace(getString(inv.Arguments, "content"))
	if content == "" {
		return BuildFailure("note_add", "笔记内容不能为空。", nil, nil)
	}
	kind := strings.TrimSpace(getString(inv.Arguments, "kind"))
	if kind == "" {
		kind = "fact"
	}
	tags := strings.TrimSpace(getString(inv.Arguments, "tags"))
	importance := CoerceInt(inv.Arguments["importance"], 3)
	if importance < 1 || importance > 5 {
		importance = 3
	}

	id, err := ctx.Notes.Add(context.Background(), kind, content, tags, importance)
	if err != nil {
		return BuildFailure("note_add", fmt.Sprintf("写入笔记失败：%s", err.Error()), nil, nil)
	}
	return BuildSuccess("note_add", fmt.Sprintf("已记下笔记 #%d。", id), map[string]any{
		"note_id":    id,
		"kind":       kind,
		"importance": importance,
	}, nil)
}

// HandleNoteSearch 执行 note_search。
func HandleNoteSearch(ctx *RuntimeContext, inv Invocation) Result {
	if ctx.Notes == nil {
		return BuildFailure("note_search", "笔记能力未启用。", nil, nil)
	}
	query := strings.TrimSpace(getString(inv.Arguments, "query"))
	limit := CoerceInt(inv.Arguments["limit"], 8)
	if limit <= 0 || limit > 20 {
		limit = 8
	}

	var entries []NoteEntry
	var err error
	if query == "" {
		entries, err = ctx.Notes.List(context.Background(), "", ctx.SessionID, "", limit)
	} else {
		entries, err = ctx.Notes.Search(context.Background(), query, limit)
	}
	if err != nil {
		return BuildFailure("note_search", fmt.Sprintf("检索笔记失败：%s", err.Error()), nil, nil)
	}
	if len(entries) == 0 {
		return BuildSuccess("note_search", "没有找到相关的笔记。", map[string]any{"count": 0}, nil)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "找到 %d 条笔记：\n", len(entries))
	hits := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		star := strings.Repeat("★", e.Importance)
		tagPart := ""
		if e.Tags != "" {
			tagPart = " #" + strings.ReplaceAll(e.Tags, ",", " #")
		}
		fmt.Fprintf(&b, "- [#%d][%s]%s %s %s\n", e.ID, e.Kind, tagPart, e.Content, star)
		hits = append(hits, map[string]any{
			"id": e.ID, "kind": e.Kind, "content": e.Content,
			"tags": e.Tags, "importance": e.Importance,
		})
	}
	return BuildSuccess("note_search", b.String(), map[string]any{"count": len(entries), "notes": hits}, nil)
}

// HandleNoteManage 执行 note_manage（update / delete）。
func HandleNoteManage(ctx *RuntimeContext, inv Invocation) Result {
	if ctx.Notes == nil {
		return BuildFailure("note_manage", "笔记能力未启用。", nil, nil)
	}
	id := CoerceInt(inv.Arguments["id"], 0)
	if id <= 0 {
		return BuildFailure("note_manage", "需要提供有效的笔记 id。", nil, nil)
	}
	action := strings.TrimSpace(getString(inv.Arguments, "action"))
	switch action {
	case "delete":
		ok, err := ctx.Notes.Delete(context.Background(), uint(id))
		if err != nil {
			return BuildFailure("note_manage", fmt.Sprintf("归档笔记失败：%s", err.Error()), nil, nil)
		}
		if !ok {
			return BuildFailure("note_manage", fmt.Sprintf("没有 id 为 %d 的笔记。", id), nil, nil)
		}
		return BuildSuccess("note_manage", fmt.Sprintf("已归档笔记 #%d。", id), map[string]any{"deleted": id}, nil)
	default:
		content := strings.TrimSpace(getString(inv.Arguments, "content"))
		tags := strings.TrimSpace(getString(inv.Arguments, "tags"))
		importance := CoerceInt(inv.Arguments["importance"], 0)
		if content == "" && tags == "" && importance == 0 {
			return BuildFailure("note_manage", "update 需要至少提供 content / tags / importance 之一。", nil, nil)
		}
		ok, err := ctx.Notes.Update(context.Background(), uint(id), content, tags, importance)
		if err != nil {
			return BuildFailure("note_manage", fmt.Sprintf("更新笔记失败：%s", err.Error()), nil, nil)
		}
		if !ok {
			return BuildFailure("note_manage", fmt.Sprintf("没有 id 为 %d 的笔记。", id), nil, nil)
		}
		return BuildSuccess("note_manage", fmt.Sprintf("已更新笔记 #%d。", id), map[string]any{"updated": id}, nil)
	}
}
