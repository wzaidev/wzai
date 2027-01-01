package wzai

// 本文件对应 MaiBot v1.5.0 src/maisaka/chat_loop_service.py 的外接 Planner 接入：
//   - agent.planner_enabled + agent.planner_sessions 命中当前真实会话时，
//     Planner 请求改走 agent.GeneratePlannerResponse（外部 ACP Planner）；
//   - 外部 Planner 自动建立/恢复持久会话并按增量同步上下文，工具仍由本运行时执行；
//   - 成功请求保存 ACPPlannerSnapshot，供回复补充器与滚动摘要复用同一请求前缀；
//   - 失败直接返回错误，不回退本体 Planner（对齐上游“连接失败直接报错”语义）。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/maibot/maibot/internal/agent"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/llm"
	wzaiCtx "github.com/maibot/maibot/internal/wzai/context"
)

// ExternalPlannerGenerator 是外接 Planner 生成函数签名（默认 agent.GeneratePlannerResponse）。
type ExternalPlannerGenerator func(
	ctx context.Context,
	cfg config.AgentConfig,
	sessionID string,
	items []agent.PlannerItem,
	tools []llm.ToolOption,
	historyItemIDs []string,
) (*llm.ChatResponse, error)

// plannerBaseSystemPrompt 与本体内置 Planner 的基础系统提示保持一致。
const plannerBaseSystemPrompt = "你是 wzai 的推理引擎。"

// SetAgentConfig 注入 Agent 配置（含 planner_enabled / planner_sessions 与 ACP 连接配置）。
func (rt *Runtime) SetAgentConfig(cfg config.AgentConfig) {
	normalized := agent.NormalizeAgentConfig(cfg)
	rt.mu.Lock()
	rt.agentConfig = normalized
	rt.mu.Unlock()
}

// AgentConfig 返回当前 Agent 配置快照。
func (rt *Runtime) AgentConfig() config.AgentConfig {
	rt.mu.RLock()
	cfg := rt.agentConfig
	rt.mu.RUnlock()
	return cfg
}

// SetExternalPlannerGenerator 注入外接 Planner 生成函数（测试/高级集成使用）。
//
// 传入 nil 恢复默认 agent.GeneratePlannerResponse。
func (rt *Runtime) SetExternalPlannerGenerator(generator ExternalPlannerGenerator) {
	rt.mu.Lock()
	rt.externalPlannerGenerator = generator
	rt.mu.Unlock()
}

// ExternalPlannerEnabled 判断当前会话是否启用外接 Planner：
// 必须 planner_enabled=true 且当前 session_id 位于 planner_sessions 名单中。
//
// 与上游一致：外接 Planner 复用 agent 连接配置，但不要求 agent.enabled=true，
// 也不依赖独立 Agent 队列。
func (rt *Runtime) ExternalPlannerEnabled() bool {
	rt.mu.RLock()
	cfg := rt.agentConfig
	sessionID := rt.opts.SessionID
	rt.mu.RUnlock()
	if !cfg.PlannerEnabled {
		return false
	}
	for _, candidate := range cfg.PlannerSessions {
		if candidate == sessionID {
			return true
		}
	}
	return false
}

// PlannerRequestSnapshot 返回最近一次成功外接 Planner 请求的 detached 快照；
// 未使用外接 Planner 或尚无成功请求时返回 nil。
func (rt *Runtime) PlannerRequestSnapshot() *agent.ACPPlannerSnapshot {
	rt.mu.RLock()
	snapshot := rt.plannerSnapshot
	rt.mu.RUnlock()
	return snapshot.DetachedSnapshot()
}

// SetPlannerRequestSnapshot 注入 Planner 请求快照（回复补充器/滚动摘要复用或测试）。
func (rt *Runtime) SetPlannerRequestSnapshot(snapshot *agent.ACPPlannerSnapshot) {
	rt.mu.Lock()
	if snapshot == nil {
		rt.plannerSnapshot = nil
	} else {
		rt.plannerSnapshot = snapshot.DetachedSnapshot()
	}
	rt.mu.Unlock()
}

// GenerateWithPlannerSnapshot 使用给定快照前缀与额外上下文调用外接 Planner。
//
// 对应 Python reply_supplement.py / context/compaction.py 中：
//
//	request = snapshot.request.detached_snapshot()
//	request.context_items.append(instruction_item)
//	generate_planner_response(request.config, session_id, request.context_items, [], history_item_ids=...)
func (rt *Runtime) GenerateWithPlannerSnapshot(
	ctx context.Context,
	snapshot *agent.ACPPlannerSnapshot,
	extraItems []agent.PlannerItem,
	tools []llm.ToolOption,
) (*llm.ChatResponse, error) {
	if snapshot == nil {
		return nil, errors.New("外接 Planner 快照不能为空")
	}
	rt.mu.RLock()
	generator := rt.externalPlannerGenerator
	sessionID := rt.opts.SessionID
	rt.mu.RUnlock()
	if generator == nil {
		generator = agent.GeneratePlannerResponse
	}
	return snapshot.GenerateWith(ctx, sessionID, extraItems, tools, agent.PlannerGenerator(generator))
}

// stablePlannerHistoryItemID 为 wzai 历史消息生成跨回合稳定的 Planner Item ID。
//
// 优先使用消息自带的 ContextItemID / SessionBacked 原始 MessageID；否则用
// 来源、角色、时间戳与文本的哈希派生，保证同一历史项在增量同步中保持同一身份。
func stablePlannerHistoryItemID(msg wzaiCtx.Message) string {
	if msg == nil {
		return ""
	}
	if item := msg.ToItem(false); item != nil {
		if id := strings.TrimSpace(item.Meta.ItemID); id != "" {
			return id
		}
	}
	if backed, ok := msg.(*wzaiCtx.SessionBackedMessage); ok && backed.Original != nil {
		if id := strings.TrimSpace(backed.Original.MessageID); id != "" {
			return "msg:" + id
		}
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf(
		"%s|%s|%d|%s",
		msg.Source(), msg.Role(), msg.Timestamp().UnixNano(), msg.ProcessedPlainText(),
	)))
	return "item:" + hex.EncodeToString(sum[:12])
}

// buildExternalPlannerItems 把本体内置 Planner 的最终消息序列转换为外接 Planner
// Context Items；historyItemIDs 仅包含真实聊天历史项（稳定项），系统注入提示为临时项。
func buildExternalPlannerItems(
	history []wzaiCtx.Message,
	pp plannerPrompt,
) (items []agent.PlannerItem, historyItemIDs []string) {
	systemPrompt := pp.system
	if systemPrompt == "" {
		systemPrompt = plannerBaseSystemPrompt
	}
	items = make([]agent.PlannerItem, 0, len(history)+4)
	items = append(items, agent.PlannerItem{
		Role:  llm.RoleSystem,
		Parts: []llm.Part{llm.TextPart(systemPrompt)},
	})
	for _, msg := range history {
		if msg == nil {
			continue
		}
		role := llm.Role(msg.Role())
		if role == "" {
			role = llm.RoleUser
		}
		text := msg.ProcessedPlainText()
		if text == "" {
			continue
		}
		itemID := stablePlannerHistoryItemID(msg)
		items = append(items, agent.PlannerItem{
			ItemID: itemID,
			Role:   role,
			Parts:  []llm.Part{llm.TextPart(text)},
		})
		if itemID != "" {
			historyItemIDs = append(historyItemIDs, itemID)
		}
	}
	appendSystem := func(text string) {
		if text == "" {
			return
		}
		items = append(items, agent.PlannerItem{
			Role:  llm.RoleSystem,
			Parts: []llm.Part{llm.TextPart(text)},
		})
	}
	appendSystem(pp.memory)
	appendSystem(pp.tools)
	appendSystem(pp.skills)
	return items, historyItemIDs
}

// callExternalPlanner 执行一次外接 Planner 请求，并在成功后保存请求快照。
func (e *ReasoningEngine) callExternalPlanner(
	ctx context.Context,
	pp plannerPrompt,
	withTools bool,
) (*llm.ChatResponse, error) {
	rt := e.runtime
	rt.mu.RLock()
	history := rt.chatHistory
	cfg := rt.agentConfig
	generator := rt.externalPlannerGenerator
	sessionID := rt.opts.SessionID
	rt.mu.RUnlock()

	items, historyItemIDs := buildExternalPlannerItems(history, pp)
	var tools []llm.ToolOption
	if withTools && rt.toolsAvailable() {
		tools = rt.allToolOptions()
	}
	snapshot := agent.NewACPPlannerSnapshot(cfg, items, historyItemIDs)
	if generator == nil {
		generator = agent.GeneratePlannerResponse
	}
	resp, err := generator(ctx, snapshot.Config, sessionID, snapshot.ContextItems, tools, snapshot.HistoryItemIDs)
	if err != nil {
		return nil, err
	}
	rt.mu.Lock()
	rt.plannerSnapshot = snapshot
	rt.mu.Unlock()
	return resp, nil
}
