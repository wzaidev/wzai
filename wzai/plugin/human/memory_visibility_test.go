package human

// 记忆检索命令的场合可见性回归测试（commands.go 的 cmdMemory）。
//
// 记忆召回是「知道 ≠ 能说」的典型场景：agent 心里知道某条记忆，但那条记忆
// 可能来自别人的私聊、在当前场合**根本不能说**。而 `human memory` 的输出
// 是**原样打印**命中内容 —— 在群里执行等于把私密记忆直接打到群里。
//
// 与 `commands_test.go` 里 `TestHumanNotesInGroupOnlyReturnsQuotable` 同源：
// 笔记命令按场合过滤，记忆命令则更严格 —— 群里干脆不检索。

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// groupRefusalNotice 是群里执行记忆检索时应有的提示。
//
// 用它做断言而不是「回复里没有某段内容」，是为了避免**空断言**：
// 如果命令压根没跑到（比如权限校验拦下了），否定断言会假绿。
const groupRefusalNotice = "记忆检索只在私聊里进行"

// TestHumanMemoryInGroupIsRefused 验证群里不检索记忆。
func TestHumanMemoryInGroupIsRefused(t *testing.T) {
	h := newHarness(t)

	reply := h.send(t, event(adminUser, "group", "group-1", ".human memory 测试"))
	assert.Contains(t, reply, groupRefusalNotice,
		"管理员在群里执行记忆检索也应被拒绝（输出是原样打印命中内容）")
	assert.NotContains(t, reply, "没想起相关的事。",
		"群里应先给出「只在私聊里进行」的提示，而不是先执行检索")
}

// TestHumanMemoryInPrivateChatStillSearches 验证私聊里照常检索。
//
// 这是上一条的对照组：不能把命令整体禁掉，只该挡住群聊这一侧。
func TestHumanMemoryInPrivateChatStillSearches(t *testing.T) {
	h := newHarness(t)

	reply := h.send(t, event(adminUser, "private", "", ".human memory 测试"))
	assert.NotContains(t, reply, groupRefusalNotice,
		"私聊是安全出口，记忆检索应当照常执行")
	assert.Contains(t, reply, "没想起相关的事。",
		"私聊里应真的执行了检索（库里没有内容时给出「没想起」）")
}
