package maisaka

// 本文件实现"工具结果回灌给模型"的那**一个出口**上的**统一脱敏闸门**。
//
// 为什么要有统一闸门（而不是"每条工具路径各写一次"）：
//   - 现状：每加一条工具路径就得手写一次脱敏 ⇒ **迟早再漏** ✗；
//   - 凭据一旦进入模型上下文，就会被写进日志、记忆、工具结果，
//     甚至被模型原样回给用户 ✗ ⇒ 漏一次就是一次真实外泄 ✗。
//
// 闸门落在哪儿：
//   - 所有工具结果（内置工具 / 电脑沙盒 / MCP / 延迟工具）在回灌前
//     都会过 executeBuiltinTool ⇒ 它内部统一调用 TruncateToolOutput ⇒
//     **截断与脱敏落在同一个出口** ✓（接线见 tool_output_limit.go ✓
//     —— 本文件只提供脱敏实现）。
//
// ⚠️ **最要紧的技术点：脱敏会不会破坏工具结果的 JSON 结构？**
//   - 工具结果里 JSON 很常见（结构化结果被原样回灌给模型）✗；
//   - 如果做"整段文本替换"，数字值会被换成**裸** [REDACTED]
//     ⇒ 整个文档不再是合法 JSON ⇒ 模型拿到的是垃圾（比明文还糟）✗；
//   - ⇒ 所以闸门走共享层的**结构感知**口径
//     （contracts.RedactSensitiveJSON ✓）：**只脱敏字符串字段的值** ✓
//     ⇒ 键名、层级、数字/布尔/null 一律不动 ⇒ JSON 必然仍可解析 ✓。
//
// ⚠️ 顺序：**先脱敏、后截断** ✓ ——
//   反过来的话，截断可能把凭据切成半截（"Bearer eyJ…" 被截成 "Bearer eyJ"）
//   ⇒ 半截凭据匹配不上脱敏规则 ⇒ 反而漏出去 ✗。

import (
	"github.com/maibot/maibot/internal/contracts"
)

// RedactToolResult 对"回灌给模型的工具结果"统一脱敏。
//
// 口径（转发到共享层 contracts.RedactSensitiveJSON ✓ —— 规则只有一份 ✓）：
//   - 是 JSON ⇒ 只打码**字符串字段的值** ⇒ JSON 结构不变 ✓；
//   - 不是 JSON ⇒ 普通文本口径 ✓；
//   - 没有凭据 ⇒ 逐字返回原文 ✓（不制造噪音 ✓）。
func RedactToolResult(text string) string {
	return contracts.RedactSensitiveJSON(text)
}
