package authz

// 本文件钉住「**外接 Agent 的工具必须登记在权限表里**」✓ ——
//
// ⚠️ 背景 ✓：`Policy.ToolLevelOf` 对**没有登记**的工具名返回 `LevelOpen`
// （开放给所有人）✓ —— 这本身是个「危险信号」✓（HANDOVER 已知限制 7 ✓
// 已为此加了一次性告警 ✓）。
//
// ⚠️ 这与本轮修的缺陷直接相关 ✓：
// `internal/agent` 的 4 个工具（agent_talk / agent_status / agent_chats /
// agent_recent）以前**从来没有进过模型的工具清单** ⇒ 也**从来没登记过** ✗
// ⇒ 一旦把它们接进工具面 ⇒ 「未登记 ⇒ 开放」会让它们对**所有人**开放 ✗✗
// ⇒ 其中 `agent_talk` 能把消息递进**外部程序** ⇒ 那是一个**越权面** ✗✗。
//
// ⇒ 现在：4 个工具都登记了 ✓（`agent_talk` = admin ✓）✓。

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestAgentToolsHaveExplicitLevels 验证：外接 Agent 的工具**都有明确的权限级别**。
//
// ⚠️ 同时钉住「不该被拦的」✓：只读工具不能一律 admin ✓
// （`agent_status` / `agent_chats` / `agent_recent` 是查询类 ⇒ 操作员即可 ✓）。
func TestAgentToolsHaveExplicitLevels(t *testing.T) {
	p := NewPolicy()

	assert.Equal(t, LevelAdmin, p.ToolLevelOf("agent_talk"),
		"agent_talk 能把消息递进外部程序，必须是 admin 级别")
	assert.Equal(t, LevelOperator, p.ToolLevelOf("agent_status"),
		"agent_status 是查询类，操作员级别即可")
	assert.Equal(t, LevelOperator, p.ToolLevelOf("agent_chats"),
		"agent_chats 是查询类，操作员级别即可")
	assert.Equal(t, LevelOperator, p.ToolLevelOf("agent_recent"),
		"agent_recent 是查询类，操作员级别即可")

	// 普通用户用 agent_talk 必须被拒 ✓。
	user := Principal{Platform: "qq", UserID: "u", Role: RoleUser}
	assert.Error(t, p.Check(user, "agent_talk"),
		"普通用户不该能把消息递进外部程序")
}
