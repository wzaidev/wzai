package context

// 本文件移植 src/maisaka/context/usage.py。
//
// 按提示词分段测量文本占用，供监控面板展示上下文构成。
// 只统计可测量的字符数与条目数；图片分段不计入字符统计。

import (
	"encoding/json"
)

// 分段 key。
const (
	SectionSystemPrompt  = "system_prompt"
	SectionMessages      = "messages"
	SectionInstantNotice = "instant_notice"
	SectionMCPTools      = "mcp_tools"
	SectionBuiltinTools  = "builtin_tools"
	SectionPluginTools   = "plugin_tools"
	SectionOtherTools    = "other_tools"
)

// SectionOrder 是分段展示顺序，与前端面板的行顺序保持一致。
var SectionOrder = []string{
	SectionSystemPrompt,
	SectionMessages,
	SectionInstantNotice,
	SectionMCPTools,
	SectionBuiltinTools,
	SectionPluginTools,
	SectionOtherTools,
}

var toolSectionByProviderType = map[string]string{
	"builtin": SectionBuiltinTools,
	"mcp":     SectionMCPTools,
	"plugin":  SectionPluginTools,
}

// SectionUsage 是单个提示词分段的字符占用，对应 ContextSectionUsage。
type SectionUsage struct {
	Key   string `json:"key"`
	Chars int    `json:"chars"`
	Count int    `json:"count"`
}

// ToolDefinition 是工具定义的最小投影，用于测量。
type ToolDefinition struct {
	Name         string
	Description  string
	Parameters   map[string]any
	ProviderType string
}

// MeasureToolDefinitionChars 测量单个工具定义实际发送给模型的字符数。
//
// 对应 Python 的 measure_tool_definition_chars。
func MeasureToolDefinitionChars(def ToolDefinition) int {
	schema := map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":        def.Name,
			"description": def.Description,
			"parameters":  def.Parameters,
		},
	}
	b, err := json.Marshal(schema)
	if err != nil {
		return 0
	}
	return len(b)
}

// MeasureItemChars 测量单个上下文 Item 的可见文本字符数。
//
// 对应 Python 的 measure_item_chars。
func MeasureItemChars(item Item) int {
	chars := len(item.Text())
	if item.ToolCall != nil {
		// 工具调用参数同样会进入请求。
		chars += len(item.ToolCall.FuncName)
		if args, err := json.Marshal(item.ToolCall.Args); err == nil {
			chars += len(args)
		}
	}
	return chars
}

// MeasureRequestSections 测量一次模型请求的提示词分段占用。
//
// items 最终发送给模型（系统提示词位于首位）；historyItemCount 是紧随系统提示词
// 之后属于历史上下文的消息条数。
func MeasureRequestSections(items []Item, historyItemCount int, toolDefs []ToolDefinition) []SectionUsage {
	type accum struct{ chars, count int }
	sections := make(map[string]*accum)
	accumulate := func(key string, chars, count int) {
		if chars <= 0 && count <= 0 {
			return
		}
		entry, ok := sections[key]
		if !ok {
			entry = &accum{}
			sections[key] = entry
		}
		entry.chars += chars
		entry.count += count
	}

	systemItemCount := 0
	if len(items) > 0 && items[0].Role == RoleSystem {
		systemItemCount = 1
	}
	for i := 0; i < systemItemCount; i++ {
		accumulate(SectionSystemPrompt, MeasureItemChars(items[i]), 1)
	}

	availableHistory := len(items) - systemItemCount
	resolvedHistory := minInt(maxInt(historyItemCount, 0), availableHistory)
	for i := systemItemCount; i < systemItemCount+resolvedHistory; i++ {
		accumulate(SectionMessages, MeasureItemChars(items[i]), 1)
	}
	for i := systemItemCount + resolvedHistory; i < len(items); i++ {
		accumulate(SectionInstantNotice, MeasureItemChars(items[i]), 1)
	}

	for _, def := range toolDefs {
		sectionKey, ok := toolSectionByProviderType[def.ProviderType]
		if !ok {
			sectionKey = SectionOtherTools
		}
		accumulate(sectionKey, MeasureToolDefinitionChars(def), 1)
	}

	out := make([]SectionUsage, 0, len(SectionOrder))
	for _, key := range SectionOrder {
		entry, ok := sections[key]
		if !ok {
			continue
		}
		if entry.chars > 0 || entry.count > 0 {
			out = append(out, SectionUsage{Key: key, Chars: entry.chars, Count: entry.count})
		}
	}
	return out
}
