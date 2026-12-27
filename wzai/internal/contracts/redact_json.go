package contracts

// 本文件实现**结构感知**的凭据脱敏：JSON 文本与 Go 值。
//
// 为什么不能直接对整段 JSON 文本跑 RedactSensitive：
//
//  1. **键名上下文会丢**：JSON 里的 "token":"abc" 因为引号/转义结构，
//     纯文本正则未必命中 ⇒ 凭据原样留在结果里 ✗；
//  2. **非字符串值被打码后会损坏 JSON**：`{"token":123}` 里的数字值
//     被换成**裸** [REDACTED] ⇒ 整个文档不再是合法 JSON ✗
//     （模型拿到的是垃圾，比明文还糟 ✗）。
//
// ⇒ 所以这里的做法是：**只替换字符串字段的值**，
// 键名、类型、层级、其它字面量逐字不动 ⇒ JSON 结构必然还在 ✓。
//
// 这条护栏是"统一脱敏闸门"（工具结果回灌给模型的那一个出口）的地基：
// 闸门必须保证"脱敏后的结果仍能被解析成 JSON" ✓。

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
)

// redactKeyProbe 是用来探测"键名是否敏感"的探针值。
//
// 为什么不直接查键名表（sensitiveAssignKeys）？
// ⇒ 那张表是**本包的私有实现** ⇒ 别的包再抄一份就会漂移 ✗
// ⇒ 这里改成"拿共享规则本身问一句"：把探针塞进 `{"<key>":"<probe>"}`，
// 共享规则说这个键敏感 ⇒ 探针被打码 ✓ ⇒ 键名就是敏感的 ✓。
const redactKeyProbe = "WZAI-REDACT-PROBE-9f3a2b7c"

// RedactSensitiveJSON 对 JSON 文本做脱敏，**保持 JSON 结构不变**。
//
// 口径：
//   - 是 JSON ⇒ 解析 → 只脱敏**字符串字段的值** → 重新序列化 ✓
//     （键名、层级、数字/布尔/null 一律不动 ✓）；
//   - 不是 JSON ⇒ 退回 RedactSensitive（普通文本口径 ✓）。
//
// ⚠️ 没有凭据时**逐字返回原文**（不重新格式化 ⇒ 不给模型制造噪音 ✓）。
func RedactSensitiveJSON(text string) string {
	if text == "" {
		return text
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || !json.Valid([]byte(trimmed)) {
		return RedactSensitive(text)
	}
	value, ok := decodeJSONDocument(trimmed)
	if !ok {
		return RedactSensitive(text)
	}
	redacted := RedactSensitiveValue(value)
	if reflect.DeepEqual(value, redacted) {
		// 没有凭据 ⇒ 逐字返回原文（连格式化都不动 ✓）。
		return text
	}
	out, ok := encodeJSONDocument(redacted)
	if !ok {
		// 理论上到不了这里（脱敏只改字符串值 ⇒ 必然可序列化 ✓）。
		return RedactSensitive(text)
	}
	return out
}

// RedactSensitiveValue 对 Go 值（map / slice / string）做脱敏，返回**新值**。
//
// 结构保持不变：
//   - 字符串值 ⇒ 内容被脱敏（键名敏感时整段打码 ✓）；
//   - 数字 / 布尔 / null ⇒ 原样保留（键名敏感时换成占位符字符串 ✓，
//     这样 JSON 仍然是合法 JSON ✓）；
//   - 键名、层级、数组顺序 ⇒ 一律不动 ✓。
func RedactSensitiveValue(value any) any {
	switch typed := value.(type) {
	case string:
		return RedactSensitive(typed)
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			out[key] = redactSensitiveMember(key, item)
		}
		return out
	case map[string]string:
		out := make(map[string]string, len(typed))
		for key, item := range typed {
			out[key] = redactSensitiveMemberText(key, item)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = RedactSensitiveValue(item)
		}
		return out
	case []string:
		out := make([]string, len(typed))
		for i, item := range typed {
			out[i] = RedactSensitive(item)
		}
		return out
	case json.RawMessage:
		return json.RawMessage(RedactSensitiveJSON(string(typed)))
	default:
		return value
	}
}

// redactSensitiveMember 脱敏对象里的**一个成员**（键名 + 值）。
//
// 键名敏感时：
//   - 字符串值 ⇒ 整段打码（这个值**就是**凭据 ⇒ 不留半截 ✓）；
//   - 复合值（对象/数组）⇒ 整段换成占位符（结构变了，但不含明文 ✓
//     —— 复合凭据（token 对象）没法只打码其中一半）；
//   - 数字/布尔/null ⇒ 换成占位符字符串（保证 JSON 仍然合法 ✓）。
func redactSensitiveMember(key string, item any) any {
	if isSensitiveKeyName(key) {
		switch typed := item.(type) {
		case string:
			return redactSensitiveMemberText(key, typed)
		case map[string]any, map[string]string, []any, []string, json.RawMessage:
			return RedactedPlaceholder
		default:
			return RedactedPlaceholder
		}
	}
	return RedactSensitiveValue(item)
}

// redactSensitiveMemberText 脱敏"某个键下的字符串值"。
//
// 两步：
//  1. **键名上下文**：把 `{"<key>":"<value>"}` 交给共享规则跑一遍 ⇒
//     键名敏感时整个值被打码 ✓（单看值是看不出来的 ⇒ 这一步不能省 ✗）；
//  2. **值自身**：再对值跑一遍普通文本口径 ⇒
//     值里夹带的凭据（"Authorization: Bearer …"）也打码 ✓。
func redactSensitiveMemberText(key, text string) string {
	out := text
	if key != "" {
		member := jsonMemberLiteral(key, mustJSONString(text))
		redacted := RedactSensitive(member)
		if raw, ok := extractJSONMemberRaw(redacted, key); ok {
			if decoded, err := decodeJSONString(raw); err == nil {
				out = decoded
			}
		}
	}
	return RedactSensitive(out)
}

// isSensitiveKeyName 判断键名是否敏感（**问共享规则本身** ✓ —— 不抄表）。
func isSensitiveKeyName(key string) bool {
	if strings.TrimSpace(key) == "" {
		return false
	}
	member := jsonMemberLiteral(key, mustJSONString(redactKeyProbe))
	return !strings.Contains(RedactSensitive(member), redactKeyProbe)
}

// jsonMemberLiteral 造一个 `{"<key>":<rawValue>}` 的 JSON 片段。
func jsonMemberLiteral(key, rawValue string) string {
	return "{" + mustJSONString(key) + ":" + rawValue + "}"
}

// mustJSONString 把字符串编码成 JSON 字符串字面量（失败时退化成空串）。
func mustJSONString(value string) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return `""`
	}
	return string(encoded)
}

// extractJSONMemberRaw 从 `{"<key>":…}` 里取出该成员**未经解析**的 JSON 片段。
func extractJSONMemberRaw(document, key string) (string, bool) {
	var members map[string]json.RawMessage
	if err := json.Unmarshal([]byte(document), &members); err != nil {
		return "", false
	}
	raw, ok := members[key]
	if !ok {
		return "", false
	}
	return string(raw), true
}

// decodeJSONString 解析一个 JSON 字符串字面量。
func decodeJSONString(literal string) (string, error) {
	var value string
	if err := json.Unmarshal([]byte(literal), &value); err != nil {
		return "", err
	}
	return value, nil
}

// decodeJSONDocument 解析 JSON 文档（数字保留原始字面量 ✓）。
func decodeJSONDocument(text string) (any, bool) {
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, false
	}
	return value, true
}

// encodeJSONDocument 序列化 JSON 文档（不转义 HTML ⇒ 代码/HTML 结果可读 ✓）。
func encodeJSONDocument(value any) (string, bool) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return "", false
	}
	return strings.TrimRight(buf.String(), "\n"), true
}
