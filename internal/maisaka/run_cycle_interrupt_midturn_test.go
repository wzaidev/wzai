package maisaka

// 本文件给 **回合级打断闸门③** 补一条**独立用例** ✓。
//
// 背景：`internal/maisaka/reasoning_engine.go` 里有两处**回合级打断**的闸门 ✓：
//   - **闸门②**：进入 planner 循环之前 ⇒ 已被打断 ⇒ **不再发起模型调用** ✓
//     （由 `run_cycle_harness_test.go` 的 `TestRunCycleStopsSendingWhenInterrupted` 钉住 ✓）；
//   - **闸门③**：`sendReply` 里、`dispatcher.Dispatch` 调用之前 ⇒ 中途被打断 ⇒
//     **那条回复不发出去** ✓（此前**没有任何独立用例** ⇒ 只被代码审查保证 ✗）。
//
// ⇒ 本文件只钉**闸门③** ✓ ⇒ 并且补一条「没打断 ⇒ 照常发出去」的对照用例 ✓
//   （防止闸门装过头、把正常回复也拦了 ✓）。
//
// ⚠️ `run_cycle_harness_test.go` 是 plugin-suite 写的**主循环可驱动骨架** ✓
// ⇒ **只读、不改** ✓ ⇒ 本文件在它之上另起一条用例 ✓（复用它的假件与响应构造器 ✓）。
//
// **怎么造「中途」**（完全同步 ✓ ⇒ 不需要 sleep、不需要轮询 ✓）：
//   假模型在**被调用的那一刻**（HTTP handler 里）调用 `rt.InterruptTurn("测试中途打断")` ✓
//   ⇒ 打断位一定是在**闸门②之后**置位的 ✓ ⇒ 模型调用**已经发生** ✓ ⇒ 这才是「中途」✓
//   ⇒ 随后模型返回纯文本 / `reply` 工具调用 ⇒ 引擎走到 `sendReply` ⇒ 闸门③应当拦下 ✓。

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/llm"
	"github.com/maibot/maibot/internal/maisaka/tools"
)

// interruptNoticeText 是闸门③被拦下时写进历史的那句提示 ✓。
const interruptNoticeText = "（本回合已被中断，不再发送回复）"

// midTurnFakeModel 是「**被调用即置位打断位**」的假模型 ✓。
//
// 与骨架里的 `runCycleFakeModel` 的差别只有一个：**多一个 onCall 回调** ✓
// ⇒ 回调在 **HTTP handler 里**被调用 ⇒ 即「模型正在被调用」的那一刻 ✓。
type midTurnFakeModel struct {
	server *httptest.Server
	calls  atomic.Int64
	body   string
}

// newMidTurnFakeModel 启动一个按脚本响应的假模型服务 ✓。
//
// ⚠️ `onCall` 在**服务启动前**就被捕获 ⇒ 服务 goroutine 天然看得到它 ✓（无数据竞争 ✓）。
func newMidTurnFakeModel(t *testing.T, body string, onCall func()) *midTurnFakeModel {
	t.Helper()
	m := &midTurnFakeModel{body: body}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		m.calls.Add(1)
		// ⚠️ **同步置位打断位** ✓ —— 在模型被调用的这一刻 ✓ ⇒ 打断发生在**闸门②之后** ✓。
		if onCall != nil {
			onCall()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(m.body))
	}))
	t.Cleanup(m.server.Close)
	return m
}

// midTurnHarness 是「可驱动 RunCycle + 可在模型调用瞬间打断」的骨架 ✓。
type midTurnHarness struct {
	rt     *Runtime
	engine *ReasoningEngine
	model  *midTurnFakeModel
	sender *runCycleFakeSender
}

// newMidTurnHarness 装配一个可驱动 RunCycle 的运行时 ✓。
//
// ⚠️ 装配顺序有讲究 ✓：**先建 Runtime** ⇒ 再建假模型（回调里捕获 Runtime ✓）
// ⇒ 最后注入模型管理器 ⇒ ⇒ 打断回调读到的 Runtime 一定是**完整初始化**的 ✓。
func newMidTurnHarness(t *testing.T, sessionID, body string, onCall func(rt *Runtime)) *midTurnHarness {
	t.Helper()
	rt := NewRuntime(RuntimeOptions{SessionID: sessionID})
	// 打断位是**全局会话级**的 ⇒ 先清一次 ⇒ 保证本用例从「未打断」起步 ✓。
	rt.ClearInterrupt()
	t.Cleanup(rt.ClearInterrupt)

	// 复用骨架的**假投递器** ✓（记录发出去了什么 ✓）。
	sender := &runCycleFakeSender{}
	rt.SetSender(sender)

	// 假模型：被调用时同步触发 onCall ✓（回调捕获的是**上面那个** rt ✓）。
	model := newMidTurnFakeModel(t, body, func() {
		if onCall != nil {
			onCall(rt)
		}
	})

	cfg := &config.ModelConfig{
		APIProviders: []config.APIProvider{{
			Name: "p1", BaseURL: model.server.URL, APIKey: "k",
			AuthType: config.AuthNone, MaxRetry: 1, Timeout: 5,
		}},
		Models: []config.ModelInfo{{Name: "m1", ModelType: "llm", APIProvider: "p1"}},
		ModelTaskConfig: config.ModelTaskConfig{
			Planner: config.TaskConfig{ModelList: []string{"m1"}, SelectionStrategy: "sequential"},
		},
	}
	rt.SetLLM(llm.NewManager(cfg))
	// 子代理假件：与骨架保持一致 ✓（本用例不会走到它 ✓）。
	rt.SetSubAgentRunner(tools.SubAgentRunnerFunc(func(_ context.Context, task string, _ []string) (tools.SubAgentOutcome, error) {
		return tools.SubAgentOutcome{Conclusion: "子代理预置结论：" + task}, nil
	}))

	return &midTurnHarness{rt: rt, engine: NewReasoningEngine(rt), model: model, sender: sender}
}

// midTurnPendingMessage 造一条待处理的用户消息 ✓（消息 ID 独立 ⇒ 去重键不串味 ✓）。
func midTurnPendingMessage(sessionID, messageID, text string) []*datamodel.SessionMessage {
	return []*datamodel.SessionMessage{{
		MessageID:          messageID,
		Timestamp:          time.Now(),
		Platform:           "test",
		SessionID:          sessionID,
		ProcessedPlainText: &text,
	}}
}

// historyContains 判断历史里有没有某句文本 ✓。
func (h *midTurnHarness) historyContains(text string) bool {
	for _, msg := range h.rt.chatHistory {
		if strings.Contains(msg.ProcessedPlainText(), text) {
			return true
		}
	}
	return false
}

// TestRunCycleStopsSendingWhenInterruptedMidTurn 验证 **闸门③**：中途打断 ⇒ 回复**不发出去** ✓。
//
// 关键点 ✓：
//   - 模型**确实被调用过** ⇒ 证明打断位是在**闸门②之后**置位的 ⇒ 这确实是「中途」✓
//     （若是「开头就拦住了」，模型调用次数会是 0 ✗）；
//   - 投递器**一次都没被调用** ⇒ 那条回复**没有发出去** ✓；
//   - 历史里有「（本回合已被中断，不再发送回复）」⇒ 说明是**闸门③**拦的（而不是别的地方）✓。
func TestRunCycleStopsSendingWhenInterruptedMidTurn(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			name: "纯文本直出路径",
			body: runCycleTextResponse("这条回复不该发出去"),
		},
		{
			name: "reply 工具路径",
			body: runCycleToolCallResponse("reply", `{"msg_id":"in-1","text":"这条回复也不该发出去"}`),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sessionID := "session-midturn-" + tc.name
			// 假模型被调用的那一刻 ⇒ 同步置位打断位 ✓（无 sleep、无轮询 ✓）。
			h := newMidTurnHarness(t, sessionID, tc.body, func(rt *Runtime) {
				rt.InterruptTurn("测试中途打断")
			})

			// 驱动主循环 ✓。
			err := h.engine.RunCycle(context.Background(), midTurnPendingMessage(sessionID, "in-1", "在吗"))
			require.NoError(t, err, "主循环不应报错")

			// ---- 模型确实被调用过 ⇒ 这确实是「中途」而不是「开头就拦住了」----
			assert.Equal(t, int64(1), h.model.calls.Load(),
				"模型应当被调用过一次（打断发生在模型调用之后 ⇒ 确实是「中途」）")

			// ---- 投递器一次都没被调用 ⇒ 回复没发出去 ----
			assert.Equal(t, 0, h.sender.count(), "中途被打断 ⇒ 这条回复不得发出去")

			// ---- 历史里有那句提示 ⇒ 说明是被闸门③拦下的 ----
			assert.True(t, h.historyContains(interruptNoticeText),
				"历史里应当有「%s」⇒ 证明是发送前的闸门③拦下的", interruptNoticeText)
		})
	}
}

// TestRunCycleSendsNormallyWhenNotInterrupted 验证 **闸门③没装过头** ✓。
//
// 没打断 ⇒ 模型调了 ⇒ 照常发出去 ✓（一次，不多不少 ✓）
// ⇒ 且历史里**没有**那句「本回合已被中断」✓。
func TestRunCycleSendsNormallyWhenNotInterrupted(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			name: "纯文本直出路径",
			body: runCycleTextResponse("这是一条正常回复"),
		},
		{
			name: "reply 工具路径",
			body: runCycleToolCallResponse("reply", `{"msg_id":"in-1","text":"这是一条正常回复"}`),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sessionID := "session-normal-" + tc.name
			// onCall 传 nil ⇒ **全程不打断** ✓。
			h := newMidTurnHarness(t, sessionID, tc.body, nil)

			// 驱动主循环 ✓。
			err := h.engine.RunCycle(context.Background(), midTurnPendingMessage(sessionID, "in-1", "在吗"))
			require.NoError(t, err, "主循环不应报错")

			// ---- 模型被调用了 ----
			assert.Equal(t, int64(1), h.model.calls.Load(), "模型应当被调用过一次")

			// ---- 照常发出去（恰好一次 ✓）----
			assert.Equal(t, 1, h.sender.count(), "没打断 ⇒ 回复应当照常发出去（且只发一次）")

			// ---- 没有「已被中断」那句提示 ----
			assert.False(t, h.historyContains(interruptNoticeText),
				"没打断 ⇒ 历史里不应有「%s」", interruptNoticeText)
		})
	}
}
