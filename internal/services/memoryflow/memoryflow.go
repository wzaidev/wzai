// Package memoryflow 提供记忆流程自动化：去抖写回管线。
//
// 对应 Python 版 src/services/memory_flow_service.py：
//   - PersonFactWritebackService  人物事实写回
//   - ChatSummaryWritebackService 聊天摘要写回
//   - MemoryAutomationService     记忆自动化协调器
//
// 设计原则：
//   - 只定义 memory kernel 接口，不导入 internal/memory
//   - 通过 MemoryKernel 接口解耦具体记忆实现
package memoryflow

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
)

// 日志器。
var log = logger.Get("memory_flow_service")

// MemoryKernel 是长期记忆内核接口，对应 Python 版 memory_service.MemoryService。
// 实际实现由 internal/memory 提供。
type MemoryKernel interface {
	// IngestSummary 写入聊天摘要。
	IngestSummary(ctx context.Context, externalID, chatID string, metadata map[string]any) (bool, error)
	// IngestText 写入文本记忆。
	IngestText(ctx context.Context, externalID, sourceType, text, chatID string, metadata map[string]any) (bool, error)
}

// SummaryGenerator 从指定会话的有界消息窗口生成增量摘要。
// 返回空字符串表示本轮没有值得写入的新事实，不属于错误。
type SummaryGenerator interface {
	GenerateSummary(ctx context.Context, sessionID string, messageLimit int, endTime time.Time) (string, error)
}

// PersonFactWritebackService 是人物事实写回服务，对应 Python 版 PersonFactWritebackService。
type PersonFactWritebackService struct {
	queue  chan factTask
	kernel MemoryKernel
}

type factTask struct {
	personName string
	fact       string
	sessionID  string
	personID   string
}

// NewPersonFactWriteback 创建人物事实写回服务。
func NewPersonFactWriteback(kernel MemoryKernel, queueSize int) *PersonFactWritebackService {
	if queueSize <= 0 {
		queueSize = 256
	}
	return &PersonFactWritebackService{queue: make(chan factTask, queueSize), kernel: kernel}
}

// Start 启动 worker。
func (s *PersonFactWritebackService) Start(ctx context.Context) {
	go s.workerLoop(ctx)
}

// Enqueue 入队一条事实写回任务。
//
// 队列满时直接丢弃并记日志（不阻塞调用方 —— 这是后台写回链路，
// 不能因为写回慢而把消息处理卡住）。
func (s *PersonFactWritebackService) Enqueue(personName, fact, sessionID, personID string) {
	select {
	case s.queue <- factTask{personName: personName, fact: fact, sessionID: sessionID, personID: personID}:
	default:
		log.Warn("人物事实写回队列已满，跳过本次")
	}
}

// workerLoop 是 worker 主循环。
func (s *PersonFactWritebackService) workerLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case task := <-s.queue:
			if err := s.handleTask(ctx, task); err != nil {
				log.Warnf("人物事实写回处理失败: %v", err)
			}
		}
	}
}

// handleTask 处理单条任务。
func (s *PersonFactWritebackService) handleTask(ctx context.Context, task factTask) error {
	if task.fact == "" || task.sessionID == "" {
		return nil
	}
	if s.kernel == nil {
		return nil
	}
	externalID := "person_fact:" + task.personID + ":" + task.fact
	metadata := map[string]any{
		"writeback_source": "memory_flow_service",
		"evidence_source":  "user_supported",
	}
	_, err := s.kernel.IngestText(ctx, externalID, "person_fact", task.fact, task.sessionID, metadata)
	return err
}

// ChatSummaryWritebackService 是聊天摘要写回服务，对应 Python 版 ChatSummaryWritebackService。
//
// 达到阈值后先由 SummaryGenerator 生成正文；只有非空摘要才调用 MemoryKernel。
// 无增量与成功写回会清零窗口计数，生成或写回失败则保留计数供后续消息触发重试。
type ChatSummaryWritebackService struct {
	mu               sync.Mutex
	queue            chan summaryTask
	states           map[string]*summaryState
	kernel           MemoryKernel
	generator        SummaryGenerator
	messageThreshold int
	// seq 是摘要触发序号（每次触发 +1），用来生成唯一的 externalID。
	seq int64
}

type summaryTask struct {
	ctx         context.Context
	sessionID   string
	userID      string
	groupID     string
	messageTime time.Time
}

type summaryState struct {
	lastTriggerMessageCount int
	lastTriggerTime         time.Time
}

// NewChatSummaryWriteback 创建聊天摘要写回服务。
func NewChatSummaryWriteback(kernel MemoryKernel, queueSize, threshold int) *ChatSummaryWritebackService {
	if queueSize <= 0 {
		queueSize = 256
	}
	if threshold <= 0 {
		threshold = 50
	}
	return &ChatSummaryWritebackService{
		queue:            make(chan summaryTask, queueSize),
		states:           map[string]*summaryState{},
		kernel:           kernel,
		messageThreshold: threshold,
	}
}

// SetSummaryGenerator 注入摘要生成器；应在 Start 前完成装配。
func (s *ChatSummaryWritebackService) SetSummaryGenerator(generator SummaryGenerator) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.generator = generator
}

// Start 启动 worker。
func (s *ChatSummaryWritebackService) Start(ctx context.Context) {
	go s.workerLoop(ctx)
}

// Enqueue 入队一条摘要写回任务。
func (s *ChatSummaryWritebackService) Enqueue(sessionID, userID, groupID string, messageTime time.Time) {
	s.EnqueueWithContext(context.Background(), sessionID, userID, groupID, messageTime)
}

// EnqueueWithContext 入队并捕获发起消息的上下文值（例如群级模型覆盖）。
// 任务在后台 worker 执行时使用 task 自带的 ctx，不用进程全局可变状态，
// 因此并发会话/群之间不会串用覆盖。
func (s *ChatSummaryWritebackService) EnqueueWithContext(ctx context.Context, sessionID, userID, groupID string, messageTime time.Time) {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case s.queue <- summaryTask{ctx: ctx, sessionID: sessionID, userID: userID, groupID: groupID, messageTime: messageTime}:
	default:
		log.Warn("聊天摘要写回队列已满，跳过本次触发")
	}
}

// workerLoop 是 worker 主循环。
func (s *ChatSummaryWritebackService) workerLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case task := <-s.queue:
			if err := s.handleTask(ctx, task); err != nil {
				log.Warnf("聊天摘要写回处理失败: %v", err)
			}
		}
	}
}

// handleTask 处理单条任务。
//
// 计数更新、失败重试与「成功/无增量后才清零」都必须在同一把锁里完成；
// 否则模型或数据库失败时，阈值前的整段聊天窗口会被丢掉。
func (s *ChatSummaryWritebackService) handleTask(ctx context.Context, task summaryTask) error {
	if task.sessionID == "" || s.kernel == nil {
		return nil
	}
	s.mu.Lock()
	state, ok := s.states[task.sessionID]
	if !ok {
		state = &summaryState{}
		s.states[task.sessionID] = state
	}
	state.lastTriggerMessageCount++
	count := state.lastTriggerMessageCount
	seq := int64(0)
	if count >= s.messageThreshold {
		// 每次触发给一个唯一序号；失败重试会产生序号空档，但不能复用去重键。
		s.seq++
		seq = s.seq
	}
	generator := s.generator
	s.mu.Unlock()
	if count < s.messageThreshold {
		return nil
	}
	if generator == nil {
		return fmt.Errorf("会话 %s 已达摘要阈值，但未配置摘要生成器", task.sessionID)
	}

	callCtx := task.ctx
	if callCtx == nil {
		callCtx = ctx
	}
	summary, err := generator.GenerateSummary(callCtx, task.sessionID, count, task.messageTime)
	if err != nil {
		return fmt.Errorf("生成会话 %s 摘要失败: %w", task.sessionID, err)
	}
	summary = strings.TrimSpace(summary)
	// 模型明确返回「无增量」也属于处理成功：清零窗口，避免每条新消息重复浪费一次模型调用。
	if summary == "" {
		s.markSummaryWindowHandled(task.sessionID)
		return nil
	}

	externalID := "chat_auto_summary:" + task.sessionID + ":" + strconv.FormatInt(seq, 10)
	metadata := map[string]any{
		"generate_from_chat":    true,
		"writeback_source":      "memory_flow_service",
		"trigger":               "message_threshold",
		"trigger_message_count": count,
		"summary":               summary,
		"timestamp":             task.messageTime,
	}
	if _, err := s.kernel.IngestSummary(ctx, externalID, task.sessionID, metadata); err != nil {
		return fmt.Errorf("写回会话 %s 摘要失败: %w", task.sessionID, err)
	}
	s.markSummaryWindowHandled(task.sessionID)
	return nil
}

// markSummaryWindowHandled 只在生成成功并处理完毕后清零该会话的待摘要计数。
func (s *ChatSummaryWritebackService) markSummaryWindowHandled(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if state, ok := s.states[sessionID]; ok {
		state.lastTriggerMessageCount = 0
		state.lastTriggerTime = time.Now()
	}
}

// MemoryAutomationService 是记忆自动化协调器，对应 Python 版 MemoryAutomationService。
type MemoryAutomationService struct {
	FactWriteback    *PersonFactWritebackService
	SummaryWriteback *ChatSummaryWritebackService
	started          bool
}

// NewMemoryAutomation 创建记忆自动化服务。
func NewMemoryAutomation(kernel MemoryKernel) *MemoryAutomationService {
	return &MemoryAutomationService{
		FactWriteback:    NewPersonFactWriteback(kernel, 256),
		SummaryWriteback: NewChatSummaryWriteback(kernel, 256, 50),
	}
}

// SetSummaryGenerator 注入聊天摘要生成器；必须在 Start 前调用。
func (m *MemoryAutomationService) SetSummaryGenerator(generator SummaryGenerator) {
	if m == nil || m.SummaryWriteback == nil {
		return
	}
	m.SummaryWriteback.SetSummaryGenerator(generator)
}

// Start 启动所有写回服务。
func (m *MemoryAutomationService) Start(ctx context.Context) {
	if m.started {
		return
	}
	m.FactWriteback.Start(ctx)
	m.SummaryWriteback.Start(ctx)
	m.started = true
}

// OnMessageSent 在消息发送成功后通知记忆自动化，对应 Python 版 on_message_sent。
func (m *MemoryAutomationService) OnMessageSent(personName, fact, sessionID, personID string) {
	if !m.started {
		return
	}
	m.FactWriteback.Enqueue(personName, fact, sessionID, personID)
}

// OnIncomingMessage 在收到消息后通知记忆自动化，对应 Python 版 on_incoming_message。
func (m *MemoryAutomationService) OnIncomingMessage(sessionID, userID, groupID string, messageTime time.Time) {
	m.OnIncomingMessageWithContext(context.Background(), sessionID, userID, groupID, messageTime)
}

// OnIncomingMessageWithContext 携带发起消息的请求上下文（例如群级模型覆盖）
// 入队，确保后台摘要生成使用该消息所在群的模型覆盖。
func (m *MemoryAutomationService) OnIncomingMessageWithContext(ctx context.Context, sessionID, userID, groupID string, messageTime time.Time) {
	if !m.started {
		return
	}
	m.SummaryWriteback.EnqueueWithContext(ctx, sessionID, userID, groupID, messageTime)
}
