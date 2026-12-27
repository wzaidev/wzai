package agent

// 本文件对应 MaiBot v1.5.0 src/agent/planner.py 的 ACPPlannerSnapshot：
//   - 保存一次外接 Planner 请求当时的配置、上下文条目与稳定历史项 ID；
//   - detached snapshot 深拷贝，供回复补充器（reply_supplement）与滚动摘要
//     （context_compaction）复用同一 Planner 请求前缀与会话；
//   - 复用方只需追加新的上下文条目并使用空工具列表即可调用
//     GeneratePlannerResponse，使外部 ACP 会话命中前缀缓存并保持增量。

import (
	"context"
	"errors"

	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/llm"
)

// PlannerGenerator 是 GeneratePlannerResponse 的函数签名，便于测试注入与快照复用。
type PlannerGenerator func(
	ctx context.Context,
	cfg config.AgentConfig,
	sessionID string,
	items []PlannerItem,
	tools []llm.ToolOption,
	historyItemIDs []string,
) (*llm.ChatResponse, error)

// ACPPlannerSnapshot 是外接 Planner 成功请求前缀的可复用快照（仅驻留内存）。
type ACPPlannerSnapshot struct {
	Config         config.AgentConfig
	ContextItems   []PlannerItem
	HistoryItemIDs []string
}

// NewACPPlannerSnapshot 创建快照并立即做 detached 深拷贝，避免外部后续修改污染。
func NewACPPlannerSnapshot(cfg config.AgentConfig, items []PlannerItem, historyItemIDs []string) *ACPPlannerSnapshot {
	snapshot := &ACPPlannerSnapshot{
		Config:         cloneAgentConfig(cfg),
		ContextItems:   clonePlannerItems(items),
		HistoryItemIDs: append([]string(nil), historyItemIDs...),
	}
	return snapshot
}

// DetachedSnapshot 返回与自身完全独立的深拷贝（对应 Python detached_snapshot）。
func (s *ACPPlannerSnapshot) DetachedSnapshot() *ACPPlannerSnapshot {
	if s == nil {
		return nil
	}
	return NewACPPlannerSnapshot(s.Config, s.ContextItems, s.HistoryItemIDs)
}

// WithExtraItems 返回追加了额外上下文条目的 detached 快照。
//
// 对应 Python 复用方 `request = snapshot.request.detached_snapshot();
// request.context_items.append(...)`：不修改原快照。
func (s *ACPPlannerSnapshot) WithExtraItems(extraItems []PlannerItem) *ACPPlannerSnapshot {
	if s == nil {
		return nil
	}
	detached := s.DetachedSnapshot()
	detached.ContextItems = append(detached.ContextItems, clonePlannerItems(extraItems)...)
	return detached
}

// GenerateWith 使用该快照前缀与额外上下文调用外接 Planner（tools 通常为空）。
//
// generator 为 nil 时使用默认 GeneratePlannerResponse；传入测试注入函数可验证
// 复用请求的配置/前缀/历史 ID 与额外交互条目。
func (s *ACPPlannerSnapshot) GenerateWith(
	ctx context.Context,
	sessionID string,
	extraItems []PlannerItem,
	tools []llm.ToolOption,
	generator PlannerGenerator,
) (*llm.ChatResponse, error) {
	if s == nil {
		return nil, errors.New("外接 Planner 快照不能为空")
	}
	request := s.WithExtraItems(extraItems)
	if generator == nil {
		generator = GeneratePlannerResponse
	}
	return generator(ctx, request.Config, sessionID, request.ContextItems, tools, request.HistoryItemIDs)
}

func clonePlannerStringSlice(in []string) []string {
	if in == nil {
		return nil
	}
	return append([]string(nil), in...)
}

func clonePlannerStringMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func cloneAgentConfig(cfg config.AgentConfig) config.AgentConfig {
	out := cfg
	out.AllowUsers = clonePlannerStringSlice(cfg.AllowUsers)
	out.AllowGroups = clonePlannerStringSlice(cfg.AllowGroups)
	out.PlannerSessions = clonePlannerStringSlice(cfg.PlannerSessions)
	out.ACPArgs = clonePlannerStringSlice(cfg.ACPArgs)
	out.ACPEnv = clonePlannerStringMap(cfg.ACPEnv)
	out.Args = clonePlannerStringSlice(cfg.Args)
	out.Env = clonePlannerStringMap(cfg.Env)
	return out
}

func cloneLLMParts(parts []llm.Part) []llm.Part {
	if parts == nil {
		return nil
	}
	out := make([]llm.Part, len(parts))
	for i, part := range parts {
		out[i] = part
		if part.Arguments != nil {
			out[i].Arguments = append([]byte(nil), part.Arguments...)
		}
	}
	return out
}

func clonePlannerItems(items []PlannerItem) []PlannerItem {
	if items == nil {
		return nil
	}
	out := make([]PlannerItem, len(items))
	for i, item := range items {
		out[i] = PlannerItem{
			ItemID: item.ItemID,
			Role:   item.Role,
			Parts:  cloneLLMParts(item.Parts),
		}
		if item.Meta != nil {
			if copied, ok := deepCopyAny(item.Meta).(map[string]any); ok {
				out[i].Meta = copied
			} else {
				out[i].Meta = cloneAnyMap(item.Meta)
			}
		}
	}
	return out
}
