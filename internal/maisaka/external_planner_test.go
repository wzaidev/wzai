package maisaka

// 本文件覆盖 maisaka 外接 Planner 接线：
//   - agent.planner_enabled + agent.planner_sessions 配置门控：未启用/会话不在名单继续走内置 Planner；
//   - 命中后 Planner 请求走外部生成器，携带稳定历史项 ID/工具定义，成功后保存 ACPPlannerSnapshot；
//   - RunCycle 走外部 Planner 并执行其返回的文本/tool_call 决策（工具仍由本运行时执行）；
//   - 滚动摘要复用 PlannerRequestSnapshot 前缀，不调用内置压缩模型。

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/agent"
	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/llm"
	maisakaCtx "github.com/maibot/maibot/internal/maisaka/context"
)

type recordedPlannerCall struct {
	cfg       config.AgentConfig
	sessionID string
	items     []agent.PlannerItem
	tools     []llm.ToolOption
	historyID []string
}

func externalPlannerHistoryMessage(id, text string, ts int64) maisakaCtx.Message {
	return &maisakaCtx.SessionBackedMessage{
		ContentMessage: maisakaCtx.ContentMessage{
			VisibleText: text,
			TS:          time.Unix(ts, 0),
		},
		Original: &maisakaCtx.SessionMessageRef{MessageID: id},
	}
}

func TestExternalPlannerConfigGatedRoutingAndSnapshot(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "sess-ext", Platform: "test"})
	sender := &runCycleFakeSender{}
	rt.SetSender(sender) // toolsAvailable=true，验证工具定义透传
	rt.mu.Lock()
	rt.chatHistory = []maisakaCtx.Message{
		externalPlannerHistoryMessage("m1", "第一条历史", 1),
		externalPlannerHistoryMessage("m2", "第二条历史", 2),
	}
	rt.mu.Unlock()

	var mu sync.Mutex
	var calls []recordedPlannerCall
	genErr := error(nil)
	rt.SetExternalPlannerGenerator(func(
		_ context.Context, cfg config.AgentConfig, sessionID string,
		items []agent.PlannerItem, tools []llm.ToolOption, historyIDs []string,
	) (*llm.ChatResponse, error) {
		mu.Lock()
		calls = append(calls, recordedPlannerCall{
			cfg: cfg, sessionID: sessionID, items: items,
			tools: tools, historyID: append([]string(nil), historyIDs...),
		})
		err := genErr
		mu.Unlock()
		if err != nil {
			return nil, err
		}
		return &llm.ChatResponse{Content: "外部 Planner 回复", Model: "acp:test-model"}, nil
	})
	engine := NewReasoningEngine(rt)
	callCount := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(calls)
	}

	// ① 默认关闭：不走外部，回退内置 Planner（未注入模型管理器直接报错）。
	_, err := engine.callPlanner(context.Background(), plannerPrompt{}, true)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "模型管理器未注入")
	assert.Equal(t, 0, callCount())
	assert.Nil(t, rt.PlannerRequestSnapshot())

	// ② 开启总开关但当前会话不在名单：仍走内置 Planner。
	cfg := config.DefaultAgentConfig()
	cfg.PlannerEnabled = true
	cfg.PlannerSessions = []string{"other-session"}
	rt.SetAgentConfig(cfg)
	_, err = engine.callPlanner(context.Background(), plannerPrompt{}, true)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "模型管理器未注入")
	assert.Equal(t, 0, callCount())

	// ③ 开启总开关且命中当前会话：走外部 Planner。
	cfg.PlannerSessions = []string{"other-session", "sess-ext"}
	rt.SetAgentConfig(cfg)
	resp, err := engine.callPlanner(context.Background(), plannerPrompt{
		memory: "长期记忆片段", tools: "工具提示", skills: "技能索引",
	}, true)
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, "外部 Planner 回复", resp.Content)
	assert.Equal(t, "acp:test-model", resp.Model)
	require.Equal(t, 1, callCount())
	mu.Lock()
	firstCall := calls[0]
	mu.Unlock()
	assert.Equal(t, "sess-ext", firstCall.sessionID)
	assert.True(t, firstCall.cfg.PlannerEnabled)
	assert.Equal(t, []string{"other-session", "sess-ext"}, firstCall.cfg.PlannerSessions)
	// 上下文：基础系统提示 + 2 条历史 + memory/tools/skills 系统消息。
	require.Len(t, firstCall.items, 6)
	assert.Equal(t, llm.RoleSystem, firstCall.items[0].Role)
	assert.Equal(t, "第一条历史", firstCall.items[1].Parts[0].Text)
	assert.Equal(t, "msg:m1", firstCall.items[1].ItemID)
	assert.Equal(t, "第二条历史", firstCall.items[2].Parts[0].Text)
	assert.Equal(t, "msg:m2", firstCall.items[2].ItemID)
	assert.Equal(t, "长期记忆片段", firstCall.items[3].Parts[0].Text)
	assert.Equal(t, "工具提示", firstCall.items[4].Parts[0].Text)
	assert.Equal(t, "技能索引", firstCall.items[5].Parts[0].Text)
	assert.Equal(t, []string{"msg:m1", "msg:m2"}, firstCall.historyID)
	assert.NotEmpty(t, firstCall.tools, "启用工具的 Planner 请求应透传工具定义")

	// 成功后保存快照：内容匹配请求且外部修改返回值不影响内部快照。
	stored := rt.PlannerRequestSnapshot()
	require.NotNil(t, stored)
	assert.Equal(t, "sess-ext", rt.AgentConfig().PlannerSessions[1])
	require.Len(t, stored.ContextItems, len(firstCall.items))
	assert.Equal(t, []string{"msg:m1", "msg:m2"}, stored.HistoryItemIDs)
	stored.ContextItems[0].Parts[0].Text = "mutated"
	stored.HistoryItemIDs[0] = "mutated"
	again := rt.PlannerRequestSnapshot()
	require.NotNil(t, again)
	assert.NotEqual(t, "mutated", again.ContextItems[0].Parts[0].Text)
	assert.Equal(t, "msg:m1", again.HistoryItemIDs[0])

	// ④ withTools=false（宽限调用）仍走外部 Planner，但工具列表为空。
	resp, err = engine.callPlanner(context.Background(), plannerPrompt{}, false)
	require.NoError(t, err)
	assert.Equal(t, "外部 Planner 回复", resp.Content)
	require.Equal(t, 2, callCount())
	mu.Lock()
	secondCall := calls[1]
	mu.Unlock()
	assert.Empty(t, secondCall.tools)
	assert.Equal(t, []string{"msg:m1", "msg:m2"}, secondCall.historyID)

	// ⑤ 外接 Planner 失败直接返回错误（不回退本体 Planner），旧快照保持不变。
	mu.Lock()
	genErr = errors.New("外部 Planner 连接失败")
	mu.Unlock()
	_, err = engine.callPlanner(context.Background(), plannerPrompt{}, true)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "外部 Planner 连接失败")
	assert.Equal(t, 3, callCount())
	assert.NotNil(t, rt.PlannerRequestSnapshot())
}

func TestExternalPlannerRunCycleRoutesReplyAndExecutesToolCall(t *testing.T) {
	_ = db.Close()
	_, err := db.OpenAt(filepath.Join(t.TempDir(), "external-planner.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	// 文本回复：外部 Planner 返回正文，RunCycle 直接经 sender 投递。
	rt := NewRuntime(RuntimeOptions{SessionID: "sess-ext-run", Platform: "test"})
	sender := &runCycleFakeSender{}
	rt.SetSender(sender)
	cfg := config.DefaultAgentConfig()
	cfg.PlannerEnabled = true
	cfg.PlannerSessions = []string{"sess-ext-run"}
	rt.SetAgentConfig(cfg)
	var calls int
	rt.SetExternalPlannerGenerator(func(
		context.Context, config.AgentConfig, string, []agent.PlannerItem,
		[]llm.ToolOption, []string,
	) (*llm.ChatResponse, error) {
		calls++
		return &llm.ChatResponse{Content: "来自外部 Planner 的文本回复", Model: "acp:test"}, nil
	})
	engine := NewReasoningEngine(rt)
	text := "你好"
	pending := []*datamodel.SessionMessage{{
		MessageID: "in-ext-1", Timestamp: time.Now(), Platform: "test",
		SessionID: "sess-ext-run", ProcessedPlainText: &text,
	}}
	require.NoError(t, engine.RunCycle(context.Background(), pending))
	assert.Equal(t, 1, calls)
	require.Equal(t, 1, sender.count())
	sentText := componentTexts(sender.sent[0])
	assert.Contains(t, sentText, "来自外部 Planner 的文本回复")
	require.NotNil(t, rt.PlannerRequestSnapshot(), "成功外部 Planner 请求应保存快照")

	// tool_call 决策：外部 Planner 返回 reply 工具调用，由本运行时执行并发送。
	rt2 := NewRuntime(RuntimeOptions{SessionID: "sess-ext-tool", Platform: "test"})
	sender2 := &runCycleFakeSender{}
	rt2.SetSender(sender2)
	cfg2 := config.DefaultAgentConfig()
	cfg2.PlannerEnabled = true
	cfg2.PlannerSessions = []string{"sess-ext-tool"}
	rt2.SetAgentConfig(cfg2)
	var calls2 int
	rt2.SetExternalPlannerGenerator(func(
		context.Context, config.AgentConfig, string, []agent.PlannerItem,
		[]llm.ToolOption, []string,
	) (*llm.ChatResponse, error) {
		calls2++
		return &llm.ChatResponse{
			Model: "acp:test",
			ToolCalls: []llm.ToolCall{{
				ID: "call-ext-1", Name: "reply",
				Arguments: json.RawMessage(`{"text":"通过 reply 工具发送"}`),
			}},
		}, nil
	})
	engine2 := NewReasoningEngine(rt2)
	text2 := "请回复我"
	pending2 := []*datamodel.SessionMessage{{
		MessageID: "in-ext-2", Timestamp: time.Now(), Platform: "test",
		SessionID: "sess-ext-tool", ProcessedPlainText: &text2,
	}}
	require.NoError(t, engine2.RunCycle(context.Background(), pending2))
	assert.Equal(t, 1, calls2)
	require.Equal(t, 1, sender2.count())
	assert.Contains(t, componentTexts(sender2.sent[0]), "通过 reply 工具发送")
}

func componentTexts(components []datamodel.Component) string {
	out := ""
	for _, component := range components {
		if text, ok := component.(*datamodel.TextComponent); ok {
			out += text.Text
		}
	}
	return out
}

func TestCompactionReusesExternalPlannerSnapshot(t *testing.T) {
	rt := NewRuntime(RuntimeOptions{SessionID: "sess-compact", Platform: "test", MaxContextSize: 50})
	cfg := config.DefaultAgentConfig()
	cfg.PlannerEnabled = true
	cfg.PlannerSessions = []string{"sess-compact"}
	rt.SetAgentConfig(cfg)
	snapshot := agent.NewACPPlannerSnapshot(cfg, []agent.PlannerItem{{
		ItemID: "hist-prefix", Role: llm.RoleUser,
		Parts: []llm.Part{llm.TextPart("旧 Planner 请求前缀")},
	}}, []string{"hist-prefix"})
	rt.SetPlannerRequestSnapshot(snapshot)

	var calls []recordedPlannerCall
	rt.SetExternalPlannerGenerator(func(
		_ context.Context, gotCfg config.AgentConfig, sessionID string,
		items []agent.PlannerItem, tools []llm.ToolOption, historyIDs []string,
	) (*llm.ChatResponse, error) {
		calls = append(calls, recordedPlannerCall{
			cfg: gotCfg, sessionID: sessionID, items: items, tools: tools,
			historyID: append([]string(nil), historyIDs...),
		})
		return &llm.ChatResponse{
			Content: `{"topics":["外部 Planner 摘要"],"background":[],"progress":[],"pending":[],"agreements":[]}`,
			Model:   "acp:test",
		}, nil
	})

	history := make([]maisakaCtx.Message, 0, 30)
	for i := 0; i < 30; i++ {
		history = append(history, externalPlannerHistoryMessage(
			"c"+testItoa(i), "将被压缩的历史消息 "+testItoa(i), int64(i+1)))
	}
	rt.mu.Lock()
	rt.chatHistory = history
	rt.mu.Unlock()

	rt.compactHistoryIfNeeded(context.Background())
	require.Len(t, calls, 1, "应通过 Planner 快照调用一次外部 Planner 生成摘要")
	call := calls[0]
	assert.Equal(t, "sess-compact", call.sessionID)
	assert.True(t, call.cfg.PlannerEnabled)
	assert.Equal(t, []string{"hist-prefix"}, call.historyID)
	assert.Empty(t, call.tools, "摘要请求不得挂载工具")
	require.Len(t, call.items, 2, "原前缀 + 追加的压缩指令条目")
	assert.Equal(t, "旧 Planner 请求前缀", call.items[0].Parts[0].Text)
	assert.Contains(t, call.items[1].Parts[0].Text, "对话上下文压缩器")
	assert.Contains(t, call.items[1].Parts[0].Text, "将被压缩的历史消息")
	assert.Equal(t, llm.RoleUser, call.items[1].Role)

	rt.mu.RLock()
	compacted := append([]maisakaCtx.Message(nil), rt.chatHistory...)
	rt.mu.RUnlock()
	foundSummary := false
	for _, msg := range compacted {
		if summary, ok := msg.(*maisakaCtx.ContextSummaryMessage); ok {
			foundSummary = true
			assert.Contains(t, summary.ProcessedPlainText(), "外部 Planner 摘要")
		}
	}
	assert.True(t, foundSummary, "压缩后历史应包含外部 Planner 生成的滚动摘要")

	// 工具调用响应被拒绝，摘要失败返回错误（由调用方 fail open 保留原历史）。
	rt.SetExternalPlannerGenerator(func(
		context.Context, config.AgentConfig, string, []agent.PlannerItem,
		[]llm.ToolOption, []string,
	) (*llm.ChatResponse, error) {
		return &llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "call-1", Name: "reply"}}}, nil
	})
	_, err := rt.summarizeContextWithPlannerSnapshot(context.Background(), snapshot, "资料", 200)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "被禁止的工具调用")
}
