package tools

// tool_call 的调用前参数校验。
//
// 对齐 Hermes tools/tool_search_validation.py 的关键口径：
//   - schema 缺失 / 外部 $ref ⇒ fail open（不能把校验器故障变成拒绝调用）；
//   - required 缺失 / 类型错误 / enum、const / nullable / items / additionalProperties=false
//     ⇒ 在真正打到 MCP 或插件前拦截，给出可修正的错误；
//   - 不做格式校验，也不猜测 HTTP 形态；模型拿到的 schema 是什么就校验什么。
//
// deferred 工具是“盲调用”：模型只有 tool_search 结果里的摘要，缺参或错型时
// 第三方的 opaque error 很容易让便宜模型反复重试。本地先拦能省一轮真实调用。

import (
	"fmt"
	"math"
	"reflect"
	"sort"
	"strings"
)

// externalRefLimit 只用于防御极端深层 schema；正常工具 schema 远小于此。
const externalRefLimit = 256

// ValidateDeferredCallArguments 校验 tool_call 的参数。
// 返回 error 表示调用应被拒绝；返回 nil 表示可以派发。
func ValidateDeferredCallArguments(spec Spec, arguments map[string]any) error {
	if strings.TrimSpace(spec.Name) == "" {
		return nil
	}
	schema := spec.Parameters
	if len(schema) == 0 || !isSchemaObject(schema) {
		// 声明期已保证 schema 形状；这里是防御坏来源，保持 fail open。
		return nil
	}
	if hasExternalRef(schema, 0) {
		return nil
	}
	return validateValue(schema, "arguments", arguments, nil)
}

// validateValue 按 schema 校验一个值。path 只用于错误定位。
func validateValue(schema map[string]any, path string, value any, stack []map[string]any) error {
	for _, visited := range stack {
		if reflect.ValueOf(visited).Pointer() == reflect.ValueOf(schema).Pointer() {
			// 循环引用不应递归爆栈；声明期 ValidateSpec 不接受这种复杂形态，
			// 这里保持 fail open，交由下游判定。
			return nil
		}
	}
	stack = append(stack, schema)

	if err := validateSchemaLiteral(schema, path, value); err != nil {
		return err
	}

	types, ok := schemaTypes(schema)
	if ok && !typeAllowed(types, value) {
		return fmt.Errorf("%s 应为 %s，实际为 %s", path, strings.Join(types, "|"), valueKind(value))
	}

	// 常见结构化约束；整数边界对 JSON number 做精确判断。
	if min, ok := numberConstraint(schema, "minimum"); ok {
		if num, ok := numericValue(value); ok && num < min {
			return fmt.Errorf("%s 不能小于 %v，实际为 %v", path, min, value)
		}
	}
	if max, ok := numberConstraint(schema, "maximum"); ok {
		if num, ok := numericValue(value); ok && num > max {
			return fmt.Errorf("%s 不能大于 %v，实际为 %v", path, max, value)
		}
	}

	items, hasItems := schema["items"].(map[string]any)
	if hasItems {
		list, ok := value.([]any)
		if ok {
			for index, item := range list {
				if err := validateValue(items, fmt.Sprintf("%s[%d]", path, index), item, stack); err != nil {
					return err
				}
			}
		}
	}

	props, hasProps := schema["properties"].(map[string]any)
	if hasProps {
		obj, ok := value.(map[string]any)
		if ok {
			allowed := make(map[string]struct{}, len(props))
			for name := range props {
				allowed[name] = struct{}{}
			}
			if allowAdditional, ok := schema["additionalProperties"].(bool); ok && !allowAdditional {
				for name := range obj {
					if _, allowed := allowed[name]; !allowed {
						return fmt.Errorf("%s 含未知参数 %q（schema additionalProperties=false）", path, name)
					}
				}
			}
			for _, name := range sortedSchemaProperties(props) {
				if raw, exists := obj[name]; exists {
					if propSchema, ok := props[name].(map[string]any); ok {
						if err := validateValue(propSchema, path+"."+name, raw, stack); err != nil {
							return err
						}
					}
				}
			}
		}
	}

	if nestedRequired, ok := schemaRequired(schema); ok && len(nestedRequired) > 0 {
		obj, isObject := value.(map[string]any)
		if isObject {
			missing := make([]string, 0, len(nestedRequired))
			for _, name := range nestedRequired {
				if _, exists := obj[name]; !exists {
					missing = append(missing, name)
				}
			}
			if len(missing) > 0 {
				return fmt.Errorf("%s 缺少必填参数: %s", path, strings.Join(missing, ", "))
			}
		}
	}
	return nil
}

// validateSchemaLiteral 处理 const / enum；不校验 default/example 等非约束字段。
func validateSchemaLiteral(schema map[string]any, path string, value any) error {
	if constant, ok := schema["const"]; ok {
		if !reflect.DeepEqual(constant, value) {
			return fmt.Errorf("%s 必须为 %v，实际为 %v", path, constant, value)
		}
		return nil
	}
	if enum, ok := schema["enum"].([]any); ok && len(enum) > 0 {
		for _, candidate := range enum {
			if reflect.DeepEqual(candidate, value) {
				return nil
			}
		}
		return fmt.Errorf("%s 必须是 enum 中的一个值，实际为 %v", path, value)
	}
	return nil
}

// schemaRequired 解析 required；兼容 []string 与 JSON 解码出来的 []any。
func schemaRequired(schema map[string]any) ([]string, bool) {
	switch raw := schema["required"].(type) {
	case []string:
		return raw, true
	case []any:
		out := make([]string, 0, len(raw))
		for _, item := range raw {
			if name, ok := item.(string); ok {
				out = append(out, name)
			}
		}
		return out, true
	default:
		return nil, false
	}
}

// schemaTypes 支持 string 或 []string，并把 OpenAPI nullable=true 展开成 null 类型。
func schemaTypes(schema map[string]any) ([]string, bool) {
	nullable := false
	if raw, ok := schema["nullable"].(bool); ok && raw {
		nullable = true
	}
	normalize := func(types []string) ([]string, bool) {
		if nullable {
			for _, kind := range types {
				if kind == "null" {
					return types, true
				}
			}
			types = append(types, "null")
		}
		return types, true
	}
	switch raw := schema["type"].(type) {
	case string:
		return normalize([]string{strings.TrimSpace(raw)})
	case []string:
		return normalize(append([]string(nil), raw...))
	case []any:
		types := make([]string, 0, len(raw))
		for _, item := range raw {
			if kind, ok := item.(string); ok {
				types = append(types, strings.TrimSpace(kind))
			}
		}
		return normalize(types)
	default:
		if nullable {
			return []string{"null"}, true
		}
		return nil, false
	}
}

// typeAllowed 只做结构类型判断；不隐式转换字符串数字，避免与下游真实类型不一致。
func typeAllowed(types []string, value any) bool {
	for _, kind := range types {
		if kind == "" {
			continue
		}
		if kind == "null" && value == nil {
			return true
		}
		if value == nil {
			continue
		}
		switch kind {
		case "string":
			if _, ok := value.(string); ok {
				return true
			}
		case "number":
			if _, ok := numericValue(value); ok {
				return true
			}
		case "integer":
			if num, ok := numericValue(value); ok && num == math.Trunc(num) {
				return true
			}
		case "boolean":
			if _, ok := value.(bool); ok {
				return true
			}
		case "array":
			if _, ok := value.([]any); ok {
				return true
			}
		case "object":
			if _, ok := value.(map[string]any); ok {
				return true
			}
		}
	}
	return false
}

// valueKind 只用于错误提示。
func valueKind(value any) string {
	if value == nil {
		return "null"
	}
	switch value.(type) {
	case string:
		return "string"
	case bool:
		return "boolean"
	case int, int32, int64, float32, float64:
		return "number"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	default:
		return reflect.TypeOf(value).String()
	}
}

// numericValue 支持编码层可能出现的整数类型与 JSON number（float64）。
func numericValue(value any) (float64, bool) {
	switch num := value.(type) {
	case int:
		return float64(num), true
	case int32:
		return float64(num), true
	case int64:
		return float64(num), true
	case float32:
		return float64(num), true
	case float64:
		return num, true
	default:
		return 0, false
	}
}

// numberConstraint 读取 minimum / maximum。
func numberConstraint(schema map[string]any, key string) (float64, bool) {
	switch raw := schema[key].(type) {
	case int:
		return float64(raw), true
	case int32:
		return float64(raw), true
	case int64:
		return float64(raw), true
	case float32:
		return float64(raw), true
	case float64:
		return raw, true
	default:
		return 0, false
	}
}

// sortedSchemaProperties 保证嵌套校验顺序稳定，方便测试与错误排障。
func sortedSchemaProperties(props map[string]any) []string {
	names := make([]string, 0, len(props))
	for name := range props {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// hasExternalRef 遇到非本地 $ref 时 fail open，绝不把 tool_call 变成隐式取 schema。
func hasExternalRef(node any, depth int) bool {
	if depth >= externalRefLimit {
		return false
	}
	switch typed := node.(type) {
	case []any:
		for _, item := range typed {
			if hasExternalRef(item, depth+1) {
				return true
			}
		}
	case map[string]any:
		for key, value := range typed {
			if key == "$ref" {
				if ref, ok := value.(string); ok && !strings.HasPrefix(ref, "#") {
					return true
				}
				continue
			}
			if hasExternalRef(value, depth+1) {
				return true
			}
		}
	}
	return false
}

// isSchemaObject 只要求“像参数 schema”；类型缺失/畸形保持 fail open。
func isSchemaObject(schema map[string]any) bool {
	switch raw := schema["type"].(type) {
	case string:
		return strings.TrimSpace(raw) == "object"
	case []string:
		for _, kind := range raw {
			if strings.TrimSpace(kind) == "object" {
				return true
			}
		}
	case []any:
		for _, item := range raw {
			if kind, ok := item.(string); ok && strings.TrimSpace(kind) == "object" {
				return true
			}
		}
	}
	// 没写 type 但有 properties 的旧 schema 也按参数对象处理。
	_, hasProps := schema["properties"]
	return hasProps
}
