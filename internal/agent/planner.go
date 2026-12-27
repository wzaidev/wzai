// 本文件对应 Python 版 src/agent/planner.py：
// 实验性 ACP Planner —— 外部 Agent 决策，原聊天运行时执行工具。
//
// Go 版保留 Python 版的关键语义：
//   - 按聊天流持久化外部会话与已同步内容；
//   - 只把新增内容（delta）发给外部 Agent；
//   - MCP 回执仅确认决策提交，不冒充尚未执行的工具结果；
//   - 失败或取消不提交工具决策。

package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/llm"
	"github.com/maibot/maibot/internal/paths"
)

// PlannerItem 是 Planner 上下文中带稳定 ID 的一条消息。
type PlannerItem struct {
	ItemID string
	Role   llm.Role
	Parts  []llm.Part
	Meta   map[string]any
}

// PlannerItemsFromMessages 把模型消息转换为 PlannerItem。
func PlannerItemsFromMessages(messages []llm.ContentMessage) []PlannerItem {
	items := make([]PlannerItem, 0, len(messages))
	for _, message := range messages {
		items = append(items, PlannerItem{Role: message.Role, Parts: message.Parts})
	}
	return items
}

type contentKeyPayload struct {
	Role      llm.Role   `json:"role"`
	Parts     []llm.Part `json:"parts"`
	HistoryID string     `json:"history_id,omitempty"`
}

// ContentKeys 计算内容指纹；稳定历史项额外带上 history_id。
//
// 对应 Python 版 content_keys：使用排序后的紧凑 JSON，保证同一内容得到同一 key。
func ContentKeys(items []PlannerItem, historyIDs []string) []string {
	stable := make(map[string]struct{}, len(historyIDs))
	for _, id := range historyIDs {
		stable[id] = struct{}{}
	}
	keys := make([]string, 0, len(items))
	for _, item := range items {
		payload := contentKeyPayload{Role: item.Role, Parts: item.Parts}
		if _, ok := stable[item.ItemID]; ok {
			payload.HistoryID = item.ItemID
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			keys = append(keys, "")
			continue
		}
		keys = append(keys, hashString(string(raw)))
	}
	return keys
}

// SelectDelta 选择尚未同步过的内容，并返回更新后的计数。
//
// 对应 Python 版 select_delta：保留相同内容在同一上下文中的出现次数，
// 不按集合误吞重复消息；系统提示变化时重新发送全部系统消息。
func SelectDelta(items []PlannerItem, seen map[string]int, previousSystem []string, historyIDs []string, previousTransient map[string]int) ([]PlannerItem, map[string]int) {
	delta, updated, _, _ := SelectDeltaV15(items, seen, previousSystem, historyIDs, previousTransient)
	return delta, updated
}

// BuildPrompt 构造 ACP prompt 内容块。
//
// 对应 Python 版 build_prompt：保留角色及工具结果结构，图片作为 ACP 原生
// 内容发送，不把 base64 当文本。
func BuildPrompt(items []PlannerItem, policy string, imagesSupported bool) ([]PromptPart, error) {
	prompt := make([]PromptPart, 0, len(items)+1)
	if policy != "" {
		prompt = append(prompt, TextPromptPart(policy))
	}
	for _, item := range items {
		textParts := make([]llm.Part, 0, len(item.Parts))
		images := make([]PromptPart, 0)
		for _, part := range item.Parts {
			if part.Kind == llm.PartImage {
				if !imagesSupported {
					return nil, errors.New("外接 Planner 未声明图片输入能力")
				}
				mime := part.MimeType
				if mime == "" {
					mime = "image/png"
				}
				images = append(images, ImagePromptPart(mime, part.Base64))
				textParts = append(textParts, llm.TextPart("Image attached after this context item."))
				continue
			}
			textParts = append(textParts, part)
		}
		payload := map[string]any{"role": item.Role, "parts": textParts}
		if item.Meta != nil {
			payload["meta"] = item.Meta
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("序列化 Planner 上下文失败: %w", err)
		}
		prompt = append(prompt, TextPromptPart(string(raw)))
		prompt = append(prompt, images...)
	}
	return prompt, nil
}

// PlannerDecision 是一次工具决策。
type PlannerDecision struct {
	CallID    string         `json:"call_id"`
	ToolName  string         `json:"tool_name"`
	Arguments map[string]any `json:"arguments"`
}

// PlannerDecisions 收集外部 Agent 通过 MCP 提交的工具决策。
type PlannerDecisions struct {
	mu       sync.Mutex
	specs    map[string]llm.ToolOption
	order    []string
	calls    []PlannerDecision
	active   bool
	activity *ActivityEvent
}

// NewPlannerDecisions 创建决策收集器。
func NewPlannerDecisions(tools []llm.ToolOption) *PlannerDecisions {
	specs := make(map[string]llm.ToolOption, len(tools))
	order := make([]string, 0, len(tools))
	for _, tool := range tools {
		if _, exists := specs[tool.Name]; !exists {
			order = append(order, tool.Name)
		}
		specs[tool.Name] = tool
	}
	return &PlannerDecisions{specs: specs, order: order, activity: NewActivityEvent()}
}

// Activity 返回决策提交活动事件（供 Prompt 看门狗刷新）。
func (d *PlannerDecisions) Activity() *ActivityEvent { return d.activity }

// SetActive 设置是否接受决策。
func (d *PlannerDecisions) SetActive(active bool) {
	d.mu.Lock()
	d.active = active
	d.mu.Unlock()
}

// Active 返回当前是否接受决策。
func (d *PlannerDecisions) Active() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.active
}

// Calls 返回已提交的决策副本。
func (d *PlannerDecisions) Calls() []PlannerDecision {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]PlannerDecision, len(d.calls))
	copy(out, d.calls)
	return out
}

// Invoke 校验并记录一次工具决策。
//
// 返回值中的内容与 Python 版一致：只确认请求已接收，不代表工具已经执行。
func (d *PlannerDecisions) Invoke(toolName string, args map[string]any) (PlannerDecision, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.active {
		return PlannerDecision{}, errors.New("Planner 回合已结束，不能提交工具决策")
	}
	spec, ok := d.specs[toolName]
	if !ok {
		return PlannerDecision{}, fmt.Errorf("未知工具: %s", toolName)
	}
	if err := validateToolArgs(spec, args); err != nil {
		return PlannerDecision{}, err
	}
	callID, err := randomHex(16)
	if err != nil {
		return PlannerDecision{}, err
	}
	decision := PlannerDecision{CallID: callID, ToolName: toolName, Arguments: args}
	d.calls = append(d.calls, decision)
	if d.activity != nil {
		d.activity.Notify()
	}
	return decision, nil
}

// MCPListTools 实现 MCPToolProvider：返回对外部 Planner 可见的工具声明。
func (d *PlannerDecisions) MCPListTools(ctx context.Context, sessionID string) ([]map[string]any, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]map[string]any, 0, len(d.specs))
	names := d.order
	if len(names) == 0 {
		for name := range d.specs {
			names = append(names, name)
		}
	}
	for _, name := range names {
		spec, ok := d.specs[name]
		if !ok {
			continue
		}
		out = append(out, map[string]any{
			"name":        spec.Name,
			"description": spec.Description,
			"inputSchema": spec.Parameters,
		})
	}
	return out, nil
}

// MCPCallTool 实现 MCPToolProvider：仅确认决策提交，不冒充工具已执行。
func (d *PlannerDecisions) MCPCallTool(
	ctx context.Context,
	sessionID, name string,
	args map[string]any,
) (map[string]any, bool, error) {
	d.mu.Lock()
	_, known := d.specs[name]
	d.mu.Unlock()
	if !known {
		return nil, false, nil
	}
	decision, err := d.Invoke(name, args)
	if err != nil {
		return nil, true, err
	}
	return map[string]any{
		"content": []any{map[string]any{
			"type": "text",
			"text": fmt.Sprintf("Request %s accepted, NOT executed. End this turn and wait for the actual result.", decision.CallID),
		}},
		"isError": false,
	}, true, nil
}

// ToolCalls 把决策转换为 llm.ToolCall。
func (d *PlannerDecisions) ToolCalls() []llm.ToolCall {
	calls := d.Calls()
	out := make([]llm.ToolCall, 0, len(calls))
	for _, call := range calls {
		raw, err := json.Marshal(call.Arguments)
		if err != nil {
			continue
		}
		out = append(out, llm.ToolCall{ID: call.CallID, Name: call.ToolName, Arguments: raw})
	}
	return out
}

// validateToolArgs 做最小 JSON Schema 校验（required 与基本类型）。
func validateToolArgs(spec llm.ToolOption, args map[string]any) error {
	properties, _ := spec.Parameters["properties"].(map[string]any)
	required := stringSlice(spec.Parameters["required"])
	for _, key := range required {
		if _, ok := args[key]; !ok {
			return fmt.Errorf("工具 %s 缺少参数 %s", spec.Name, key)
		}
	}
	for key, value := range args {
		prop, ok := properties[key].(map[string]any)
		if !ok {
			continue
		}
		expected, _ := prop["type"].(string)
		switch expected {
		case "string":
			if _, ok := value.(string); !ok {
				return fmt.Errorf("工具 %s 参数 %s 应为字符串", spec.Name, key)
			}
		case "integer":
			if _, ok := intValue(value); !ok {
				if _, okFloat := floatValue(value); !okFloat {
					return fmt.Errorf("工具 %s 参数 %s 应为整数", spec.Name, key)
				}
			}
		case "number":
			if _, ok := floatValue(value); !ok {
				if _, okInt := intValue(value); !okInt {
					return fmt.Errorf("工具 %s 参数 %s 应为数字", spec.Name, key)
				}
			}
		case "boolean":
			if _, ok := value.(bool); !ok {
				return fmt.Errorf("工具 %s 参数 %s 应为布尔值", spec.Name, key)
			}
		case "array":
			if _, ok := asAnySlice(value); !ok {
				return fmt.Errorf("工具 %s 参数 %s 应为数组", spec.Name, key)
			}
		case "object":
			if _, ok := value.(map[string]any); !ok {
				return fmt.Errorf("工具 %s 参数 %s 应为对象", spec.Name, key)
			}
		}
	}
	return nil
}

func randomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("生成决策 ID 失败: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// stringSlice 兼容 []string 与 JSON 解码得到的 []any。
func stringSlice(v any) []string {
	switch value := v.(type) {
	case []string:
		return value
	case []any:
		out := make([]string, 0, len(value))
		for _, item := range value {
			if text, ok := item.(string); ok {
				out = append(out, text)
			}
		}
		return out
	default:
		return nil
	}
}

// PlannerPhase 是 Planner 状态机的阶段。
type PlannerPhase string

// Planner 阶段常量。
const (
	PlannerIdle     PlannerPhase = "idle"
	PlannerThinking PlannerPhase = "thinking"
	PlannerTool     PlannerPhase = "tool"
	PlannerFailed   PlannerPhase = "failed"
)

// Planner 是单聊天流的 ACP Planner 状态机。
type Planner struct {
	cfg       config.AgentConfig
	sessionID string
	state     *PlannerState

	mu        sync.Mutex
	phase     PlannerPhase
	loaded    bool
	conn      *Connection
	decisions *PlannerDecisions
	policy    string
}

// NewPlanner 使用默认状态目录创建 Planner。
func NewPlanner(cfg config.AgentConfig, sessionID string) *Planner {
	return NewPlannerWithState(cfg, sessionID, NewPlannerState(sessionID))
}

// NewPlannerWithState 使用指定状态存储创建 Planner。
func NewPlannerWithState(cfg config.AgentConfig, sessionID string, state *PlannerState) *Planner {
	return &Planner{cfg: cfg, sessionID: sessionID, state: state, phase: PlannerIdle}
}

// Phase 返回当前阶段。
func (p *Planner) Phase() PlannerPhase {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.phase
}

// SessionID 返回聊天流 ID。
func (p *Planner) SessionID() string { return p.sessionID }

// State 返回持久状态。
func (p *Planner) State() *PlannerState { return p.state }

// SetConnection 设置 ACP 连接。
func (p *Planner) SetConnection(conn *Connection) {
	p.mu.Lock()
	p.conn = conn
	p.mu.Unlock()
}

// SetPolicy 设置接入说明文本；内容变化时会重新发送。
func (p *Planner) SetPolicy(policy string) {
	p.mu.Lock()
	p.policy = policy
	p.mu.Unlock()
}

// Plan 执行一轮 Planner 请求。
func (p *Planner) Plan(ctx context.Context, items []PlannerItem, tools []llm.ToolOption, historyIDs []string) (*llm.ChatResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.phase == PlannerThinking {
		return nil, errors.New("外接 Planner 正在执行上一轮请求")
	}
	if p.conn == nil {
		return nil, errors.New("外接 Planner 尚未连接")
	}
	if !p.loaded {
		if err := p.state.Load(); err != nil {
			p.phase = PlannerFailed
			return nil, err
		}
		p.loaded = true
	}

	// 通过快照读取状态，避免直接访问 Data 字段与状态锁脱节。
	state := p.state.Snapshot()
	previousTransient := state.Transient
	delta, seen, systemKeys, transient := SelectDeltaV15(items, state.Seen, state.System, historyIDs, previousTransient)

	policyKey := hashString(p.policy)
	policy := ""
	if policyKey != state.Policy {
		policy = p.policy
	}
	prompt, err := BuildPrompt(delta, policy, p.conn.Capabilities().SupportsImage())
	if err != nil {
		p.phase = PlannerFailed
		return nil, err
	}
	if state.Pending {
		prompt = append([]PromptPart{TextPromptPart("上一轮请求在进程中断前未确认结束，执行结果未知，未重发原任务。")}, prompt...)
	}
	if len(prompt) == 0 {
		prompt = append(prompt, TextPromptPart("继续。"))
	}

	// 先记录在途状态；崩溃后仅恢复上下文，不采用上次尚未交付的工具决策。
	if err := p.state.ApplyAndSave(func(data *PlannerStateData) { data.Pending = true }); err != nil {
		p.phase = PlannerFailed
		return nil, err
	}
	p.phase = PlannerThinking
	p.decisions = NewPlannerDecisions(tools)
	p.decisions.SetActive(true)

	externalSession := state.SessionID
	if externalSession == "" {
		session, err := p.conn.OpenSession(ctx, plannerWorkspace(p.cfg), nil, "")
		if err != nil {
			p.failTurn()
			return nil, err
		}
		externalSession = session.SessionID
		if err := p.state.ApplyAndSave(func(data *PlannerStateData) { data.SessionID = externalSession }); err != nil {
			p.failTurn()
			return nil, err
		}
	}

	var text, thoughts strings.Builder
	// 订阅而不是替换全局处理器：并发 Planner 回合互不干扰。
	unsubscribe := p.conn.SubscribeUpdates(func(event UpdateEvent) {
		if event.SessionID != externalSession {
			return
		}
		switch event.Kind {
		case UpdateAgentMessageChunk:
			if event.ContentType == "text" {
				text.WriteString(event.Text)
			}
		case UpdateAgentThoughtChunk:
			if event.ContentType == "text" {
				thoughts.WriteString(event.Text)
			}
		}
	})
	defer unsubscribe()

	stopReason, err := p.conn.Prompt(ctx, externalSession, prompt)
	p.decisions.SetActive(false)
	if err != nil {
		p.failTurn()
		return nil, err
	}
	if stopReason != "end_turn" {
		p.failTurn()
		return nil, fmt.Errorf("外接 Planner 未正常完成：%s", stopReason)
	}

	response := &llm.ChatResponse{
		Content:   text.String(),
		Reasoning: thoughts.String(),
		ToolCalls: p.decisions.ToolCalls(),
		Model:     "acp:" + p.cfg.Command,
	}

	// 外部会话已经拥有本轮输出，后续聊天历史回流时不重复追加。
	for _, key := range ContentKeys(items, nil) {
		seen[key]++
	}
	if err := p.state.ApplyAndSave(func(data *PlannerStateData) {
		data.Seen = seen
		data.Policy = policyKey
		data.System = systemKeys
		data.Transient = transient
		data.Pending = false
		data.StopReason = stopReason
	}); err != nil {
		p.phase = PlannerFailed
		return nil, err
	}
	p.phase = PlannerIdle
	return response, nil
}

func (p *Planner) failTurn() {
	p.phase = PlannerFailed
	if err := p.state.ApplyAndSave(func(data *PlannerStateData) { data.Pending = true }); err != nil {
		logger.Get("agent").Warnf("保存外接 Planner 失败状态失败: %v", err)
	}
}

func plannerWorkspace(cfg config.AgentConfig) string {
	if strings.TrimSpace(cfg.WorkDir) != "" {
		return cfg.WorkDir
	}
	return paths.Data("agent", "workspace")
}
