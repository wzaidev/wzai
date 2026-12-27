// 本文件对应 Python 版 src/agent/service.py：
// 外接 Agent 接口的生命周期（启动/关停/崩溃重启）、任务队列与状态查询。
//
// Go 版按任务要求提供精简对外接口：
//   - New(cfg config.AgentConfig) *Service
//   - Start(ctx) / Stop(ctx) error
//   - Available() bool
//   - Ask(ctx, sessionID, prompt string) (string, error)
//
// 崩溃重启带指数退避，超时统一取 cfg.TimeoutSeconds。

package agent

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/authz"
	message "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/paths"
)

// AgentName 是 Agent 服务对外展示的名称。
const AgentName = "wzai 的 Agent"

// AgentID 是独立 Agent 的固定身份。
const AgentID = "__wzai_agent__"

// 重启退避参数。
const (
	restartBaseDelay = 500 * time.Millisecond
	restartMaxDelay  = 30 * time.Second
)

// Service 是外接 Agent 服务。
type Service struct {
	cfg config.AgentConfig
	log *logger.Logger

	root      string
	transport TransportFactory

	// approver 是外部 Agent 权限请求的人工授权入口（命令审批门）。
	//
	// 为 nil 时：所有 session/request_permission 一律**失败关闭** ✓。
	approver PermissionApprover
	// approvalWait 是等待操作员批准权限请求的最长时间；<=0 用默认值。
	approvalWait time.Duration

	mu         sync.RWMutex
	conn       *Connection
	caps       *Capabilities
	sessionIDs map[string]string
	history    *History
	closed     bool
	started    bool

	// 运行状态（对应 Python 版 paused/error）。
	paused bool
	err    string

	// 崩溃重启计数。
	restarts int

	// stopCh 用于通知后台重启协程退出，避免服务停止后仍被重新拉起。
	stopOnce sync.Once
	stopCh   chan struct{}
	// wake 是队列调度器的非阻塞唤醒信号（对应 Python 版 service._wake）。
	wake chan struct{}

	// ---- MaiBot v1.5.0 服务运行时增量 ----
	acp                  *AcpAgent
	runCancel            context.CancelFunc
	runDone              chan struct{}
	activeTurns          map[string]*serviceActiveTurn
	resettingScopes      map[string]int
	manualPause          bool
	acpTransportFactory  func(ctx context.Context, cfg config.AgentConfig, cwd string, mcpPort *int) (Transport, error)
	policyProvider       func() string
	contextProvider      func() string
	failureReporter      func(*AgentTurnError)
	internalTaskEnqueuer InternalTaskEnqueuer

	provider *AgentToolProvider
}

// New 创建 Agent 服务；未指定数据目录时使用 data/agent。
func New(cfg config.AgentConfig) *Service {
	cfg = NormalizeAgentConfig(cfg)
	if cfg.TimeoutSeconds <= 0 {
		cfg.TimeoutSeconds = 60
	}
	if cfg.ACPTimeout <= 0 {
		cfg.ACPTimeout = cfg.TimeoutSeconds
	}
	if cfg.MaxHistoryMessages <= 0 {
		cfg.MaxHistoryMessages = 40
	}
	root := strings.TrimSpace(cfg.ACPCwd)
	if root == "" {
		root = paths.Data("agent")
	}
	svc := &Service{
		cfg:             cfg,
		log:             logger.Get("agent"),
		root:            root,
		sessionIDs:      make(map[string]string),
		history:         NewHistory(root, cfg.MaxHistoryMessages),
		stopCh:          make(chan struct{}),
		wake:            make(chan struct{}, 1),
		activeTurns:     map[string]*serviceActiveTurn{},
		resettingScopes: map[string]int{},
	}
	svc.provider = NewAgentToolProvider(svc)
	return svc
}

// NewWithTransportFactory 使用自定义传输工厂（测试注入内存管道）。
func NewWithTransportFactory(cfg config.AgentConfig, factory TransportFactory) *Service {
	svc := New(cfg)
	svc.transport = factory
	return svc
}

// Config 返回服务配置副本。
func (s *Service) Config() config.AgentConfig { return s.cfg }

// History 返回执行记录。
func (s *Service) History() *History { return s.history }

// Provider 返回 Agent 工具提供者。
func (s *Service) Provider() *AgentToolProvider { return s.provider }

// SetPermissionApprover 注入外部 Agent 权限请求的人工授权入口。
//
// 生产上注入的是**命令审批门**（internal/authz.Gate）——
// 于是 ACP 权限请求会出现在操作员已经在用的那个待办列表里 ✓。
// 没注入时，外部 Agent 的权限请求一律**失败关闭** ✓。
//
// 可以在连接建立**之后**调用（内部走运行期解析）✓ ——
// 因为 Agent 服务往往在接线层装配完之前就启动了。
func (s *Service) SetPermissionApprover(a PermissionApprover) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.approver = a
	s.mu.Unlock()
}

// SetPermissionWait 设置等待操作员批准权限请求的最长时间；<=0 用默认值。
func (s *Service) SetPermissionWait(wait time.Duration) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.approvalWait = wait
	s.mu.Unlock()
}

// currentApprover 返回当前的授权入口（可能为 nil ⇒ 失败关闭）。
func (s *Service) currentApprover() PermissionApprover {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.approver
}

// serviceApprover 让连接在**运行期**也能拿到审批门。
//
// 为什么需要：Agent 服务在启动时就建立了连接，而审批门往往更晚才注入
// （接线层装配顺序决定）。若把闸门**拷贝**进连接，注入就会失效 ⇒
// 权限请求永远失败关闭（安全，但功能不可用）。
// 这里改成运行期解析 ⇒ 什么时候注入都生效 ✓。
type serviceApprover struct{ svc *Service }

func (a serviceApprover) Submit(req authz.PendingRequest) string {
	gate := a.svc.currentApprover()
	if gate == nil {
		return ""
	}
	return gate.Submit(req)
}

func (a serviceApprover) Wait(ctx context.Context, id string, timeout time.Duration) (authz.Decision, error) {
	gate := a.svc.currentApprover()
	if gate == nil {
		return authz.Decision{}, errors.New("审批通道不可用")
	}
	return gate.Wait(ctx, id, timeout)
}

// Root 返回数据目录。
func (s *Service) Root() string { return s.root }

// Available 返回 Agent 是否已启用且连接可用。
//
// ⚠️ **暂停时返回 false** ✓：以前 `paused` 完全不参与判定 ⇒
// 「暂停」这个开关形同虚设 ✗（外接 Agent 该停的时候照样被调用 ✗）。
func (s *Service) Available() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg.Enabled && !s.closed && !s.paused &&
		s.conn != nil && s.conn.Failure() == nil
}

// Enabled 返回配置是否启用。
func (s *Service) Enabled() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg.Enabled
}

// State 返回服务状态快照。
func (s *Service) State() map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	sessionIDs := make(map[string]string, len(s.sessionIDs))
	for key, value := range s.sessionIDs {
		sessionIDs[key] = value
	}
	external := ""
	if len(sessionIDs) > 0 {
		for _, value := range sessionIDs {
			external = value
			break
		}
	}
	available := s.cfg.Enabled && !s.closed && !s.paused &&
		s.conn != nil && s.conn.Failure() == nil
	return map[string]any{
		"enabled":             s.cfg.Enabled,
		"name":                AgentName,
		"agent_id":            AgentID,
		"backend":             "acp",
		"running":             s.conn != nil,
		"available":           available,
		"paused":              s.paused,
		"error":               s.err,
		"restarts":            s.restarts,
		"external_session_id": external,
	}
}

// Status 返回全局状态快照（对齐 Python 版 status()）。
func (s *Service) Status() map[string]any { return s.StatusForChat(nil) }

// Start 启动服务：加载历史与运行态、初始化旧版兼容连接（仅注入传输工厂时）、
// 启动新 AcpAgent 队列调度运行时。
func (s *Service) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return nil
	}
	if !s.cfg.Enabled {
		s.mu.Unlock()
		return errors.New("Agent 未启用（agent.enabled）")
	}
	s.started = true
	s.closed = false
	s.mu.Unlock()

	if err := s.history.Load(); err != nil {
		s.markStartFailed(err)
		return err
	}
	if err := s.loadAndApplyRuntimeState(); err != nil {
		s.markStartFailed(err)
		return err
	}
	// 旧版兼容路径：仅当注入了旧 TransportFactory（既有测试夹具）时预建直接连接；
	// 真实运行由新 AcpAgent 调度器按需连接。
	if s.transport != nil {
		if _, err := s.connect(ctx, ""); err != nil {
			s.markStartFailed(err)
			return err
		}
	}
	if err := s.startV15Runtime(); err != nil {
		if s.transport != nil {
			s.mu.Lock()
			conn := s.conn
			s.conn = nil
			s.mu.Unlock()
			if conn != nil {
				_ = conn.Close()
			}
		}
		s.markStartFailed(err)
		return err
	}
	s.log.Infof("外接 Agent 已启动（command=%s）", s.cfg.ACPCommand)
	return nil
}

// markStartFailed 记录启动失败原因并复位启动标记，允许调用方重试 Start。
func (s *Service) markStartFailed(err error) {
	s.mu.Lock()
	s.started = false
	s.closed = true
	if err != nil {
		s.err = err.Error()
	}
	s.mu.Unlock()
}

// Stop 停止服务并关闭新 AcpAgent 运行时与旧版兼容连接。
func (s *Service) Stop(ctx context.Context) error {
	// 通知后台重启协程退出，避免 Stop 之后连接又被重新拉起。
	s.stopOnce.Do(func() { close(s.stopCh) })

	s.mu.Lock()
	conn := s.conn
	s.conn = nil
	s.closed = true
	s.started = false
	sessions := make([]string, 0, len(s.sessionIDs))
	for _, sessionID := range s.sessionIDs {
		sessions = append(sessions, sessionID)
	}
	s.sessionIDs = make(map[string]string)
	s.mu.Unlock()
	s.Wake()

	firstErr := s.stopV15Runtime(ctx)

	if conn != nil {
		// 尝试关闭外部会话（能力允许时），避免对端会话一直不结束。
		base := context.Background()
		if ctx != nil {
			base = context.WithoutCancel(ctx)
		}
		closeCtx, cancel := context.WithTimeout(base, 2*time.Second)
		for _, sessionID := range sessions {
			if err := conn.CloseSession(closeCtx, sessionID, 2*time.Second); err != nil {
				s.log.Warnf("关闭外部 Agent 会话 %s 失败: %v", sessionID, err)
			}
		}
		cancel()
		if err := conn.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// connect 建立连接并打开/恢复会话，返回会话 ID。
func (s *Service) connect(ctx context.Context, sessionID string) (string, error) {
	factory := s.transport
	if factory == nil {
		factory = func(ctx context.Context) (Transport, error) {
			return StartStdioTransport(s.cfg)
		}
	}
	transport, err := factory(ctx)
	if err != nil {
		return "", err
	}

	s.mu.RLock()
	approvalWait := s.approvalWait
	s.mu.RUnlock()

	conn := NewConnection(transport, ConnectionOptions{
		Timeout:    time.Duration(s.cfg.ACPTimeout * float64(time.Second)),
		ClientName: "wzai-agent",
		// 运行期解析 ⇒ 审批门什么时候注入都生效 ✓；
		// 没注入时 currentApprover 返回 nil ⇒ 权限请求失败关闭 ✓。
		Approver:     serviceApprover{svc: s},
		ApprovalWait: approvalWait,
		OnUpdate: func(event UpdateEvent) {
			s.handleUpdate(event)
		},
	})

	caps, err := conn.Initialize(ctx, 0)
	if err != nil {
		_ = conn.Close()
		return "", err
	}
	if sessionID != "" && !caps.SupportsResume() {
		_ = conn.Close()
		return "", errors.New("外部 Agent 未声明 session/resume 能力，不能恢复已记录的会话")
	}

	cwd := strings.TrimSpace(s.cfg.ACPCwd)
	if cwd == "" {
		cwd = paths.Data("agent", "workspace")
	} else if !filepath.IsAbs(cwd) {
		cwd = filepath.Join(paths.InstanceRoot(), cwd)
	}
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		_ = conn.Close()
		return "", fmt.Errorf("创建 ACP 工作目录失败: %w", err)
	}

	session, err := conn.OpenSession(ctx, cwd, nil, sessionID)
	if err != nil {
		_ = conn.Close()
		return "", err
	}
	if err := conn.SelectModel(ctx, "", session); err != nil {
		_ = conn.Close()
		return "", err
	}

	s.mu.Lock()
	s.conn = conn
	s.caps = caps
	s.sessionIDs[session.SessionID] = session.SessionID
	s.mu.Unlock()

	// 连接异常退出时安排重启。
	go s.watch(conn)
	return session.SessionID, nil
}

// watch 监控连接失败并带退避重启。
func (s *Service) watch(conn *Connection) {
	<-conn.Done()
	s.mu.RLock()
	current := s.conn == conn
	closing := s.closed
	s.mu.RUnlock()
	if !current || closing {
		return
	}
	s.log.Warnf("外接 Agent 连接断开：%v", conn.Failure())
	s.mu.Lock()
	if s.conn == conn {
		s.conn = nil
	}
	s.restarts++
	// 在锁内读取重启次数：并发重启协程可能同时修改该计数。
	restarts := s.restarts
	s.mu.Unlock()

	delay := restartBaseDelay << uint(min(restarts, 6))
	if delay > restartMaxDelay {
		delay = restartMaxDelay
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-s.stopCh:
		// 服务已停止，不再重连。
		return
	}

	// 退避期间服务可能被停止，这里再确认一次。
	s.mu.RLock()
	closed := s.closed
	s.mu.RUnlock()
	if closed {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(s.cfg.ACPTimeout*float64(time.Second)))
	defer cancel()
	if _, err := s.connect(ctx, ""); err != nil {
		s.mu.Lock()
		s.err = err.Error()
		s.mu.Unlock()
		s.log.Errorf("外接 Agent 重启失败：%v", err)
	}
}

// handleUpdate 处理 session/update：把内容写入执行记录。
func (s *Service) handleUpdate(event UpdateEvent) {
	msg := event.SessionMessage(event.SessionID)
	record := HistoryRecord{
		ID:    newUUID(),
		Kind:  "step",
		Items: []HistoryItem{{Parts: partsFromComponents(msg.RawMessage)}},
	}
	if err := s.history.Append(record); err != nil {
		s.log.Debugf("写入 Agent 执行记录失败: %v", err)
	}
}

// Ask 发送一轮 prompt 并等待完整回复。
//
// 对应 Python 版 run_turn 的同步视角：session/prompt 的流式片段会累积，
// 返回 stopReason=end_turn 时的完整文本。
func (s *Service) Ask(ctx context.Context, sessionID, prompt string) (string, error) {
	s.mu.RLock()
	conn := s.conn
	external := s.sessionIDs[sessionID]
	paused := s.paused
	s.mu.RUnlock()
	if conn == nil {
		return "", errors.New("Agent 未启动，请先调用 Start")
	}
	if paused {
		// ⚠️ 暂停时**明确拒绝** ✓：以前 `paused` 完全不参与判定 ⇒
		// 「暂停」这个开关形同虚设 ✗（外接 Agent 该停的时候照样被调用 ✗）。
		return "", errors.New("Agent 已暂停，已拒绝本次调用")
	}
	if external == "" {
		// 首次接触该聊天流：复用默认外部会话。
		s.mu.RLock()
		for _, value := range s.sessionIDs {
			external = value
			break
		}
		s.mu.RUnlock()
	}
	if external == "" {
		return "", errors.New("外部会话不存在")
	}

	var text strings.Builder
	// 使用订阅而不是替换全局处理器：并发 Ask 各自持有独立订阅，
	// 不会互相覆盖处理器导致流式片段丢失。
	unsubscribe := conn.SubscribeUpdates(func(event UpdateEvent) {
		if event.SessionID != external {
			return
		}
		if event.Kind == UpdateAgentMessageChunk && event.ContentType == "text" {
			// 流式片段必须原样保存；完整响应的归一化会吞掉片段间的空格和换行。
			text.WriteString(event.Text)
		}
	})
	defer unsubscribe()

	stopReason, err := conn.Prompt(ctx, external, []PromptPart{TextPromptPart(prompt)})
	if err != nil {
		return "", err
	}
	if stopReason != "end_turn" {
		return text.String(), fmt.Errorf("外接 Agent 未正常完成：%s（已有输出保留，原任务不会自动重发）", stopReason)
	}
	return text.String(), nil
}

// EnqueueRelay 记录一条来自聊天侧的传话，返回入队回执。
func (s *Service) EnqueueRelay(text string) HistoryRecord {
	record := HistoryRecord{
		ID:   newUUID(),
		Kind: "user",
		Items: []HistoryItem{{Parts: []HistoryPart{{
			Type: "text",
			Text: text,
		}}}},
	}
	if err := s.history.Append(record); err != nil {
		s.log.Debugf("写入 Agent 传话记录失败: %v", err)
	}
	return record
}

// Pause 暂停处理（保留队列）。
//
// ⚠️ **这个函数以前是「写了但没人看」** ✗✗：`paused` 只被 `State()` 读去显示，
// `Available()` 与 `Ask()` **都不看它** ⇒ 暂停完全不生效 ✗
// （外接 Agent 该停的时候照样被调用 ⇒ **暂停是一个假的安全开关** ✗✗）。
// ⇒ 现在 `Available()` / `Ask()` 都检查它 ✓（见下面两处 ✓）。
func (s *Service) Pause() {
	s.mu.Lock()
	s.paused = true
	s.manualPause = true
	agent := s.acp
	s.mu.Unlock()
	if agent != nil {
		s.cancelAllTurns(agent)
	}
	_ = s.persistRuntime()
	s.Wake()
}

// Resume 恢复处理并清除错误。
func (s *Service) Resume() {
	s.mu.Lock()
	s.paused = false
	s.err = ""
	s.manualPause = false
	s.mu.Unlock()
	_ = s.persistRuntime()
	s.Wake()
}

// Paused 返回服务是否处于暂停状态。
func (s *Service) Paused() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.paused
}

// Closing 报告服务是否已停止/关闭（供 ACP 取消宽限期判断）。
func (s *Service) Closing() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.closed
}

// Wake 发送非阻塞的队列调度唤醒信号。
func (s *Service) Wake() {
	if s == nil || s.wake == nil {
		return
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// WakeChan 返回队列调度唤醒通道（只读）。
func (s *Service) WakeChan() <-chan struct{} {
	if s == nil {
		return nil
	}
	return s.wake
}

// partsFromComponents 把消息组件转换为执行记录内容块。
func partsFromComponents(seq *message.MessageSequence) []HistoryPart {
	if seq == nil {
		return nil
	}
	parts := make([]HistoryPart, 0, len(seq.Components))
	for _, component := range seq.Components {
		switch c := component.(type) {
		case *message.TextComponent:
			parts = append(parts, HistoryPart{Type: "text", Text: c.Text})
		case *message.ImageComponent:
			parts = append(parts, HistoryPart{
				Type:     "image",
				MIMEType: "image/" + DetectImageMIME(c.BinaryData),
				Text:     base64.StdEncoding.EncodeToString(c.BinaryData),
			})
		}
	}
	return parts
}

// newUUID 生成随机十六进制 ID。
func newUUID() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}
