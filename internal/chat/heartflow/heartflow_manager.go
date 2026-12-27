// Package heartflow 移植 Python 版 src/chat/heart_flow/*。
//
// HeartflowManager 维护 session 级别的 Maisaka 心流实例（LRU 缓存），
// 委托给 Runtime 接口完成实际推理；本包不依赖 maisaka 实现。
package heartflow

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
)

// Runtime 是单个会话的 Maisaka 运行时抽象。
//
// 对应 Python：MaisakaHeartFlowChatting。
type Runtime interface {
	// Start 启动运行时。
	Start(ctx context.Context) error
	// Stop 停止运行时。
	Stop(ctx context.Context) error
	// RegisterMessage 把入站消息接入运行时上下文。
	RegisterMessage(ctx context.Context, message any) error
	// AdjustTalkFrequency 调整说话频率。
	AdjustTalkFrequency(frequency float64)
	// ClearContext 清空短期历史上下文。
	ClearContext(ctx context.Context) error
}

// SessionInfo 是创建运行时所需的会话信息。
type SessionInfo struct {
	SessionID string
	Platform  string
	IsGroup   bool
}

// RuntimeFactory 创建指定会话的运行时。
//
// 对应 Python：MaisakaHeartFlowChatting(session_id=session_id)。
type RuntimeFactory func(sessionID string) (Runtime, error)

// SessionPolicy 检查会话是否被允许创建运行实例。
//
// 对应 Python：HeartflowManager._is_session_allowed。
type SessionPolicy interface {
	IsAllowed(ctx context.Context, sessionID string) (bool, error)
}

// 防抖与缓存常量。
const (
	ActiveRetentionSeconds = 24 * 60 * 60
	MaxActiveChats         = 100
)

// HeartflowManager 管理 session 级别的 Maisaka 心流实例。
//
// 对应 Python：src/chat/heart_flow/heartflow_manager.py 的 HeartflowManager。
type HeartflowManager struct {
	mu          sync.Mutex
	chats       map[string]Runtime
	lastActive  map[string]float64
	createLocks map[string]*sync.Mutex
	factory     RuntimeFactory
	policy      SessionPolicy
	stopping    bool
	log         *logger.Logger
}

// NewHeartflowManager 创建心流管理器。
func NewHeartflowManager(factory RuntimeFactory, policy SessionPolicy) *HeartflowManager {
	return &HeartflowManager{
		chats:       make(map[string]Runtime),
		lastActive:  make(map[string]float64),
		createLocks: make(map[string]*sync.Mutex),
		factory:     factory,
		policy:      policy,
		log:         logger.Get("heartflow"),
	}
}

// PolicyDeniedError 表示适配器名单拒绝创建聊天运行实例。
//
// 对应 Python：HeartflowPolicyDeniedError。
type PolicyDeniedError struct {
	SessionID string
}

func (e *PolicyDeniedError) Error() string {
	return fmt.Sprintf("适配器名单禁止创建聊天运行实例: %s", e.SessionID)
}

// GetOrCreateHeartflowChat 获取或创建指定会话对应的运行时。
//
// 对应 Python：HeartflowManager.get_or_create_heartflow_chat。
func (m *HeartflowManager) GetOrCreateHeartflowChat(ctx context.Context, sessionID string) (Runtime, error) {
	if err := m.ensureRunning(); err != nil {
		return nil, err
	}

	m.mu.Lock()
	if chat, ok := m.chats[sessionID]; ok {
		m.touchChatLocked(sessionID)
		m.mu.Unlock()
		return chat, nil
	}
	createLock := m.getCreateLockLocked(sessionID)
	m.mu.Unlock()

	createLock.Lock()
	defer createLock.Unlock()

	// 双重检查：在持锁后再次确认。
	if err := m.ensureRunning(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	if chat, ok := m.chats[sessionID]; ok {
		m.touchChatLocked(sessionID)
		m.mu.Unlock()
		return chat, nil
	}
	m.mu.Unlock()

	if m.policy != nil {
		allowed, err := m.policy.IsAllowed(ctx, sessionID)
		if err != nil {
			return nil, fmt.Errorf("检查会话策略失败: %w", err)
		}
		if !allowed {
			return nil, &PolicyDeniedError{SessionID: sessionID}
		}
	}

	if m.factory == nil {
		return nil, fmt.Errorf("未配置运行时工厂")
	}
	chat, err := m.factory(sessionID)
	if err != nil {
		return nil, fmt.Errorf("创建心流聊天 %s 失败: %w", sessionID, err)
	}
	if err := chat.Start(ctx); err != nil {
		return nil, fmt.Errorf("启动心流聊天 %s 失败: %w", sessionID, err)
	}

	m.mu.Lock()
	m.chats[sessionID] = chat
	m.touchChatLocked(sessionID)
	m.mu.Unlock()

	m.evictOverLimitChats(ctx, sessionID)
	return chat, nil
}

func (m *HeartflowManager) ensureRunning() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopping {
		return fmt.Errorf("心流管理器正在关停，不能创建聊天运行实例")
	}
	return nil
}

func (m *HeartflowManager) getCreateLockLocked(sessionID string) *sync.Mutex {
	lock, ok := m.createLocks[sessionID]
	if !ok {
		lock = &sync.Mutex{}
		m.createLocks[sessionID] = lock
	}
	return lock
}

// touchChatLocked 记录会话最近活跃时间并维护 LRU 顺序。
//
// 对应 Python：_touch_chat（通过 OrderedDict.move_to_end 实现 LRU）。
// Go 版没有内置有序字典，这里只更新时间戳；淘汰时按时间戳排序。
func (m *HeartflowManager) touchChatLocked(sessionID string) {
	m.lastActive[sessionID] = float64(time.Now().UnixNano()) / 1e9
}

// evictOverLimitChats 当实例数量超过上限时，仅淘汰 24 小时内无消息的旧会话。
//
// 对应 Python：_evict_over_limit_chats。
func (m *HeartflowManager) evictOverLimitChats(ctx context.Context, protectedSessionID string) {
	for {
		m.mu.Lock()
		if len(m.chats) <= MaxActiveChats {
			m.mu.Unlock()
			return
		}
		target := m.findEvictableSessionLocked(protectedSessionID)
		m.mu.Unlock()
		if target == "" {
			return
		}
		m.evictChat(ctx, target, "cache_limit")
	}
}

// findEvictableSessionLocked 按 LRU 查找超过活跃保护窗口的可淘汰会话。
//
// 对应 Python：_find_evictable_session_id。
func (m *HeartflowManager) findEvictableSessionLocked(protectedSessionID string) string {
	expireBefore := float64(time.Now().UnixNano())/1e9 - ActiveRetentionSeconds
	oldestID := ""
	oldestTime := -1.0
	for sessionID, lastActive := range m.lastActive {
		if sessionID == protectedSessionID {
			continue
		}
		if lastActive > expireBefore {
			continue
		}
		if oldestID == "" || lastActive < oldestTime {
			oldestID = sessionID
			oldestTime = lastActive
		}
	}
	return oldestID
}

// evictChat 停止并移除指定会话的心流实例。
//
// 对应 Python：_evict_chat。
func (m *HeartflowManager) evictChat(ctx context.Context, sessionID, reason string) {
	m.mu.Lock()
	chat, ok := m.chats[sessionID]
	if ok {
		delete(m.chats, sessionID)
	}
	delete(m.lastActive, sessionID)
	if _, hasLock := m.createLocks[sessionID]; hasLock {
		delete(m.createLocks, sessionID)
	}
	m.mu.Unlock()

	if chat == nil {
		return
	}
	if err := chat.Stop(ctx); err != nil {
		m.log.Warnf("淘汰心流聊天 %s 失败: %v", sessionID, err)
		return
	}
	m.log.Infof("已淘汰心流聊天 %s: reason=%s", sessionID, reason)
}

// Shutdown 关闭创建入口，等待在途创建完成，再停止所有会话。
//
// 对应 Python：HeartflowManager.shutdown。
func (m *HeartflowManager) Shutdown(ctx context.Context) error {
	m.mu.Lock()
	m.stopping = true
	locks := make([]*sync.Mutex, 0, len(m.createLocks))
	for _, lock := range m.createLocks {
		locks = append(locks, lock)
	}
	chats := make([]Runtime, 0, len(m.chats))
	for _, chat := range m.chats {
		chats = append(chats, chat)
	}
	m.mu.Unlock()

	// 等待所有在途创建完成。
	for _, lock := range locks {
		lock.Lock()
		lock.Unlock()
	}

	var failures int
	for _, chat := range chats {
		if err := chat.Stop(ctx); err != nil {
			m.log.Warnf("停止心流聊天失败: %v", err)
			failures++
		}
	}

	m.mu.Lock()
	m.chats = make(map[string]Runtime)
	m.lastActive = make(map[string]float64)
	m.createLocks = make(map[string]*sync.Mutex)
	m.mu.Unlock()

	if failures > 0 {
		return fmt.Errorf("%d 个聊天运行实例未能停止", failures)
	}
	return nil
}

// ClearChatHistoryContext 停止并移除当前会话运行时，使其短期历史上下文立即失效。
//
// 对应 Python：clear_chat_history_context。返回是否曾存在运行时。
func (m *HeartflowManager) ClearChatHistoryContext(ctx context.Context, sessionID string) (bool, error) {
	m.mu.Lock()
	_, exists := m.chats[sessionID]
	m.mu.Unlock()
	if !exists {
		return false, nil
	}
	m.evictChat(ctx, sessionID, "clear_context_command")
	return true, nil
}

// ClosePolicyBlockedChats 策略变更后停止并注销被禁用的运行实例。
//
// 对应 Python：close_policy_blocked_chats。
func (m *HeartflowManager) ClosePolicyBlockedChats(ctx context.Context) error {
	if m.policy == nil {
		return nil
	}
	m.mu.Lock()
	sessionIDs := make([]string, 0, len(m.chats))
	for sessionID := range m.chats {
		sessionIDs = append(sessionIDs, sessionID)
	}
	m.mu.Unlock()

	for _, sessionID := range sessionIDs {
		allowed, err := m.policy.IsAllowed(ctx, sessionID)
		if err != nil {
			m.log.Warnf("检查会话策略失败: %v", err)
			continue
		}
		if !allowed {
			m.evictChat(ctx, sessionID, "adapter_policy_block")
		}
	}
	return nil
}

// AdjustTalkFrequency 调整指定聊天流的说话频率。
//
// 对应 Python：adjust_talk_frequency。
func (m *HeartflowManager) AdjustTalkFrequency(sessionID string, frequency float64) {
	m.mu.Lock()
	chat, ok := m.chats[sessionID]
	if ok {
		m.touchChatLocked(sessionID)
	}
	m.mu.Unlock()
	if !ok {
		m.log.Warnf("无法调整频率，未找到 session_id=%s 的聊天流", sessionID)
		return
	}
	chat.AdjustTalkFrequency(frequency)
	m.log.Infof("已调整聊天 %s 的说话频率为 %v", sessionID, frequency)
}

// ActiveChatCount 返回当前活跃的运行时数量（供监控/WebUI 使用）。
func (m *HeartflowManager) ActiveChatCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.chats)
}

// HasChat 返回指定会话是否存在运行时。
func (m *HeartflowManager) HasChat(sessionID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.chats[sessionID]
	return ok
}
