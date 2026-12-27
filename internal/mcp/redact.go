package mcp

// MCP 侧的脱敏出口。
//
// ⚠️ **实现住在共享层**（internal/contracts ✓）：脱敏是横切关注点，
// MCP / platformio / 投递层 / 回灌闸门共用**同一张映射表** ✓ ——
// 两份迟早漂移 ✗ ⇒ 这里只保留一个转发口 ✓。
//
// 为什么 MCP 仍然需要一个薄封装：
//   - MCP 的错误/成功两条出口都要脱敏 ⇒ 名字统一成 RedactSecrets，
//     调用点一眼能看出"这里出库前打过码" ✓；
//   - RedactedPlaceholder 继续导出（既有调用点与测试都用到 ✓）。

import (
	"github.com/maibot/maibot/internal/contracts"
)

// RedactedPlaceholder 是被抹掉的凭据所用的占位文本。
const RedactedPlaceholder = contracts.RedactedPlaceholder

// RedactSecrets 把文本里的凭据替换成 RedactedPlaceholder。
//
// 实现转发到共享层 contracts.RedactSensitive ✓（规则只有一份 ✓）。
func RedactSecrets(text string) string {
	return contracts.RedactSensitive(text)
}

// redactContentItems 对内容块里的文本做脱敏（块结构不动 ✓）。
//
// MCP 的结果可能既有纯文本块也有图片块 ⇒ 只动文本字段 ✓
// （图片的 base64 数据不能碰，碰了图就坏了 ✗）。
func redactContentItems(items []ToolContentItem) []ToolContentItem {
	if len(items) == 0 {
		return items
	}
	out := make([]ToolContentItem, len(items))
	for i, item := range items {
		out[i] = item
		if item.Text != "" {
			out[i].Text = contracts.RedactSensitiveJSON(item.Text)
		}
	}
	return out
}

// redactStructuredContent 对结构化结果做脱敏（键名与层级不动 ✓）。
//
// 结构化结果会被原样回灌给模型（见 internal/maisaka/mcp_bridge.go）⇒
// 里面的凭据同样要打码 ✓ —— 但**类型与层级必须保持** ✓
// （键名/数字/数组顺序一动，模型读到的就是垃圾 ✗）。
func redactStructuredContent(in map[string]any) map[string]any {
	if in == nil {
		return in
	}
	redacted, ok := contracts.RedactSensitiveValue(in).(map[string]any)
	if !ok {
		return in
	}
	return redacted
}
