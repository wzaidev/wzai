package app

// 本文件提供“嵌入式运行”API：让其他宿主框架（例如 wzai）把 aperson
// 当作 agent 内核启动，而不经过 cmd/maisaka 的 CLI 入口。
//
// 与 Run 的区别：
//   - Run 会阻塞等待退出信号并做完整关停；
//   - StartEmbedded 只做初始化 + 周期任务注册，生命周期由宿主控制，
//     宿主通过 Shutdown 关停、通过 InjectMessage 注入入站消息。
//
// 入站消息走与平台驱动相同的 dispatchInbound 链路（聊天流水线 + 心流 +
// 权限主体刷新），出站消息通过宿主注入的 platformio.Driver 回到宿主。

import (
	"context"
	"fmt"

	"github.com/maibot/maibot/internal/authz"
	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/notes"
	"github.com/maibot/maibot/internal/platformio"
	"github.com/maibot/maibot/internal/skills"
	"github.com/maibot/maibot/internal/visibility"
)

// EmbedOptions 控制嵌入模式的行为。
type EmbedOptions struct {
	// DisableConsole 为真时不启动终端管理控制台（宿主通常拥有 stdin）。
	DisableConsole bool
	// DisableWebUI 为真时不启动 aperson 自带 WebUI。
	DisableWebUI bool
	// DisableLegacyServer 为真时不启动 maim_message WebSocket 服务端
	// （宿主框架提供协议端时应开启，避免端口冲突）。
	DisableLegacyServer bool
	// Drivers 是宿主注入的平台驱动（在平台 IO 启动前注册）。
	Drivers []platformio.Driver
	// AgentID is the active control-plane agent bound to this runtime
	// (0 = resolve/ensure default agent from the accounts control plane).
	AgentID uint
}

// SetEmbedOptions 设置嵌入模式选项，必须在 Initialize 之前调用。
func (s *System) SetEmbedOptions(opts EmbedOptions) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.embedOpts = opts
}

// StartEmbedded 以嵌入模式初始化系统并注册周期任务。
//
// 调用方负责在退出时调用 Shutdown；ctx 取消会触发系统内部 ctx 取消，
// 但不会自动关停（与 Run 的语义不同）。
func (s *System) StartEmbedded(ctx context.Context, opts EmbedOptions) error {
	s.SetEmbedOptions(opts)
	if err := s.Initialize(ctx); err != nil {
		return err
	}
	s.ScheduleTasks(s.ctx)
	return nil
}

// InjectMessage 把一条入站消息送入 agent 流水线（聊天 + 心流）。
//
// 与平台驱动收到的消息走同一条链路：会刷新会话主体身份、
// 记录 session→route 映射，并交给 ChatBot / 心流处理。
func (s *System) InjectMessage(ctx context.Context, msg *datamodel.SessionMessage) error {
	if msg == nil {
		return fmt.Errorf("消息不能为空")
	}
	s.mu.Lock()
	w := s.Wiring
	s.mu.Unlock()
	if w == nil {
		return fmt.Errorf("系统尚未初始化（Wiring 为空）")
	}
	w.dispatchInbound(ctx, msg)
	return nil
}

// WiringReady 返回接线层是否已就绪。
func (s *System) WiringReady() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Wiring != nil
}

// RegisterDriver 在系统运行期注册一个平台驱动（嵌入模式使用）。
//
// 与 EmbedOptions.Drivers 等价，但允许宿主在拿到 bot 身份后再注册
// （例如 wzai 的适配器在连接后才上报 bot_id）。
func (s *System) RegisterDriver(ctx context.Context, driver platformio.Driver) error {
	if driver == nil {
		return fmt.Errorf("驱动不能为空")
	}
	s.mu.Lock()
	w := s.Wiring
	s.mu.Unlock()
	if w == nil {
		return fmt.Errorf("系统尚未初始化（Wiring 为空）")
	}
	return w.platform.RegisterDriver(ctx, driver)
}

// AddOperator 把某个平台的用户登记为操作员（可调用 subagent/电脑工具）。
//
// 嵌入模式下宿主通常用自身的主人/管理员名单调用它，让“帮我干活”
// 的能力对正确的人生效；普通成员仍受工具级别限制。
func (s *System) AddOperator(platform, userID string) {
	s.mu.Lock()
	w := s.Wiring
	s.mu.Unlock()
	if w == nil || w.policy == nil {
		return
	}
	if platform == "" || userID == "" {
		return
	}
	w.policy.AddOperator(platform, userID)
}

// AddAgentOperator grants operator permission scoped to one control-plane
// agent so an admin of agent A is not an operator on agent B.
func (s *System) AddAgentOperator(agentID uint, platform, userID string) {
	s.mu.Lock()
	w := s.Wiring
	s.mu.Unlock()
	if w == nil || w.policy == nil {
		return
	}
	if platform == "" || userID == "" {
		return
	}
	w.policy.AddAgentOperator(agentID, platform, userID)
}

// Notes 返回笔记服务（未启用时为 nil）。
func (s *System) Notes() *notes.Service {
	s.mu.Lock()
	w := s.Wiring
	s.mu.Unlock()
	if w == nil {
		return nil
	}
	return w.noteSvc
}

// Skills 返回技能服务（未启用时为 nil）。
func (s *System) Skills() *skills.Service {
	s.mu.Lock()
	w := s.Wiring
	s.mu.Unlock()
	if w == nil {
		return nil
	}
	return w.skillSvc
}

// Triggers 返回触发器服务（未启用时为 nil）。
func (s *System) Triggers() *TriggerService {
	s.mu.Lock()
	w := s.Wiring
	s.mu.Unlock()
	if w == nil {
		return nil
	}
	return w.triggerSvc
}

// Approval 返回命令审批门（未启用时为 nil）。
func (s *System) Approval() *authz.Gate {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	w := s.Wiring
	s.mu.Unlock()
	if w == nil {
		return nil
	}
	return w.approvalGate
}

// MemorySearch 检索长期对话记忆（未启用记忆内核时返回空）。
//
// 守嘴：宿主调用时没有“发言场合”信息，按最保守处理——只放行 public
// 可见域的记忆。宿主若知道场合，可通过 ctx 携带 visibility.Audience。
func (s *System) MemorySearch(ctx context.Context, query string, limit int) ([]contracts.MemoryHit, error) {
	if s == nil {
		return nil, nil
	}
	s.mu.Lock()
	svc := s.MemorySvc
	s.mu.Unlock()
	if svc == nil {
		return nil, nil
	}
	opts := map[string]any{}
	if aud, ok := visibility.AudienceFrom(ctx); ok {
		opts["_visibility_audience"] = aud
	}
	return svc.Kernel().Search(ctx, query, limit, opts)
}

// Review 对某个会话发起一次复盘（独立审查子代理复核最近的工作）。
//
// 对应 Hermes 的 /review。返回给调用方的是派发提示；审查结论稍后
// 通过延迟队列回到会话。
func (s *System) Review(ctx context.Context, sessionID, focus string) (string, error) {
	if s == nil {
		return "", fmt.Errorf("系统未初始化")
	}
	s.mu.Lock()
	w := s.Wiring
	s.mu.Unlock()
	if w == nil {
		return "", fmt.Errorf("系统未初始化或 Wiring 为空")
	}
	return w.reviewSession(ctx, sessionID, focus)
}

// RunTask 以子代理方式执行一个任务并返回结论（同步）。
//
// 这是宿主“让我干活”的入口：任务在独立子代理会话中完成，
// 可使用（经授权的）电脑沙盒工具；聊天循环不被阻塞。
// tools 为空时使用默认工具集。
func (s *System) RunTask(ctx context.Context, task string, tools []string) (string, error) {
	if s == nil {
		return "", fmt.Errorf("系统未初始化")
	}
	s.mu.Lock()
	w := s.Wiring
	s.mu.Unlock()
	if w == nil {
		return "", fmt.Errorf("系统尚未初始化（Wiring 为空）")
	}
	return w.runTask(ctx, task, tools)
}
