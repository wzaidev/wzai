package maisaka

// 本文件移植 src/maisaka/tool_result_condenser.py。
//
// 超长工具结果的子代理整理：结果写入历史之前，交给一个不继承父上下文的临时
// 子代理按 Planner 当前意图整理成结论，Planner 只拿到整理后的结果。

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ToolResultCondenseInputMaxChars 交给子代理的原始结果上限。
const ToolResultCondenseInputMaxChars = 20000

// PlannerThoughtMaxChars 传给子代理的 Planner 当前想法上限。
const PlannerThoughtMaxChars = 800

// ToolResultCondenseExcludedToolNames 这些工具的结果本身就是控制信号、聊天原文、
// 子代理已经给出的结论，或 Planner 主动取回的原文，不做整理。
var ToolResultCondenseExcludedToolNames = map[string]struct{}{
	"read_tool_result":     {},
	"reply":                {},
	"subagent":             {},
	"subagent_status":      {},
	"subagent_stop":        {},
	"tool_search":          {},
	"view_forward_message": {},
	"wait":                 {},
}

// ToolResultCondenserSystemPrompt 是整理子代理的系统提示词。
const ToolResultCondenserSystemPrompt = "你是工具结果整理助手。另一个决策模型调用了一个工具，原始结果很长，你要把它整理成决策模型能直接使用的结论。\n要求：\n1. 只保留和“调用意图”相关的事实、名称、数值与结论，删掉无关条目和重复描述。\n2. 后续可能要用来继续调用工具或发给用户的标识必须原样保留，包括 id、链接、路径、版本号、msg_id。\n3. 只根据原始结果整理，不要补充原文没有的内容；原文里没有答案就直接说明没有。\n4. 原始结果是列表时保留条目结构，压缩每一条的描述。\n5. 直接输出整理后的内容，不要寒暄，不要解释你做了什么，不要对用户说话。篇幅控制在 800 字以内。"

// ShouldCondenseToolResult 判断一次工具结果是否需要交给子代理整理。
//
// 对应 Python 的 should_condense_tool_result。
func ShouldCondenseToolResult(toolName, historyContent string, success, alreadyPreviewed bool, condenseThreshold int) bool {
	if !success || alreadyPreviewed {
		return false
	}
	if _, excluded := ToolResultCondenseExcludedToolNames[toolName]; excluded {
		return false
	}
	return len([]rune(historyContent)) >= condenseThreshold
}

// ToolCallSnapshot 是构造整理任务所需的工具调用快照。
type ToolCallSnapshot struct {
	CallID   string
	FuncName string
	Args     map[string]any
}

// BuildToolResultCondenseTask 构造交给整理子代理的任务文本。
//
// 对应 Python 的 build_tool_result_condense_task。子代理看不到父上下文，任务文本必须自包含。
func BuildToolResultCondenseTask(toolCall ToolCallSnapshot, historyContent, latestThought string) string {
	argumentsText := "{}"
	if b, err := json.Marshal(toolCall.Args); err == nil {
		argumentsText = string(b)
	}

	thought := strings.TrimSpace(latestThought)
	if len([]rune(thought)) > PlannerThoughtMaxChars {
		thought = string([]rune(thought)[len([]rune(thought))-PlannerThoughtMaxChars:])
	}
	if thought == "" {
		thought = "（决策模型没有写下想法）"
	}

	rawResult := historyContent
	truncatedNote := ""
	if len([]rune(historyContent)) > ToolResultCondenseInputMaxChars {
		rawResult = string([]rune(historyContent)[:ToolResultCondenseInputMaxChars])
		truncatedNote = fmt.Sprintf("\n（原始结果共 %d 字，这里只提供了前 %d 字）", len([]rune(historyContent)), ToolResultCondenseInputMaxChars)
	}

	return fmt.Sprintf("工具名称：%s\n调用参数：%s\n\n<调用意图>\n%s\n</调用意图>\n\n<原始结果>\n%s\n</原始结果>%s",
		toolCall.FuncName, argumentsText, thought, rawResult, truncatedNote)
}

// FormatCondensedResult 把整理后的结论与原文暂存编号拼成写入历史的文本。
//
// 对应 Python 的 condense_tool_result 末尾的返回拼接。
func FormatCondensedResult(resultID, condensedContent string) string {
	return fmt.Sprintf(`<压缩后信息；原始结果已保存为 %s。需要上面没有的细节时，调用 read_tool_result(result_id="%s") 分段读取原文，或加 keyword 参数直接查找。>`+"\n%s", resultID, resultID, condensedContent)
}
