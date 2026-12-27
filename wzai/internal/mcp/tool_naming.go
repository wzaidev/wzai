package mcp

// 本文件实现 MCP 工具的"冲突兜底可达名"。
//
// 背景：裸名口径（同名先到先得）与 MaiBot 参考实现一致
// （reference/MaiBot/src/mcp_module/manager.py:249 用 setdefault），
// 但副作用是**后注册的同名工具在裸名通道上完全不可达** ——
// "工具明明存在却调不动"很容易被误判成模型的问题（HANDOVER §102 记的就是这件事）。
//
// 本实现**不整体切换**到 Hermes 的 mcp__<server>__<tool> 口径
// （那是 hermes-agent 的约定，不是 MaiBot 的）：裸名仍然归第一个服务器，
// 只有**冲突时**才给后来的同名工具生成一个带服务器前缀的可达名，
// 这样两个同名工具都能被模型看到、都能被调到。

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
)

const (
	// MaxToolNameLength 是 provider 侧函数名的长度上限。
	//
	// OpenAI 兼容的 provider 会用 ^[a-zA-Z0-9_-]{1,64}$ 校验函数名，
	// 名字超长会让**整个请求**被 400 掉（不是只丢这一个工具）。
	MaxToolNameLength = 64

	// ToolNameHashLength 是超长时追加的哈希后缀长度。
	ToolNameHashLength = 8
)

// invalidToolNameCharRe 匹配函数名里不允许出现的字符。
//
// 保留 [A-Za-z0-9_-]：这正是 provider 侧函数名校验正则
// ^[a-zA-Z0-9_-]{1,64}$ 允许的字符集，多余的（空格、点、冒号……）换成下划线。
var invalidToolNameCharRe = regexp.MustCompile(`[^A-Za-z0-9_-]`)

// sanitizeToolNameComponent 把名字片段里的非法字符换成下划线。
//
// 连字符保留（provider 允许），这样服务器名 "my-server" 的兜底名
// 仍然是可读的 "my-server__tool"。
func sanitizeToolNameComponent(value string) string {
	return invalidToolNameCharRe.ReplaceAllString(value, "_")
}

// BuildPrefixedToolName 生成 "<server>__<tool>" 形式的冲突兜底可达名。
//
// 为什么不用 Hermes 的 "mcp__<server>__<tool>"：
//   - 那是 hermes-agent 的**口径**，本轮明确不整体切换；用同一个前缀会让
//     "兜底别名"与"Hermes 口径"混为一谈，将来真要切口径时两者会撞车；
//   - 兜底名的唯一职责是**消歧**，"<server>__<tool>" 已经说清了来源服务器，
//     而且更短 —— 给 64 字符上限留出更多空间给工具名本身。
//
// 超长时按 Hermes 的做法截断并追加 sha256 前 8 位（**确定性**）：
// 同样的输入永远得到同样的名字，重连/热切换后名字不变（prompt 缓存不破）。
func BuildPrefixedToolName(serverName, toolName string) string {
	full := sanitizeToolNameComponent(serverName) + "__" + sanitizeToolNameComponent(toolName)
	if len(full) <= MaxToolNameLength {
		return full
	}
	suffix := "_" + toolNameHash(full)[:ToolNameHashLength]
	// full 已经过字符清洗，是纯 ASCII，按字节截断不会切坏多字节字符。
	return full[:MaxToolNameLength-len(suffix)] + suffix
}

// toolNameHash 返回字符串的 sha256 十六进制摘要。
func toolNameHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}
