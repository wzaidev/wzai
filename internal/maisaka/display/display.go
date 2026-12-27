// Package display 移植 src/maisaka/display，提供展示辅助工具。
//
// 对应 Python 文件：
//   - display_utils.py：token 数量格式化、工具调用展示规范化
//   - stage_status_board.py：阶段状态广播
//   - preview_path_utils.py：预览路径工具
package display

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

// FormatTokenCount 格式化 token 数量展示文本。
//
// 对应 Python 的 format_token_count。
func FormatTokenCount(tokenCount int) string {
	if tokenCount >= 10000 {
		return fmt.Sprintf("%.1fk", float64(tokenCount)/1000)
	}
	return fmt.Sprintf("%d", tokenCount)
}

// RequestPanelStyle 返回不同请求类型对应的标题与边框颜色。
//
// 对应 Python 的 get_request_panel_style。
func RequestPanelStyle(requestKind string) (title, color string) {
	normalized := strings.ToLower(strings.TrimSpace(requestKind))
	if normalized == "" {
		normalized = "planner"
	}
	style, ok := requestPanelStyleMap[normalized]
	if !ok {
		return requestPanelStyleDefault[0], requestPanelStyleDefault[1]
	}
	return style[0], style[1]
}

var requestPanelStyleMap = map[string][2]string{
	"planner":                {"MaiSaka 大模型请求 - 对话单步", "green"},
	"replyer":                {"MaiSaka 回复器 Prompt", "bright_yellow"},
	"emotion":                {"MaiSaka Emotion Tool Prompt", "bright_cyan"},
	"expression_selector":    {"MaiSaka 表达选择子代理 Prompt", "bright_yellow"},
	"expression_learner":     {"MaiSaka 表达学习上下文", "bright_green"},
	"jargon_learner":         {"MaiSaka 黑话学习上下文", "bright_cyan"},
	"jargon_learning_update": {"MaiSaka 黑话含义推断 Prompt", "bright_cyan"},
	"context_compaction":     {"MaiSaka 上下文压缩 Prompt", "bright_magenta"},
	"sub_agent":              {"MaiSaka 大模型请求 - 子代理", "bright_blue"},
}

var requestPanelStyleDefault = [2]string{"MaiSaka 大模型请求 - 对话单步", "cyan"}

// ToolCallDisplay 是工具调用的展示结构。
type ToolCallDisplay struct {
	ID           string
	Name         string
	Arguments    any
	Source       string
	SourceLabel  string
	ExtraContent map[string]any
}

// FormatToolCallForDisplay 将工具调用规范化为统一展示结构。
//
// 对应 Python 的 format_tool_call_for_display（dict 分支）。
func FormatToolCallForDisplay(toolCall map[string]any) ToolCallDisplay {
	functionInfo, _ := toolCall["function"].(map[string]any)
	var name string
	var arguments any
	if functionInfo != nil {
		name, _ = functionInfo["name"].(string)
		arguments = functionInfo["arguments"]
		if arguments == nil {
			arguments = toolCall["arguments"]
		}
	} else {
		name, _ = toolCall["name"].(string)
		arguments = toolCall["arguments"]
	}
	if name == "" {
		name = "unknown"
	}
	id, _ := toolCall["id"].(string)
	if id == "" {
		id, _ = toolCall["call_id"].(string)
	}
	return ToolCallDisplay{
		ID:        id,
		Name:      name,
		Arguments: arguments,
	}
}

// BuildToolCallSummaryLines 构建工具调用摘要文本。
//
// 对应 Python 的 build_tool_call_summary_lines。
func BuildToolCallSummaryLines(toolCalls []map[string]any) []string {
	lines := make([]string, 0, len(toolCalls))
	for _, tc := range toolCalls {
		display := FormatToolCallForDisplay(tc)
		name := strings.TrimSpace(display.Name)
		if name == "" {
			name = "unknown"
		}
		args := display.Arguments
		if m, ok := args.(map[string]any); ok && len(m) > 0 {
			lines = append(lines, fmt.Sprintf("- %s: %v", name, args))
		} else {
			lines = append(lines, fmt.Sprintf("- %s", name))
		}
	}
	return lines
}

// ---- stage_status_board ----

// StageEntry 是一个会话的阶段状态。
type StageEntry struct {
	SessionID      string   `json:"session_id"`
	SessionName    string   `json:"session_name"`
	Stage          string   `json:"stage"`
	Detail         string   `json:"detail"`
	RoundText      string   `json:"round_text"`
	AgentState     string   `json:"agent_state"`
	WaitUntil      *float64 `json:"wait_until,omitempty"`
	StageStartedAt float64  `json:"stage_started_at"`
	UpdatedAt      float64  `json:"updated_at"`
	Timestamp      float64  `json:"timestamp"`
}

// StageStatusBoard 维护 Maisaka 阶段状态，对应 MaisakaStageStatusBoard。
type StageStatusBoard struct {
	mu      sync.Mutex
	entries map[string]StageEntry
}

// NewStageStatusBoard 创建状态板。
func NewStageStatusBoard() *StageStatusBoard {
	return &StageStatusBoard{entries: make(map[string]StageEntry)}
}

// Update 更新一个会话的阶段状态。
func (b *StageStatusBoard) Update(sessionID, sessionName, stage, detail, roundText, agentState string, waitUntil *float64) {
	now := float64(time.Now().UnixNano()) / 1e9
	b.mu.Lock()
	defer b.mu.Unlock()
	current, ok := b.entries[sessionID]
	stageStartedAt := now
	if ok && strings.TrimSpace(current.Stage) == strings.TrimSpace(stage) {
		stageStartedAt = current.StageStartedAt
	}
	b.entries[sessionID] = StageEntry{
		SessionID:      sessionID,
		SessionName:    sessionName,
		Stage:          stage,
		Detail:         detail,
		RoundText:      roundText,
		AgentState:     agentState,
		WaitUntil:      waitUntil,
		StageStartedAt: stageStartedAt,
		UpdatedAt:      now,
		Timestamp:      now,
	}
}

// Remove 移除一个会话的阶段状态。
func (b *StageStatusBoard) Remove(sessionID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.entries, sessionID)
}

// Snapshot 返回当前所有聊天流的阶段状态快照。
func (b *StageStatusBoard) Snapshot() []StageEntry {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]StageEntry, 0, len(b.entries))
	for _, entry := range b.entries {
		out = append(out, entry)
	}
	return out
}
