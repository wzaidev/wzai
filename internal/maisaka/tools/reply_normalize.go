package tools

import (
	"encoding/json"
	"fmt"
)

// unwrapReplyArguments 解包 reply 工具被重复包裹的 arguments 字段。
func unwrapReplyArguments(wrapped string) (map[string]any, string) {
	var parsed map[string]any
	if err := json.Unmarshal([]byte(wrapped), &parsed); err != nil {
		return nil, fmt.Sprintf("reply 工具参数结构错误：顶层 `arguments` 不是有效的 JSON 对象：%s。", err.Error())
	}
	if parsed == nil {
		return nil, "reply 工具参数结构错误：顶层 `arguments` 必须解析为 JSON 对象。"
	}
	return parsed, ""
}
