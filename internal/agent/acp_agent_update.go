package agent

// 本文件对应 MaiBot v1.5.0 src/agent/acp_agent.py 的 session/update 主处理
// （_update / _record_plan_change / _extract_block_text）：
//   - 文本/思考流式片段与图片内容写入执行记录（PackImages 落盘）；
//   - tool_call / tool_call_update 合并权限控制器在途记录并写 tracker + 历史；
//   - plan / plan_update / plan_removed 更新 tracker 并记录计划变更；
//   - usage_update / current_mode_update / config_option_update；
//   - replay 帧只静默恢复 plan 与 usage，避免回放旧控制帧覆盖最新模式栏。

import (
	"encoding/json"
	"fmt"
	"strings"
)

// HandleUpdate 处理一条 session/update 通知参数（已解码为 map）。
func (a *AcpAgent) HandleUpdate(params map[string]any) error {
	sessionID, ok := params["sessionId"].(string)
	if !ok {
		return nil
	}
	update, ok := params["update"].(map[string]any)
	if !ok {
		return nil
	}
	kind, ok := update["sessionUpdate"].(string)
	if !ok {
		return nil
	}

	a.mu.Lock()
	_, abandoned := a.abandoned[sessionID]
	a.mu.Unlock()
	if abandoned {
		return nil
	}

	meta, _ := params["_meta"].(map[string]any)
	replayingSession := a.FindReplayingSession(sessionID)
	isReplay := false
	if meta != nil {
		if flag, ok := meta["isReplay"].(bool); ok && flag {
			isReplay = true
		}
	}
	if replayingSession != nil {
		isReplay = true
	}
	session := a.FindSessionByID(sessionID)
	if session == nil && isReplay {
		session = replayingSession
	}
	if session == nil {
		return nil
	}
	scopeKey := session.ScopeKey
	chatID := a.ChatIDForScope(scopeKey)

	planID := extractPlanID(update)

	if isReplay {
		switch kind {
		case "plan":
			if _, ok := asAnySlice(update["entries"]); ok {
				a.tracker.UpdatePlan(scopeKey, update["entries"], planID)
			}
		case "plan_update":
			if planObj, ok := update["plan"].(map[string]any); ok {
				switch planType, _ := planObj["type"].(string); planType {
				case "items":
					if _, ok := asAnySlice(planObj["entries"]); ok {
						a.tracker.UpdatePlan(scopeKey, planObj["entries"], planID)
					}
				case "markdown":
					if content, ok := planObj["content"].(string); ok {
						a.tracker.UpdatePlanMarkdown(scopeKey, content, planID)
					}
				}
			}
		case "plan_removed":
			a.tracker.ClearPlan(scopeKey, planID)
		case "usage_update":
			a.tracker.NoteUsage(scopeKey, update)
		}
		return nil
	}

	switch kind {
	case "agent_message_chunk", "agent_thought_chunk", "agent_message", "agent_thought":
		content := update["content"]
		isThought := kind == "agent_thought_chunk" || kind == "agent_thought"
		textValue := ExtractBlockText(content)
		var items []HistoryItem
		if textValue != "" {
			a.tracker.NoteActivity(scopeKey)
			a.PulsePromptActivity(scopeKey)
			if isThought {
				a.tracker.NoteThought(scopeKey, textValue)
			}
			metaItem := map[string]any{"logical_turn_id": strings.TrimSpace(sessionID)}
			if rawID := strings.TrimSpace(stringValueOrEmpty(update["messageId"])); rawID != "" {
				metaItem["logical_turn_id"] = rawID
			}
			if isThought {
				metaItem["item_type"] = "reasoning"
			} else {
				metaItem["item_type"] = "assistant"
			}
			items = []HistoryItem{{Meta: metaItem, Parts: []HistoryPart{{Type: "text", Text: textValue}}}}
		} else if contentMap, ok := content.(map[string]any); ok && contentMap["type"] == "image" {
			a.tracker.NoteActivity(scopeKey)
			a.PulsePromptActivity(scopeKey)
			mimeType, _ := contentMap["mimeType"].(string)
			data, _ := contentMap["data"].(string)
			items = []HistoryItem{{
				Meta:  map[string]any{"logical_turn_id": strings.TrimSpace(sessionID), "item_type": "assistant"},
				Parts: []HistoryPart{{Type: "image", MIMEType: mimeType, Text: data}},
			}}
		} else {
			return nil
		}
		record, err := a.Record("step", items, scopeKey, chatID)
		if err != nil {
			return err
		}
		return a.appendHistoryRecord(record)
	case "tool_call", "tool_call_update":
		a.PulsePromptActivity(scopeKey)
		mergedTool := a.permissions.RecordToolCall(sessionID, update)
		callID := stringValueOrEmpty(update["toolCallId"])
		if callID == "" {
			callID = stringValueOrEmpty(mergedTool["toolCallId"])
		}
		status := stringValueOrEmpty(mergedTool["status"])
		if status == "" {
			status = "pending"
		}
		title := stringValueOrEmpty(mergedTool["title"])
		if title == "" {
			title = callID
		}
		a.tracker.NoteToolUpdate(scopeKey, title, status, callID)
		meta := map[string]any{
			"action_type":     "tool",
			"call_id":         callID,
			"display_summary": title,
			"provider_type":   "acp",
			"status":          status,
		}
		item := HistoryItem{Meta: meta, Parts: []HistoryPart{}}
		record, err := a.Record("step", []HistoryItem{item}, scopeKey, chatID)
		if err != nil {
			return err
		}
		items, _ := record["items"].([]any)
		if len(items) > 0 {
			raw, ok := items[0].(map[string]any)
			if !ok {
				raw = map[string]any{}
			}
			if kind == "tool_call" {
				args := any(map[string]any{})
				if v, exists := update["rawInput"]; exists {
					args = v
				}
				raw["tool_call"] = map[string]any{"func_name": title, "args": args}
			} else {
				var rawOut any = update
				if v, exists := update["rawOutput"]; exists {
					rawOut = v
				} else if v, exists := update["content"]; exists {
					rawOut = v
				}
				raw["tool_name"] = title
				raw["success"] = status != "failed"
				raw["output"] = BoundToolOutput(rawOut, MaxPersistedToolOutputBytes)
				raw["display_kind"] = "tool_result"
			}
			items[0] = raw
			record["items"] = items
		}
		return a.appendHistoryRecord(record)
	case "plan":
		rawEntries := update["entries"]
		if _, ok := asAnySlice(rawEntries); !ok {
			return nil
		}
		changedPlan := a.tracker.UpdatePlan(scopeKey, rawEntries, planID)
		if changedPlan == nil {
			return nil
		}
		a.PulsePromptActivity(scopeKey)
		return a.recordPlanChange(sessionID, scopeKey, chatID, changedPlan)
	case "plan_update":
		planObj, ok := update["plan"].(map[string]any)
		if !ok {
			return nil
		}
		var changedPlan []map[string]any
		switch planType, _ := planObj["type"].(string); planType {
		case "items":
			if _, ok := asAnySlice(planObj["entries"]); ok {
				changedPlan = a.tracker.UpdatePlan(scopeKey, planObj["entries"], planID)
			}
		case "markdown":
			if content, ok := planObj["content"].(string); ok {
				changedPlan = a.tracker.UpdatePlanMarkdown(scopeKey, content, planID)
			}
		}
		if changedPlan == nil {
			return nil
		}
		a.PulsePromptActivity(scopeKey)
		return a.recordPlanChange(sessionID, scopeKey, chatID, changedPlan)
	case "plan_removed":
		if a.tracker.ClearPlan(scopeKey, planID) {
			a.PulsePromptActivity(scopeKey)
			return a.recordPlanChange(sessionID, scopeKey, chatID, nil)
		}
		return nil
	case "usage_update":
		a.tracker.NoteUsage(scopeKey, update)
	case "current_mode_update":
		if modeID, ok := update["currentModeId"].(string); ok {
			a.tracker.UpdateCurrentMode(scopeKey, modeID)
		}
	case "config_option_update":
		if _, ok := asAnySlice(update["configOptions"]); ok {
			a.tracker.SetSessionConfigOptions(scopeKey, update["configOptions"])
		}
	default:
		if _, ok := ACPPromptActivityUpdates[kind]; ok {
			a.tracker.NoteActivity(scopeKey)
			a.PulsePromptActivity(scopeKey)
		}
	}
	return nil
}

func extractPlanID(update map[string]any) *string {
	if planObj, ok := update["plan"].(map[string]any); ok {
		if raw, ok := planObj["planId"].(string); ok && strings.TrimSpace(raw) != "" {
			value := raw
			return &value
		}
	}
	if raw, ok := update["planId"].(string); ok && strings.TrimSpace(raw) != "" {
		value := raw
		return &value
	}
	return nil
}

func (a *AcpAgent) recordPlanChange(sessionID, scopeKey, chatID string, changedPlan []map[string]any) error {
	completed := 0
	for _, entry := range changedPlan {
		if status, _ := entry["status"].(string); status == "completed" {
			completed++
		}
	}
	summary := fmt.Sprintf("%d/%d", completed, len(changedPlan))
	status := "in_progress"
	if len(changedPlan) > 0 && completed == len(changedPlan) {
		status = "completed"
	}
	meta := map[string]any{
		"logical_turn_id": sessionID,
		"action_type":     "plan",
		"call_id":         "plan:" + sessionID,
		"display_summary": summary,
		"provider_type":   "acp",
		"status":          status,
	}
	record, err := a.Record("step", []HistoryItem{{Meta: meta, Parts: []HistoryPart{}}}, scopeKey, chatID)
	if err != nil {
		return err
	}
	items, _ := record["items"].([]any)
	if len(items) > 0 {
		if raw, ok := items[0].(map[string]any); ok {
			raw["display_kind"] = "plan"
			raw["plan_entries"] = changedPlan
			items[0] = raw
			record["items"] = items
		}
	}
	return a.appendHistoryRecord(record)
}

// appendHistoryRecord 把 AcpAgent 记录字典追加到简版 History（按 HistoryRecord 结构解码）。
func (a *AcpAgent) appendHistoryRecord(record map[string]any) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	var hr HistoryRecord
	if err := json.Unmarshal(data, &hr); err != nil {
		return err
	}
	if hr.ID == "" {
		hr.ID = stringValueOrEmpty(record["id"])
	}
	return a.history.Append(hr)
}
