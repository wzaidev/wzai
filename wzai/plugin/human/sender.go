package human

// 本文件实现 agent → wzai 的出站投递（把回复送回真实平台）。

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/wzai/wzai"
	"github.com/wzai/wzai/core"
	humanagent "github.com/wzai/wzai/pkg/agent"
)

// humanSender 把 agent 回复投递回 wzai 适配器。
type humanSender struct {
	ctx *wzai.Context
	log *slog.Logger
}

// Send 实现 agent.Sender。
func (s *humanSender) Send(ctx context.Context, target humanagent.Target, msg humanagent.OutboundMessage) (string, error) {
	bot := s.findBot(target)
	if bot == nil {
		return "", fmt.Errorf("human: 找不到适配器 %s 的在线 bot（bot_id=%s）", target.Adapter, target.BotID)
	}
	segments := make([]core.Segment, 0, 3)
	if msg.ReplyTo != "" {
		segments = append(segments, core.S.Reply(msg.ReplyTo))
	}
	if len(msg.ImageData) > 0 {
		mime := msg.Mime
		if mime == "" {
			mime = "image/png"
		}
		segments = append(segments, core.S.ImageBytes(msg.ImageData, mime))
	}
	if msg.Text != "" {
		segments = append(segments, core.S.Text(msg.Text))
	}
	if len(segments) == 0 {
		return "", nil
	}

	dest := core.MessageTarget{Type: "private", UserID: target.UserID}
	if target.GroupID != "" {
		dest = core.MessageTarget{Type: "group", GroupID: target.GroupID}
	}
	sent, err := bot.SendMessage(dest, &core.Message{Segments: segments})
	if err != nil {
		return "", err
	}
	if sent == nil {
		return "", nil
	}
	return sent.MessageID, nil
}

// findBot 按 adapter + bot_id 查找 bot（bot_id 为空时取该适配器第一个）。
func (s *humanSender) findBot(target humanagent.Target) *core.Bot {
	for _, bot := range s.ctx.Bots() {
		if bot == nil || !strings.EqualFold(bot.Adapter, target.Adapter) {
			continue
		}
		if target.BotID != "" && bot.ID != target.BotID {
			continue
		}
		return bot
	}
	return nil
}

// Service 暴露给其他 wzai 插件。
type Service struct {
	Runtime       *humanagent.Runtime
	DisableWebUI  bool
	AgentsSummary func() map[string]any
	AgentStatus   func(agentID uint) map[string]any
}

// AgentsStatus 返回多 Agent 在线/路由状态摘要（单 Agent 也包含默认 Agent）。
func (s *Service) AgentsStatus() map[string]any {
	if s == nil || s.AgentsSummary == nil {
		return nil
	}
	return s.AgentsSummary()
}

// Status 返回 agent 内核状态。
func (s *Service) Status() humanagent.Status {
	if s == nil || s.Runtime == nil {
		return humanagent.Status{}
	}
	return s.Runtime.Status()
}

// Health 返回 human 插件的非敏感健康摘要（供宿主聚合与 WebUI 健康检查）。
func (s *Service) Health() map[string]any {
	st := s.Status()
	loaded := s != nil && s.Runtime != nil
	status := "unavailable"
	if loaded {
		if st.Running {
			status = "running"
		} else {
			status = "stopped"
		}
	}
	webuiEnabled := loaded && !s.DisableWebUI
	out := map[string]any{
		"plugin":         pluginName,
		"loaded":         loaded,
		"running":        st.Running,
		"status":         status,
		"instance":       st.Instance,
		"webui":          webuiEnabled,
		"drivers":        st.Drivers,
		"uptime_seconds": int64(st.Uptime.Seconds()),
	}
	if s != nil && s.AgentsSummary != nil {
		out["agents"] = s.AgentsSummary()
	}
	return out
}

// Inject 允许其他插件直接注入消息。
func (s *Service) Inject(ctx context.Context, msg humanagent.InboundMessage) error {
	if s == nil || s.Runtime == nil {
		return fmt.Errorf("human: 服务未就绪")
	}
	return s.Runtime.Inject(ctx, msg)
}

// AddOperator 允许其他插件登记 aperson 操作员。
func (s *Service) AddOperator(platform, userID string) {
	if s == nil || s.Runtime == nil {
		return
	}
	s.Runtime.AddOperator(platform, userID)
}

// AddAgentOperator 允许其他插件登记限定到某个 Agent 的操作员。
func (s *Service) AddAgentOperator(agentID uint, platform, userID string) {
	if s == nil || s.Runtime == nil {
		return
	}
	s.Runtime.AddAgentOperator(agentID, platform, userID)
}

// ReloadModelConfig 重新读取 model_config.toml 并热重载运行的 LLM 管理器。
func (s *Service) ReloadModelConfig() error {
	if s == nil || s.Runtime == nil {
		return fmt.Errorf("human: 服务未就绪")
	}
	return s.Runtime.ReloadModelConfig()
}

// Runtime 返回底层内核（高级用法）。
func (s *Service) Agent() *humanagent.Runtime {
	if s == nil {
		return nil
	}
	return s.Runtime
}
