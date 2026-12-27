// Package runtime Hook 参数模型构造辅助。
//
// 对应 Python 版 plugin_runtime/hook_schema_utils.py 与 hook_payloads.py 的
// 序列化辅助部分（Go 版统一使用 map[string]any 载荷）。
package runtime

// BuildObjectSchema 构造对象级 JSON Schema。
// properties 为字段定义映射；required 为必填字段名列表（空项剔除）。
func BuildObjectSchema(properties map[string]map[string]any, required []string) map[string]any {
	schema := map[string]any{
		"type":       "object",
		"properties": deepCopyMap2(properties),
	}
	normalizedRequired := []string{}
	for _, item := range required {
		s := trimSpace(item)
		if s != "" {
			normalizedRequired = append(normalizedRequired, s)
		}
	}
	if len(normalizedRequired) > 0 {
		schema["required"] = normalizedRequired
	}
	return schema
}

func deepCopyMap2(in map[string]map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range in {
		out[k] = deepCopyMap(v)
	}
	return out
}

// SerializeSessionMessage 把 core.MaiMessages 的传输字典转为 Hook 载荷。
// 对应 Python 版 hook_payloads.serialize_session_message。
func SerializeSessionMessage(message map[string]any) map[string]any {
	return deepCopyMap(message)
}

// DeserializeSessionMessage 从 Hook 载荷恢复消息字典；结构不合法时报错。
func DeserializeSessionMessage(raw any) (map[string]any, error) {
	if raw == nil {
		return nil, errInvalidMessage
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, errInvalidMessage
	}
	return m, nil
}

var errInvalidMessage = fmtError("Hook 返回的 `message` 必须是字典")

// SerializeToolCalls 把工具调用列表序列化为 Hook 载荷。
// 对应 Python 版 hook_payloads.serialize_tool_calls：
// {"id", "function": {"name", "arguments"}, "extra_content"?}。
func SerializeToolCalls(toolCalls []ToolCallPayload) []map[string]any {
	if len(toolCalls) == 0 {
		return []map[string]any{}
	}
	out := make([]map[string]any, 0, len(toolCalls))
	for _, tc := range toolCalls {
		item := map[string]any{
			"id": tc.CallID,
			"function": map[string]any{
				"name":      tc.FuncName,
				"arguments": deepCopyMap(tc.Args),
			},
		}
		if tc.ExtraContent != nil {
			item["extra_content"] = deepCopyMap(tc.ExtraContent)
		}
		out = append(out, item)
	}
	return out
}

// ToolCallPayload 是工具调用的传输结构。
type ToolCallPayload struct {
	CallID       string
	FuncName     string
	Args         map[string]any
	ExtraContent map[string]any
}

// DeserializeToolCalls 从 Hook 载荷恢复工具调用列表。
func DeserializeToolCalls(raw any) ([]ToolCallPayload, error) {
	if raw == nil {
		return []ToolCallPayload{}, nil
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, fmtError("Hook 返回的 `tool_calls` 必须是列表")
	}
	if len(list) == 0 {
		return []ToolCallPayload{}, nil
	}
	out := make([]ToolCallPayload, 0, len(list))
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, fmtError("Hook 返回的工具调用项必须是字典")
		}
		var funcName string
		var arguments any
		if fnInfo, ok := m["function"].(map[string]any); ok {
			funcName, _ = fnInfo["name"].(string)
			arguments = fnInfo["arguments"]
		} else {
			funcName, _ = m["name"].(string)
			arguments = m["arguments"]
		}
		callID := ""
		if v, ok := m["id"].(string); ok {
			callID = v
		} else if v, ok := m["call_id"].(string); ok {
			callID = v
		}
		if callID == "" || funcName == "" {
			return nil, fmtError("Hook 返回的工具调用缺少 `id` 或函数名称")
		}
		args, _ := arguments.(map[string]any)
		if args == nil {
			args = map[string]any{}
		}
		extra, _ := m["extra_content"].(map[string]any)
		out = append(out, ToolCallPayload{CallID: callID, FuncName: funcName, Args: args, ExtraContent: extra})
	}
	return out, nil
}

// ValidateHookPayloadSchema 按对象级 Schema 校验载荷：
// 只检查 required 字段存在与顶层类型（与 Runner 侧的轻量校验一致）。
func ValidateHookPayloadSchema(payload map[string]any, schema map[string]any) error {
	if len(schema) == 0 {
		return nil
	}
	required, _ := schema["required"].([]any)
	for _, r := range required {
		name, ok := r.(string)
		if !ok {
			continue
		}
		if _, exists := payload[name]; !exists {
			return fmtError("Hook 载荷缺少必填字段: " + name)
		}
	}
	return nil
}

type stringError string

func (e stringError) Error() string { return string(e) }

func fmtError(msg string) error { return stringError(msg) }
