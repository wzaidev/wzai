package context

// 本文件移植 src/maisaka/context/message_id_alias.py。
//
// 部分平台的消息 ID 很长（如 QQ 官方机器人约 100 字符），整段放进上下文会让
// 输入 token 成倍增加。这里把长 ID 显示为 `m` + 6 位小写 base32 哈希，
// 模型调用工具时再按当前聊天历史换回原始 ID。

import (
	"crypto/sha1"
	"encoding/base32"
	"strings"
)

const (
	// MaxPlainMessageIDLength 不超过该长度的 ID 原样显示。
	MaxPlainMessageIDLength = 12
	// AliasPrefix 是别名前缀。
	AliasPrefix = "m"
	// AliasHashLength 是别名哈希长度。
	AliasHashLength = 6
)

// ToDisplayMessageID 返回展示给模型的消息 ID：长 ID 缩短为稳定的哈希别名，短 ID 原样返回。
//
// 对应 Python 的 to_display_message_id。
func ToDisplayMessageID(messageID string) string {
	normalized := strings.TrimSpace(messageID)
	if len(normalized) <= MaxPlainMessageIDLength {
		return normalized
	}
	digest := sha1.Sum([]byte(normalized))
	encoded := strings.ToLower(base32.StdEncoding.EncodeToString(digest[:]))
	if len(encoded) > AliasHashLength {
		encoded = encoded[:AliasHashLength]
	}
	return AliasPrefix + encoded
}

// BuildAliasMap 按给定顺序建立 别名 -> 原始 ID 映射；别名冲突时先出现的优先。
//
// 调用方应按新到旧传入。
func BuildAliasMap(messageIDs []string) map[string]string {
	aliasMap := make(map[string]string)
	for _, raw := range messageIDs {
		messageID := strings.TrimSpace(raw)
		alias := ToDisplayMessageID(messageID)
		if alias == messageID {
			continue
		}
		if _, exists := aliasMap[alias]; !exists {
			aliasMap[alias] = messageID
		}
	}
	return aliasMap
}

// ExpandMessageIDAliases 递归地把工具参数里等于别名的字符串换回原始消息 ID。
//
// 对应 Python 的 expand_message_id_aliases。
func ExpandMessageIDAliases(value any, aliasMap map[string]string) any {
	if len(aliasMap) == 0 {
		return value
	}
	switch v := value.(type) {
	case string:
		if original, ok := aliasMap[strings.TrimSpace(v)]; ok {
			return original
		}
		return v
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			out[k] = ExpandMessageIDAliases(item, aliasMap)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = ExpandMessageIDAliases(item, aliasMap)
		}
		return out
	default:
		return value
	}
}
