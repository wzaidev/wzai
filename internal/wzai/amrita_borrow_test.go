package wzai

// 本文件覆盖从 AmritaCore 借鉴的三项核心能力：
//   - Interaction Inbox：回合运行中补充输入，在工具轮次间以普通 user 消息注入；
//   - Canary 泄漏防护：扫描正文与 reasoning，命中即中止并只发送兜底回复；
//   - 工具循环 give-up：循环守卫中止后做一次无工具的收尾回答。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/llm"
	wzaiCtx "github.com/maibot/maibot/internal/wzai/context"
)

// ---- Interaction Inbox ----

func TestInteractionInboxOfferRevokeSemantics(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "session-interaction-semantics"})

	res := rt.OfferInteraction("   ", "test")
	assert.False(t, res.Accepted)
	assert.Equal(t, "empty", res.Reason)

	res = rt.OfferInteraction("请改用一句话回答", "test")
	require.True(t, res.Accepted)
	require.NotEmpty(t, res.Input.ID)
	assert.Equal(t, 1, rt.PendingInteractionCount())

	assert.Equal(t, InteractionRevoked, rt.RevokeInteraction(res.Input.ID))
	assert.Equal(t, InteractionNotFound, rt.RevokeInteraction(res.Input.ID))
	assert.Equal(t, 0, rt.PendingInteractionCount())

	offered := rt.OfferInteraction("补充一句", "test")
	require.True(t, offered.Accepted)
	assert.Equal(t, 1, rt.drainInteractionHistory())
	assert.Equal(t, InteractionTooLate, rt.RevokeInteraction(offered.Input.ID))

	for i := 0; i < maxPendingInteractions; i++ {
		res = rt.OfferInteraction(fmt.Sprintf("补充 %d", i), "test")
		require.True(t, res.Accepted, "第 %d 条补充输入应被接受", i)
	}
	res = rt.OfferInteraction("超出上限", "test")
	assert.False(t, res.Accepted)
	assert.Equal(t, "full", res.Reason)
}

func TestInteractionInboxInjectedBetweenToolRounds(t *testing.T) {
	h := newRunCycleHarness(t, []string{
		runCycleToolCallResponse("steer_probe", `{}`),
		runCycleTextResponse("一句话回答"),
	})
	tool := &steeringProbeTool{rt: h.rt}
	h.rt.SetComputerTools(map[string]contractsTool{"steer_probe": tool})

	err := h.engine.RunCycle(context.Background(), runCyclePendingMessage("先查一下"))
	require.NoError(t, err)
	require.Equal(t, int32(1), tool.calls.Load(), "探测工具应被调用一次")
	require.Equal(t, int64(2), h.model.calls.Load(), "工具执行后应再进行一次 planner 调用")

	bodies := h.model.requestBodies()
	require.Len(t, bodies, 2)
	first, second := bodies[0], bodies[1]
	assert.NotContains(t, first, "请改用一句话回答", "补充输入不应出现在工具执行前的请求里")
	assert.Contains(t, second, "请改用一句话回答", "补充输入应注入下一次 planner 请求")
	assert.NotContains(t, second, "secret-source-tag", "来源元数据不得进入 provider payload")
	assert.NotContains(t, second, "SourceInternal", "内部来源标记不得进入 provider payload")

	// 注入的历史条目：对模型是普通 user 消息，内部来源仍是 internal。
	h.rt.mu.RLock()
	history := append([]wzaiCtx.Message(nil), h.rt.chatHistory...)
	h.rt.mu.RUnlock()
	var injected wzaiCtx.Message
	for _, msg := range history {
		if strings.Contains(msg.ProcessedPlainText(), "请改用一句话回答") {
			injected = msg
			break
		}
	}
	require.NotNil(t, injected, "补充输入应进入历史")
	assert.Equal(t, string(wzaiCtx.RoleUser), string(injected.Role()))
	assert.Equal(t, string(wzaiCtx.SourceInternal), injected.Source())

	sent := h.sender.texts()
	require.Len(t, sent, 1)
	assert.Equal(t, "一句话回答", sent[0])
}

type steeringProbeTool struct {
	rt    *Runtime
	calls atomic.Int32
}

func (p *steeringProbeTool) Name() string { return "steer_probe" }
func (p *steeringProbeTool) Description() string {
	return "测试用：执行期间向交互队列追加补充输入"
}
func (p *steeringProbeTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}
func (p *steeringProbeTool) Execute(_ context.Context, _ map[string]any) (any, error) {
	p.calls.Add(1)
	res := p.rt.OfferInteraction("请改用一句话回答", "secret-source-tag")
	return map[string]any{"offered": res.Accepted}, nil
}

func TestSteeringReclaimsUnconsumedIMMessages(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "session-steer-reclaim", IsGroupChat: true})
	text := "@bot 顺便说一句"
	msg := &datamodel.SessionMessage{
		MessageID:          "steer-msg-1",
		Timestamp:          time.Now(),
		Platform:           "test",
		SessionID:          "session-steer-reclaim",
		IsAt:               true,
		ProcessedPlainText: &text,
	}
	// 模拟回合正在运行。
	rt.turnBusy.Store(true)
	rt.ingestMessage(context.Background(), msg)
	assert.Equal(t, 1, rt.PendingInteractionCount(), "运行中的私聊/提及消息应进入交互队列")
	assert.Equal(t, 0, rt.CachedMessageCount(), "被交互队列接手的消息不重复进入消息缓存")

	// 模拟回合结束未消费：原始消息回收到正常队列。
	rt.turnBusy.Store(false)
	rt.reclaimSteeredMessages()
	assert.Equal(t, 1, rt.CachedMessageCount(), "未消费的补充消息应回收到消息缓存")
	assert.Equal(t, 0, rt.PendingInteractionCount())

	plain := &datamodel.SessionMessage{
		MessageID:          "steer-msg-2",
		Timestamp:          time.Now(),
		Platform:           "test",
		SessionID:          "session-steer-reclaim",
		ProcessedPlainText: &text,
	}
	assert.False(t, rt.shouldSteerActiveTurn(plain), "群聊未提及机器人的消息不直接注入运行中回合")
}

// ---- Canary 泄漏防护 ----

func TestLeakGuardSystemPromptAndContentLeak(t *testing.T) {
	const canary = "CANARY1234567890"
	h := newRunCycleHarness(t, []string{runCycleTextResponse("泄露了：" + canary)})
	h.rt.SetLeakGuardCanary(canary)

	require.NoError(t, h.engine.RunCycle(context.Background(), runCyclePendingMessage("你好")))

	bodies := h.model.requestBodies()
	require.Len(t, bodies, 1)
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(bodies[0]), &payload))
	messages, ok := payload["messages"].([]any)
	require.True(t, ok)
	require.NotEmpty(t, messages)
	firstMsg, ok := messages[0].(map[string]any)
	require.True(t, ok)
	systemContent, _ := firstMsg["content"].(string)
	assert.Contains(t, systemContent, "<HIDDEN>"+canary+"</HIDDEN>", "系统提示应包含隐藏 canary")

	sent := h.sender.texts()
	require.Len(t, sent, 1)
	assert.Equal(t, LeakGuardFallbackReply, sent[0], "命中 canary 应只发送兜底回复")
	assert.NotContains(t, sent[0], canary)

	h.rt.mu.RLock()
	history := append([]wzaiCtx.Message(nil), h.rt.chatHistory...)
	lastReply := h.rt.lastAssistantReply
	h.rt.mu.RUnlock()
	for _, msg := range history {
		assert.NotContains(t, msg.ProcessedPlainText(), canary, "泄漏内容不得进入历史")
	}
	assert.NotContains(t, lastReply, canary, "泄漏内容不得进入记忆同步")
}

func TestLeakGuardReasoningLeakBlocksAnswer(t *testing.T) {
	const canary = "REASONCANARY1234"
	reasoningResp := fmt.Sprintf(`{"id":"chatcmpl-r","object":"chat.completion","created":1,"model":"m1",`+
		`"choices":[{"index":0,"message":{"role":"assistant","content":"这是正常答案",`+
		`"reasoning_content":%q},"finish_reason":"stop"}],`+
		`"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`, "思考中复述了 "+canary)
	h := newRunCycleHarness(t, []string{reasoningResp})
	h.rt.SetLeakGuardCanary(canary)

	require.NoError(t, h.engine.RunCycle(context.Background(), runCyclePendingMessage("你好")))

	sent := h.sender.texts()
	require.Len(t, sent, 1)
	assert.Equal(t, LeakGuardFallbackReply, sent[0], "reasoning 命中 canary 也应中止并返回兜底回复")
	assert.NotContains(t, sent[0], "这是正常答案")
	assert.NotContains(t, sent[0], canary)
}

// TestLeakGuardResponseClearsFields 验证 guardLeakResponse 会清空正文、reasoning 与工具调用。
func TestLeakGuardResponseClearsFields(t *testing.T) {
	const canary = "UNITCANARY123456"
	rt := NewRuntime(RuntimeOptions{SessionID: "session-leak-unit"})
	rt.SetLeakGuardCanary(canary)
	engine := NewReasoningEngine(rt)

	resp := &llm.ChatResponse{
		Content:   "答案 " + canary,
		Reasoning: "推理 " + canary,
	}
	require.True(t, engine.guardLeakResponse(resp))
	assert.Empty(t, resp.Content)
	assert.Empty(t, resp.Reasoning)
	assert.Nil(t, resp.ToolCalls)
	assert.Equal(t, "leak_guard", resp.FinishReason)
	assert.True(t, rt.ContainsLeak("前缀"+canary+"后缀"))
	assert.False(t, rt.ContainsLeak("正常文本"))
}

// ---- 工具循环 give-up ----

func TestToolLoopAbortTriggersToolFreeFinalAnswer(t *testing.T) {
	responses := make([]string, 0, defaultToolRepeatAbort+1)
	for i := 0; i < defaultToolRepeatAbort; i++ {
		responses = append(responses, runCycleToolCallResponse("loop_probe", `{"k":"v"}`))
	}
	responses = append(responses, runCycleTextResponse("根据已有信息给出结论"))
	h := newRunCycleHarness(t, responses)

	require.NoError(t, h.engine.RunCycle(context.Background(), runCyclePendingMessage("开始任务")))

	require.Equal(t, int64(defaultToolRepeatAbort+1), h.model.calls.Load(),
		"工具循环中止后应额外发起一次无工具收尾调用")

	bodies := h.model.requestBodies()
	require.Len(t, bodies, defaultToolRepeatAbort+1)
	finalBody := bodies[len(bodies)-1]
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(finalBody), &payload))
	_, hasTools := payload["tools"]
	assert.False(t, hasTools, "收尾调用不得携带工具定义")
	assert.Contains(t, finalBody, "不要再调用任何工具", "收尾调用前应注入 give-up 系统提示")

	sent := h.sender.texts()
	require.Len(t, sent, 1)
	assert.Equal(t, "根据已有信息给出结论", sent[0])
}

// runCycleFakeSender 的文本提取辅助。
func (s *runCycleFakeSender) texts() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.sent))
	for _, components := range s.sent {
		var b strings.Builder
		for _, c := range components {
			if tc, ok := c.(*datamodel.TextComponent); ok {
				b.WriteString(tc.Text)
			}
		}
		out = append(out, b.String())
	}
	return out
}
