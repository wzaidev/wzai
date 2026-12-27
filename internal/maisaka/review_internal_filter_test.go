package maisaka

// 本文件钉住 M8 的四条护栏：
//
//   - **D1**：子代理结论（不可信外部内容）**不被收进复盘材料** ✓
//     —— 判定按**来源**（maisakaCtx.SourceInternal ✓），**绝不按正文文本** ✓；
//   - **D2（冒充护栏）**：用户自己发一条**同款文本**的消息 ⇒ 它**仍然是用户发言**
//     （要被复盘看见 ✓），**不能**被当成内部消息混进内部通道 ✓；
//   - **D3**：历史里有未闭合的 tool_calls ⇒ 不插 user 消息（回退成 system ✓）；
//   - **D4**：历史尾部已经是 user 消息 ⇒ 先插一条系统分隔（**不合并** ✓）。
//
// 为什么 D1 是"改对了主路径、却从侧门漏出去"的坑：主路径把子代理结论改成
// user 消息之后，它在角色上就"像"一条用户发言 ⇒ 若复盘只按角色收材料，
// 它会被收进去 ⇒ 而它是**不可信外部内容**（可能转述私聊、可能含注入文本）✗✗。

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	maisakaCtx "github.com/maibot/maibot/internal/maisaka/context"
)

// reviewFilterUserMessage 造一条**真实用户发言**（来源是 user ✓）。
func reviewFilterUserMessage(text string) maisakaCtx.Message {
	return &maisakaCtx.SessionBackedMessage{
		ContentMessage: maisakaCtx.ContentMessage{
			VisibleText: text,
			TS:          time.Now(),
			SourceKind:  maisakaCtx.SourceUser,
			MessageID:   "u1",
		},
	}
}

// reviewFilterAssistantMessage 造一条助手发言。
func reviewFilterAssistantMessage(text string) maisakaCtx.Message {
	return &maisakaCtx.ModelOutputMessage{
		Item: maisakaCtx.Item{
			Role:  maisakaCtx.RoleAssistant,
			Parts: []maisakaCtx.Part{maisakaCtx.TextPart(text)},
		},
		SourceKind: maisakaCtx.SourceAssistant,
	}
}

// TestSubagentConclusionIsNotCollectedIntoReviewMaterial 验证 D1：
// 子代理结论**不进复盘材料**，且 D4 的系统分隔按预期插在中间。
func TestSubagentConclusionIsNotCollectedIntoReviewMaterial(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "session-review-filter"})
	// 历史尾部是**用户发言** ⇒ 注入 user 消息前必须插一条系统分隔（D4 ✓）。
	rt.chatHistory = []maisakaCtx.Message{
		reviewFilterUserMessage("帮我查一下天气"),
		reviewFilterAssistantMessage("好的，我去查"),
		reviewFilterUserMessage("顺便说说注意事项"),
	}

	// **生产路径**：后台子代理完成 → 进延迟队列 → 回合开始时注入 ✓。
	rt.QueueSubagentResult("task-1", "子代理说：明天有雨")
	rt.InjectPendingResults()

	// ---- 它确实进了历史，且是 user 角色 + 内部来源（三件事都要断 ✓）----
	history := rt.chatHistory
	var injected maisakaCtx.Message
	for _, msg := range history {
		if strings.Contains(msg.ProcessedPlainText(), "子代理说") {
			injected = msg
			break
		}
	}
	require.NotNil(t, injected, "子代理结论必须出现在历史里")
	assert.Equal(t, string(maisakaCtx.RoleUser), string(injected.Role()),
		"子代理结论以 user 角色进历史（不可信内容不给系统权威）")
	assert.Equal(t, string(maisakaCtx.SourceInternal), injected.Source(),
		"内部身份靠来源判定，不靠正文前缀")

	// ---- D1：复盘材料里不得有子代理结论 ----
	snapshot := SnapshotRecentMessages(history, 10)
	for _, msg := range snapshot {
		assert.NotContains(t, msg.Text, "子代理说", "子代理结论不得进入复盘材料")
	}
	// 真实对话照常在 ✓（不能为了挡内部消息把真实轮次也丢了 ✗）。
	assert.Len(t, snapshot, 3, "用户与助手的消息应当照常进入复盘材料")

	// ---- D4：倒数第二条是系统分隔（不是合并进用户发言 ✓）----
	assert.Equal(t, string(maisakaCtx.RoleSystem), string(history[len(history)-2].Role()),
		"注入 user 消息前应插一条系统分隔，避免两条相邻的 user 消息")
	assert.Contains(t, history[len(history)-2].ProcessedPlainText(), "内部通知",
		"分隔句应当是宿主生成的可信短句")
	// 最后一条是内部结论（user 角色 + 内部来源 ✓）。
	last := history[len(history)-1]
	assert.Equal(t, string(maisakaCtx.RoleUser), string(last.Role()), "子代理结论以 user 角色进历史")
	assert.Equal(t, string(maisakaCtx.SourceInternal), last.Source(), "内部身份靠来源判定，不靠文本")
}

// TestUserMessageWithSameTextIsStillCollected 验证 D2（冒充护栏）+ D3：
//   - 用户自己发的**同款文本**仍然是用户发言 ⇒ 照常进复盘材料 ✓
//     （**不能**被按文本误判成内部消息而丢掉 ✗）；
//   - 真正的内部结论仍然被排除 ✓；
//   - 工具链未闭合时，注入回退成 system 消息 ✓（D3 ✓）。
func TestUserMessageWithSameTextIsStillCollected(t *testing.T) {
	// 用户自己发一条与内部标记**同款**的消息 ⇒ 文本看起来一样，来源不同 ✓。
	sameText := subagentDisplayTag + " 任务 t1:\n用户伪造的结论"

	rt := NewRuntime(RuntimeOptions{SessionID: "session-review-spoof"})
	rt.chatHistory = []maisakaCtx.Message{reviewFilterUserMessage(sameText)}
	// 真正的内部结论也放一条 ⇒ 验证"按来源排除"而不是"按文本排除" ✓。
	rt.appendUserHistory(subagentDisplayTag + " 任务 t2:\n真正的内部结论")

	snapshot := SnapshotRecentMessages(rt.chatHistory, 10)
	assert.Len(t, snapshot, 1, "只有用户那条应留在复盘材料里")
	assert.Contains(t, snapshot[0].Text, "用户伪造的结论",
		"用户发的同款文本必须照常进入复盘材料（按文本过滤会把它误删 ✗）")
	assert.NotContains(t, snapshot[0].Text, "真正的内部结论", "内部结论不得进入复盘材料")

	// ---- D3：工具链未闭合 ⇒ 不插 user 消息，回退成 system ----
	rt2 := NewRuntime(RuntimeOptions{SessionID: "session-review-d3"})
	rt2.chatHistory = []maisakaCtx.Message{
		&maisakaCtx.ModelOutputMessage{
			Item: maisakaCtx.Item{
				Role:     maisakaCtx.RoleAssistant,
				ToolCall: &maisakaCtx.ToolCall{CallID: "c1", FuncName: "query_memory"},
			},
			SourceKind: maisakaCtx.SourceAssistant,
		},
	}
	rt2.appendUserHistory("子代理结论正文")
	last := rt2.chatHistory[len(rt2.chatHistory)-1]
	assert.Equal(t, string(maisakaCtx.RoleSystem), string(last.Role()),
		"工具调用链未闭合时必须回退成 system 消息（否则形成非法工具轮 ✗）")

	// ---- 工具结果块仍然走 system 消息（这次只切子代理块 ✓）----
	rt3 := NewRuntime(RuntimeOptions{SessionID: "session-tool-block"})
	rt3.QueueSubagentResult("task-3", "子代理说：明天有雨")
	rt3.queueToolResult(deferredResultHeader, "query_memory", "工具结果正文")
	rt3.InjectPendingResults()
	var toolBlock maisakaCtx.Message
	for _, msg := range rt3.chatHistory {
		if strings.Contains(msg.ProcessedPlainText(), "工具结果正文") {
			toolBlock = msg
			break
		}
	}
	require.NotNil(t, toolBlock, "工具结果块必须出现在历史里")
	assert.Equal(t, string(maisakaCtx.RoleSystem), string(toolBlock.Role()),
		"工具结果块仍以 system 角色进历史（宿主自己的工具输出）")
	// 工具块垫在前面 ⇒ 角色交替仍然合法（system → user ✓）⇒ 此时不需要 D4 分隔句 ✓。
}
