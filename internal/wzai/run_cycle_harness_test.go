package wzai

// 本文件是 **RunCycle 的可驱动测试骨架** ✓。
//
// 为什么需要：RunCycle 是整个代理的**主循环** ✓ ⇒ 今天的这些调用点
// —— M8 的**结果注入切换** ✓、**打断的发送前闸门** ✓、**去重键的来源消息** ✓、
// **工具执行前的打断闸门** ✓ —— **全都落在它上面** ✓ ⇒
// ⇒ 而此前**没有任何测试驱动它** ✗ ⇒ ⇒ 调用点只能靠代码审查保证 ✗。
//
// 骨架的三个假件（全部**纯测试文件**实现 ✓，**不需要生产代码接缝** ✓）：
//
//   - **模型**：一个 httptest 服务，按脚本返回预置的 tool_calls / 文本 ✓
//     （internal/llm 的 Manager 用 provider 的 BaseURL 指过去 ✓）；
//   - **投递器**：`contracts.Sender` 的假实现，记录发出去了什么 ✓
//     （`Runtime.SetSender` ⇒ 投递器由它构造 ✓）；
//   - **子代理**：`tools.SubAgentRunner` 的假实现，返回预置结论 ✓
//     （`Runtime.SetSubAgentRunner` ✓）。
//
// ⚠️ **无固定 sleep** ✓：模型调用次数用计数器断言 ✓，打断用同步置位 ✓。

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/llm"
	wzaiCtx "github.com/maibot/maibot/internal/wzai/context"
	"github.com/maibot/maibot/internal/wzai/tools"
)

// ---- 骨架的三个假件 ----

// runCycleFakeSender 记录发出去了什么（投递器的"出口" ✓）。
type runCycleFakeSender struct {
	mu   sync.Mutex
	sent [][]datamodel.Component
	err  error
}

// Send 实现 contracts.Sender：记录这次投递并按测试需要返回错误。
func (s *runCycleFakeSender) Send(_ context.Context, _ string, components []datamodel.Component, _ contracts.OutboundOptions) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, append([]datamodel.Component(nil), components...))
	if s.err != nil {
		return "", s.err
	}
	return "fake-msg-1", nil
}

// setError 设置后续投递错误；nil 恢复正常发送。
func (s *runCycleFakeSender) setError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

// count 返回投递次数。
func (s *runCycleFakeSender) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sent)
}

// runCycleFakeModel 是"模型"的假件：按脚本顺序返回预置响应 ✓。
type runCycleFakeModel struct {
	server    *httptest.Server
	calls     atomic.Int64
	mu        sync.Mutex
	responses []string
	bodies    []string
}

// newRunCycleFakeModel 启动一个按脚本响应的假模型服务 ✓。
func newRunCycleFakeModel(t *testing.T, responses []string) *runCycleFakeModel {
	t.Helper()
	m := &runCycleFakeModel{responses: responses}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		idx := int(m.calls.Add(1)) - 1
		m.mu.Lock()
		m.bodies = append(m.bodies, string(bodyBytes))
		body := ""
		switch {
		case idx < len(m.responses):
			body = m.responses[idx]
		case len(m.responses) > 0:
			body = m.responses[len(m.responses)-1]
		}
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(m.server.Close)
	return m
}

// requestBodies 返回按调用顺序记录的请求体。
func (m *runCycleFakeModel) requestBodies() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.bodies...)
}

// runCycleToolCallResponse 造一条"带工具调用"的模型响应 ✓。
func runCycleToolCallResponse(name, args string) string {
	return fmt.Sprintf(`{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"m1",`+
		`"choices":[{"index":0,"message":{"role":"assistant","content":"",`+
		`"tool_calls":[{"id":"call-1","type":"function","function":{"name":%q,"arguments":%q}}]},`+
		`"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`,
		name, args)
}

// runCycleTextResponse 造一条"纯文本"的模型响应 ✓。
func runCycleTextResponse(text string) string {
	return fmt.Sprintf(`{"id":"chatcmpl-2","object":"chat.completion","created":1,"model":"m1",`+
		`"choices":[{"index":0,"message":{"role":"assistant","content":%q},"finish_reason":"stop"}],`+
		`"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`, text)
}

// runCycleHarness 是 RunCycle 的可驱动骨架 ✓。
type runCycleHarness struct {
	rt     *Runtime
	engine *ReasoningEngine
	model  *runCycleFakeModel
	sender *runCycleFakeSender
}

// newRunCycleHarness 装配一个可驱动 RunCycle 的运行时 ✓。
func newRunCycleHarness(t *testing.T, responses []string) *runCycleHarness {
	t.Helper()
	// 持久化去重会跨进程/跨测试；这里给每条 RunCycle 用例独立数据库，
	// 避免“上一个测试同 session + 同消息键”污染本用例。
	_ = db.Close()
	_, err := db.OpenAt(filepath.Join(t.TempDir(), "run-cycle-dedup.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	model := newRunCycleFakeModel(t, responses)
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
	rt := NewRuntime(RuntimeOptions{SessionID: "session-run-cycle"})
	sender := &runCycleFakeSender{}
	rt.SetSender(sender)
	rt.SetLLM(llm.NewManager(cfg))
	// 子代理假件：返回预置结论 ✓。
	rt.SetSubAgentRunner(tools.SubAgentRunnerFunc(func(_ context.Context, task string, _ []string) (tools.SubAgentOutcome, error) {
		return tools.SubAgentOutcome{Conclusion: "子代理预置结论：" + task}, nil
	}))
	return &runCycleHarness{rt: rt, engine: NewReasoningEngine(rt), model: model, sender: sender}
}

// runCyclePendingMessage 造一条待处理的用户消息 ✓。
func runCyclePendingMessage(text string) []*datamodel.SessionMessage {
	return []*datamodel.SessionMessage{{
		MessageID:          "in-1",
		Timestamp:          time.Now(),
		Platform:           "test",
		SessionID:          "session-run-cycle",
		ProcessedPlainText: &text,
	}}
}

// TestRunCycleInjectsPendingResultsIntoHistory 验证 **RunCycle 的结果注入调用点** ✓。
//
// 这条就是「把 `InjectPendingResults` 真的摘掉 ⇒ 用例必须红」的那条 ✓✓
// （此前没有任何测试驱动 RunCycle ⇒ 那个调用点只能靠代码审查保证 ✗）。
//
// 断言三件事 ✓：结论**出现在历史里** ✓、**角色是 user** ✓、**来源是 internal** ✓。
func TestRunCycleInjectsPendingResultsIntoHistory(t *testing.T) {
	h := newRunCycleHarness(t, []string{runCycleTextResponse("好的，我查一下")})
	// 队列里放一条**子代理结论** ✓（后台形态的产出 ✓）。
	h.rt.QueueSubagentResult("task-1", "子代理说：明天有雨")

	// 驱动主循环 ✓。
	_ = h.engine.RunCycle(context.Background(), runCyclePendingMessage("查一下天气"))

	// ---- 结论确实被注入历史 ----
	var injected wzaiCtx.Message
	for _, msg := range h.rt.chatHistory {
		if strings.Contains(msg.ProcessedPlainText(), "子代理说") {
			injected = msg
			break
		}
	}
	require.NotNil(t, injected, "子代理结论必须被注入历史（RunCycle 的注入调用点生效）")
	assert.Equal(t, string(wzaiCtx.RoleUser), string(injected.Role()),
		"子代理结论以 user 角色进历史")
	assert.Equal(t, string(wzaiCtx.SourceInternal), injected.Source(),
		"内部身份靠来源判定")

	// ---- 骨架真的把主循环跑起来了（模型被调用、回复被投递 ✓）----
	assert.Greater(t, h.model.calls.Load(), int64(0), "模型应当被调用（骨架真的驱动了主循环）")
	assert.Greater(t, h.sender.count(), 0, "回复应当被投递出去")
}

// TestRunCycleStopsSendingWhenInterrupted 验证**打断后不发出任何消息** ✓。
//
// 这条给"打断的发送前闸门"一个**可驱动的落点** ✓ ⇒
// 以后加闸门时，断言可以写在这里 ✓（不用再造一遍骨架 ✓）。
func TestRunCycleStopsSendingWhenInterrupted(t *testing.T) {
	h := newRunCycleHarness(t, []string{runCycleTextResponse("这条不该发出去")})
	// 同步置位打断 ✓（没有 sleep、没有轮询 ✓）。
	h.rt.InterruptTurn("测试打断")
	require.True(t, h.rt.IsInterrupted(), "打断位应当已置位")

	_ = h.engine.RunCycle(context.Background(), runCyclePendingMessage("在吗"))

	assert.Equal(t, 0, h.sender.count(), "打断后不得发出任何消息")
	assert.Equal(t, int64(0), h.model.calls.Load(), "打断后不应再发起模型调用")
}
