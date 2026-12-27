package agent

// 本文件对应 MaiBot v1.5.0 src/agent/history.py 的增量：
//   - load 尾部 1000 行（不裁剪 rollout.jsonl）；append 去重与内存上限 1000 + base_index；
//   - 流式片段 stream_key 缓冲合并（同一消息的文本片段合并后落盘，0.5s 自动 Flush）；
//   - generation / base_index / next_index 与 snapshot_events/events 原子增量快照
//     （客户端代次不匹配或游标越界时返回 history_reset）。

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

func (h *History) effectiveMaxInMemory() int {
	if h.maxInMemory <= 0 {
		return MaxHistoryInMemoryRecords
	}
	return h.maxInMemory
}

// loadTailLocked 在持锁状态下加载 rollout.jsonl 末尾最多 maxInMemory 条（不裁剪文件）。
func (h *History) loadTailLocked() error {
	h.records = nil
	h.recordIDs = make(map[string]struct{})
	h.baseIndex = 0
	// 清理可能残留的流式缓冲。
	if h.streamTimer != nil {
		h.streamTimer.Stop()
		h.streamTimer = nil
	}
	h.pending = nil
	data, err := os.ReadFile(h.rolloutPath())
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("读取 Agent 执行记录失败: %w", err)
	}
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	lines := strings.Split(text, "\n")
	limit := h.effectiveMaxInMemory()
	start := 0
	if len(lines) > limit {
		// 只取最后 limit 条非空行：从尾部向前累计。
		count := 0
		start = len(lines)
		for i := len(lines) - 1; i >= 0; i-- {
			if lines[i] == "" {
				continue
			}
			count++
			start = i
			if count >= limit {
				break
			}
		}
	}
	records := make([]HistoryRecord, 0)
	for _, line := range lines[start:] {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var record HistoryRecord
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			return fmt.Errorf("解析 Agent 执行记录失败: %w", err)
		}
		if record.ID == "" {
			continue
		}
		records = append(records, record)
	}
	if len(records) > limit {
		records = records[len(records)-limit:]
	}
	h.records = records
	h.rebuildIDsLocked()
	return nil
}

// appendRecordLocked 在持锁状态下追加记录并落盘。
func (h *History) appendRecordLocked(record HistoryRecord) error {
	if record.ID == "" {
		return errors.New("执行记录缺少 ID")
	}
	if _, ok := h.recordIDs[record.ID]; ok {
		return nil
	}
	if record.Time == "" {
		record.Time = time.Now().Format(time.RFC3339Nano)
	}
	if err := os.MkdirAll(h.root, 0o755); err != nil {
		return fmt.Errorf("创建 Agent 数据目录失败: %w", err)
	}
	file, err := os.OpenFile(h.rolloutPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("打开 Agent 执行记录失败: %w", err)
	}
	data, err := json.Marshal(record)
	if err != nil {
		_ = file.Close()
		return fmt.Errorf("序列化 Agent 执行记录失败: %w", err)
	}
	if _, err := file.Write(append(data, '\n')); err != nil {
		_ = file.Close()
		return fmt.Errorf("写入 Agent 执行记录失败: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("关闭 Agent 执行记录失败: %w", err)
	}
	h.records = append(h.records, record)
	h.recordIDs[record.ID] = struct{}{}
	if h.maxMessages > 0 {
		return h.trimLocked()
	}
	// v1.5：内存只保留最近 maxInMemory 条，文件不裁剪；baseIndex 记录已淘汰条数。
	limit := h.effectiveMaxInMemory()
	if len(h.records) > limit {
		overflow := len(h.records) - limit
		dropped := h.records[:overflow]
		h.records = append([]HistoryRecord(nil), h.records[overflow:]...)
		h.baseIndex += overflow
		for _, old := range dropped {
			delete(h.recordIDs, old.ID)
		}
	}
	return nil
}

func cloneHistoryItem(item HistoryItem) HistoryItem {
	out := item
	if item.Meta != nil {
		if copied, ok := deepCopyAny(item.Meta).(map[string]any); ok {
			out.Meta = copied
		}
	}
	out.Parts = append([]HistoryPart(nil), item.Parts...)
	if item.PlanEntries != nil {
		entries := make([]map[string]any, len(item.PlanEntries))
		for i, entry := range item.PlanEntries {
			if copied, ok := deepCopyAny(entry).(map[string]any); ok {
				entries[i] = copied
			} else {
				entries[i] = cloneAnyMap(entry)
			}
		}
		out.PlanEntries = entries
	}
	if item.ToolCall != nil {
		if copied, ok := deepCopyAny(item.ToolCall).(map[string]any); ok {
			out.ToolCall = copied
		} else {
			out.ToolCall = cloneAnyMap(item.ToolCall)
		}
	}
	return out
}

func cloneHistoryRecord(record HistoryRecord) HistoryRecord {
	out := record
	out.Items = make([]HistoryItem, len(record.Items))
	for i, item := range record.Items {
		out.Items[i] = cloneHistoryItem(item)
	}
	return out
}

func historyItemType(item HistoryItem) string {
	if item.ItemType != "" {
		return item.ItemType
	}
	if item.Meta != nil {
		return stringValueOrEmpty(item.Meta["item_type"])
	}
	return ""
}

// mergeHistoryRecords 合并同一 stream_key 的流式记录（对应 Python _merge_record）。
func mergeHistoryRecords(target *HistoryRecord, incoming HistoryRecord) {
	if len(target.Items) != 1 || len(incoming.Items) != 1 {
		for _, item := range incoming.Items {
			target.Items = append(target.Items, cloneHistoryItem(item))
		}
		return
	}
	left := &target.Items[0]
	right := incoming.Items[0]
	if historyItemType(*left) != historyItemType(right) {
		target.Items = append(target.Items, cloneHistoryItem(right))
		return
	}
	if len(left.Parts) == 1 && len(right.Parts) == 1 &&
		left.Parts[0].Type == "text" && right.Parts[0].Type == "text" {
		left.Parts[0].Text += right.Parts[0].Text
		return
	}
	target.Items = append(target.Items, cloneHistoryItem(right))
}

func (h *History) bufferStreamLocked(streamKey string, record HistoryRecord) {
	if h.pending == nil {
		h.pending = &pendingHistoryStream{Key: streamKey, Record: cloneHistoryRecord(record)}
		return
	}
	mergeHistoryRecords(&h.pending.Record, record)
}

func (h *History) ensureFlushTimerLocked() {
	if h.streamTimer != nil {
		return
	}
	h.streamTimer = time.AfterFunc(StreamFlushDelay, func() {
		_ = h.Flush()
	})
}

func (h *History) flushPendingLocked() error {
	if h.pending == nil {
		return nil
	}
	record := h.pending.Record
	h.pending = nil
	return h.appendRecordLocked(record)
}

// AppendStream 追加流式片段记录：同一 stream_key 的连续片段合并后再落盘。
//
// streamKey 为空时立即落盘（先刷写挂起片段）。
func (h *History) AppendStream(record HistoryRecord, streamKey string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if streamKey == "" || (h.pending != nil && h.pending.Key != streamKey) {
		if err := h.flushPendingLocked(); err != nil {
			return err
		}
	}
	if streamKey == "" {
		return h.appendRecordLocked(record)
	}
	h.bufferStreamLocked(streamKey, record)
	h.ensureFlushTimerLocked()
	return nil
}

// Flush 立即刷写挂起的流式片段并落盘（对应 Python history.flush）。
func (h *History) Flush() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.streamTimer != nil {
		h.streamTimer.Stop()
		h.streamTimer = nil
	}
	return h.flushPendingLocked()
}

// Generation 返回当前记录代次（Load 后换新）。
func (h *History) Generation() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.generation
}

// BaseIndex 返回当前内存窗口起始下标。
func (h *History) BaseIndex() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.baseIndex
}

// NextIndex 返回下一条记录将分配的递增下标。
func (h *History) NextIndex() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.baseIndex + len(h.records)
}

func formatHistoryRecords(records []HistoryRecord, startIndex int) []map[string]any {
	out := make([]map[string]any, 0, len(records))
	for i, record := range records {
		items := make([]any, 0, len(record.Items))
		for _, item := range record.Items {
			entry := map[string]any{}
			if item.ItemType != "" {
				entry["item_type"] = item.ItemType
			}
			parts := make([]any, 0, len(item.Parts))
			for _, part := range item.Parts {
				partMap := map[string]any{"type": part.Type}
				if part.Text != "" {
					partMap["text"] = part.Text
				}
				if part.MIMEType != "" {
					partMap["mime_type"] = part.MIMEType
				}
				if part.ImageFile != "" {
					partMap["image_file"] = part.ImageFile
				}
				parts = append(parts, partMap)
			}
			entry["parts"] = parts
			if item.DisplayKind != "" {
				entry["display_kind"] = item.DisplayKind
			}
			if item.PlanEntries != nil {
				entry["plan_entries"] = item.PlanEntries
			}
			if item.ToolCall != nil {
				entry["tool_call"] = item.ToolCall
			}
			if item.ToolName != "" {
				entry["tool_name"] = item.ToolName
			}
			if item.Success != nil {
				entry["success"] = *item.Success
			}
			if item.Output != "" {
				entry["output"] = item.Output
			}
			logicalTurnID := ""
			if item.Meta != nil {
				logicalTurnID = stringValueOrEmpty(item.Meta["logical_turn_id"])
			}
			entry["logical_turn_id"] = logicalTurnID
			items = append(items, entry)
		}
		event := map[string]any{
			"index": startIndex + i,
			"id":    record.ID,
			"time":  record.Time,
			"kind":  record.Kind,
			"items": items,
		}
		if record.ScopeKey != "" {
			event["scope_key"] = record.ScopeKey
		}
		chatID := record.ChatID
		if chatID == "" {
			chatID = record.ReplyTo
		}
		if chatID != "" {
			event["chat_id"] = chatID
		}
		out = append(out, event)
	}
	return out
}

// SnapshotEvents 在同一锁快照下返回增量事件、边界游标与代次（对应 snapshot_events）。
func (h *History) SnapshotEvents(after int, clientGeneration string) (
	events []map[string]any, baseIndex int, nextIndex int, historyReset bool, generation string,
) {
	h.mu.Lock()
	defer h.mu.Unlock()
	baseIndex = h.baseIndex
	nextIndex = baseIndex + len(h.records)
	generation = h.generation
	generationMismatch := clientGeneration != "" && clientGeneration != generation
	historyReset = generationMismatch || after > nextIndex || (after > 0 && after < baseIndex)
	effectiveAfter := after
	if historyReset {
		effectiveAfter = 0
	}
	startOffset := effectiveAfter - baseIndex
	if startOffset < 0 {
		startOffset = 0
	}
	if startOffset > len(h.records) {
		startOffset = len(h.records)
	}
	sliced := append([]HistoryRecord(nil), h.records[startOffset:]...)
	startIndex := baseIndex + startOffset
	return formatHistoryRecords(sliced, startIndex), baseIndex, nextIndex, historyReset, generation
}

// Events 返回 after 之后的事件（不校验代次；对应 events）。
func (h *History) Events(after int) []map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	startOffset := after - h.baseIndex
	if startOffset < 0 {
		startOffset = 0
	}
	if startOffset > len(h.records) {
		startOffset = len(h.records)
	}
	sliced := append([]HistoryRecord(nil), h.records[startOffset:]...)
	return formatHistoryRecords(sliced, h.baseIndex+startOffset)
}
