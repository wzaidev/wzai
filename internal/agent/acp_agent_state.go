package agent

// 本文件对应 MaiBot v1.5.0 src/agent/acp_agent.py 的状态核心（第一批）：
//   - AcpAgent 聚合状态与会话注册表（按 scope 隔离 + OrderedDict 语义 LRU）；
//   - 回合令牌 / 取消回执 / 取消结果共享；
//   - 状态持久化 load/save/retractEnqueue/saveRollbackBestEffort；
//   - 队列 enqueue/record/remove_unclaimed_batch/pop_queued_task/cancel_queued；
//   - 会话控制 set_session_mode/set_session_config 与 tracker 单一事实来源；
//   - AcpPermissionHost / AcpPermissionDeliveryHost 委托接口实现。
//
// 连接池管理、connect、run_turn/run_batch 与 session/update 主处理在后续批次移植。

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	message "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/paths"
)

const (
	legacyPendingKey = "__legacy__"
	// LegacyPendingKey 暴露给测试/后续代码。
	LegacyPendingKey = legacyPendingKey
)

// AcpAgent 是独立 ACP Agent 的多会话/队列/审批运行时。
type AcpAgent struct {
	backend string

	service *Service
	history *History
	tracker *AgentTaskTracker
	config  config.AgentConfig

	connectMu    sync.Mutex
	mu           sync.Mutex
	inbox        []map[string]any
	pendingTurns map[string]map[string]any
	pendingOrder []string
	backends     map[string]any
	backendState map[string]any
	sessions     map[string]*ScopeSession
	sessionOrder []string
	abandoned    map[string]struct{}
	unclosed     map[string]struct{}
	pendingSlots map[string]struct{}
	activeTurns  map[string]*AcpActiveTurn
	turnChats    map[string][]string
	connection   *Connection
	mcpServer    any
	mcpCleanup   func() error
	mount        map[string]any
	// transportFactory / mountFactory 允许测试与宿主注入传输与工具挂载。
	transportFactory func(ctx context.Context, cfg config.AgentConfig, cwd string, mcpPort *int) (Transport, error)
	mountFactory     func() (map[string]any, error)
	// policyProvider / contextProvider / closingProvider 由宿主 Service 注入。
	policyProvider  func() string
	contextProvider func() string
	closingProvider func() bool
	remoteCwd       string
	workspaceCwd    string
	capabilities    map[string]any
	connectedSID    string
	saveWriteSeq    int
	permissions     *AcpPermissionController
	log             *logger.Logger
	now             func() time.Time
	recycleFlag     bool
	reapTasks       map[string]any
	cleanupTasks    map[string]any
	permitDeliver   bool
}

var (
	_ AcpPermissionHost         = (*AcpAgent)(nil)
	_ AcpPermissionDeliveryHost = (*AcpAgent)(nil)
)

// NewAcpAgent 创建独立 ACP Agent；共享 Service 的配置与数据根目录。
func NewAcpAgent(service *Service) *AcpAgent {
	cfg := config.DefaultAgentConfig()
	root := paths.Data("agent")
	if service != nil {
		cfg = NormalizeAgentConfig(service.Config())
		if strings.TrimSpace(service.Root()) != "" {
			root = service.Root()
		}
	} else {
		cfg = NormalizeAgentConfig(cfg)
	}
	a := &AcpAgent{
		backend:      "acp",
		service:      service,
		history:      NewAgentHistory(root),
		tracker:      NewAgentTaskTracker(MaxRecentTasks),
		config:       cfg,
		inbox:        []map[string]any{},
		pendingTurns: map[string]map[string]any{},
		pendingOrder: []string{},
		backends:     map[string]any{},
		backendState: map[string]any{},
		sessions:     map[string]*ScopeSession{},
		sessionOrder: []string{},
		abandoned:    map[string]struct{}{},
		unclosed:     map[string]struct{}{},
		pendingSlots: map[string]struct{}{},
		activeTurns:  map[string]*AcpActiveTurn{},
		turnChats:    map[string][]string{},
		capabilities: map[string]any{},
		log:          logger.Get("agent.acp"),
		now:          time.Now,
		reapTasks:    map[string]any{},
		cleanupTasks: map[string]any{},
	}
	a.permissions = NewAcpPermissionController(a)
	return a
}

// Backend 返回后端名（acp）。
func (a *AcpAgent) Backend() string { return a.backend }

// Config 返回 Agent 自己的配置副本。
func (a *AcpAgent) Config() config.AgentConfig { return a.config }

// History 返回执行记录。
func (a *AcpAgent) History() *History { return a.history }

// Tracker 返回任务台账（AcpPermissionHost 接口）。
func (a *AcpAgent) Tracker() *AgentTaskTracker { return a.tracker }

// Permissions 返回权限控制器。
func (a *AcpAgent) Permissions() *AcpPermissionController { return a.permissions }

// SetConnection 设置当前连接（供后续连接层与测试使用）。
func (a *AcpAgent) SetConnection(conn *Connection) {
	a.mu.Lock()
	a.connection = conn
	a.mu.Unlock()
}

// SetTransportFactory 注入 ACP 传输工厂（默认 OpenACPTransport）。
func (a *AcpAgent) SetTransportFactory(
	factory func(ctx context.Context, cfg config.AgentConfig, cwd string, mcpPort *int) (Transport, error),
) {
	a.mu.Lock()
	a.transportFactory = factory
	a.mu.Unlock()
}

// SetMountFactory 注入 MCP 工具挂载工厂与可选清理函数（默认内置 MCP stdio 挂载）。
func (a *AcpAgent) SetMountFactory(factory func() (map[string]any, error), cleanup func() error) {
	a.mu.Lock()
	a.mountFactory = factory
	a.mcpCleanup = cleanup
	a.mu.Unlock()
}

// SetPolicyProvider 注入每轮系统策略文本提供器（对应 service.policy()）。
func (a *AcpAgent) SetPolicyProvider(fn func() string) {
	a.mu.Lock()
	a.policyProvider = fn
	a.mu.Unlock()
}

// SetContextProvider 注入每轮环境上下文文本提供器（对应 service.context()）。
func (a *AcpAgent) SetContextProvider(fn func() string) {
	a.mu.Lock()
	a.contextProvider = fn
	a.mu.Unlock()
}

// SetClosingProvider 注入服务关停状态报告器（对应 service._closing）。
func (a *AcpAgent) SetClosingProvider(fn func() bool) {
	a.mu.Lock()
	a.closingProvider = fn
	a.mu.Unlock()
}

func (a *AcpAgent) policyText() string {
	a.mu.Lock()
	fn := a.policyProvider
	a.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return ""
}

func (a *AcpAgent) contextText() string {
	a.mu.Lock()
	fn := a.contextProvider
	a.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return ""
}

func (a *AcpAgent) serviceClosing() bool {
	a.mu.Lock()
	fn := a.closingProvider
	service := a.service
	a.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return service != nil && service.Closing()
}

// Connection 返回当前连接。
func (a *AcpAgent) Connection() *Connection {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.connection
}

// SetCapabilities 保存 initialize 返回的 agentCapabilities 原始字典。
func (a *AcpAgent) SetCapabilities(caps map[string]any) {
	a.mu.Lock()
	if caps == nil {
		a.capabilities = map[string]any{}
	} else {
		copied := make(map[string]any, len(caps))
		for k, v := range caps {
			copied[k] = v
		}
		a.capabilities = copied
	}
	a.mu.Unlock()
}

// Capabilities 返回能力声明快照。
func (a *AcpAgent) Capabilities() map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make(map[string]any, len(a.capabilities))
	for k, v := range a.capabilities {
		out[k] = v
	}
	return out
}

// ---------------------------------------------------------------------------
// 会话注册表访问（OrderedDict 语义：sessions map + sessionOrder 列表）
// ---------------------------------------------------------------------------

func (a *AcpAgent) newScopeSessionLocked(scopeKey string) *ScopeSession {
	session := &ScopeSession{
		ScopeKey:             scopeKey,
		ActiveTaskIDs:        map[string]struct{}{},
		PendingPermissionIDs: map[string]struct{}{},
		TrackedToolCalls:     map[string]map[string]any{},
		TrackedToolOrder:     []string{},
	}
	a.sessions[scopeKey] = session
	a.sessionOrder = append(a.sessionOrder, scopeKey)
	return session
}

func (a *AcpAgent) getSessionLocked(scopeKey string) *ScopeSession {
	if session, ok := a.sessions[scopeKey]; ok {
		return session
	}
	return a.newScopeSessionLocked(scopeKey)
}

// GetSession 返回（必要时创建）scope 对应的会话状态。
func (a *AcpAgent) GetSession(scopeKey string) *ScopeSession {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.getSessionLocked(scopeKey)
}

func (a *AcpAgent) moveScopeToEndLocked(scopeKey string) {
	if _, ok := a.sessions[scopeKey]; !ok {
		return
	}
	out := make([]string, 0, len(a.sessionOrder)+1)
	for _, key := range a.sessionOrder {
		if key != scopeKey {
			out = append(out, key)
		}
	}
	a.sessionOrder = append(out, scopeKey)
}

// FindSessionByID 按外部会话 ID 查找会话（AcpPermissionHost 接口）。
func (a *AcpAgent) FindSessionByID(sessionID string) *ScopeSession {
	if sessionID == "" {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, scopeKey := range a.sessionOrder {
		session := a.sessions[scopeKey]
		if session == nil {
			continue
		}
		session.Lock()
		match := session.SessionID == sessionID
		session.Unlock()
		if match {
			return session
		}
	}
	return nil
}

// FindReplayingSession 按正在回放的会话 ID 查找会话。
func (a *AcpAgent) FindReplayingSession(sessionID string) *ScopeSession {
	if sessionID == "" {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, scopeKey := range a.sessionOrder {
		session := a.sessions[scopeKey]
		if session == nil {
			continue
		}
		session.Lock()
		match := session.ReplayingSessionID == sessionID
		session.Unlock()
		if match {
			return session
		}
	}
	return nil
}

func (a *AcpAgent) openSessionIDLocked(scopeKey string) string {
	session := a.sessions[scopeKey]
	if session == nil {
		return ""
	}
	session.Lock()
	defer session.Unlock()
	return session.SessionID
}

// OpenSessionID 返回某作用域当前绑定的外部会话 ID（未绑定返回空串）。
func (a *AcpAgent) OpenSessionID(scopeKey string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.openSessionIDLocked(scopeKey)
}

// OpenSessionItems 返回按 LRU 顺序排列的已打开会话 (scope_key, session_id)。
func (a *AcpAgent) OpenSessionItems() [][2]string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([][2]string, 0)
	for _, scopeKey := range a.sessionOrder {
		session := a.sessions[scopeKey]
		if session == nil {
			continue
		}
		session.Lock()
		sid := session.SessionID
		session.Unlock()
		if sid != "" {
			out = append(out, [2]string{scopeKey, sid})
		}
	}
	return out
}

// ActiveScopeKeys 返回存在活跃任务的作用域集合。
func (a *AcpAgent) ActiveScopeKeys() map[string]struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := map[string]struct{}{}
	for _, scopeKey := range a.sessionOrder {
		session := a.sessions[scopeKey]
		if session == nil {
			continue
		}
		session.Lock()
		active := session.Active
		session.Unlock()
		if active {
			out[scopeKey] = struct{}{}
		}
	}
	return out
}

// BindOpenSession 绑定某作用域的外部会话 ID 并移动到 LRU 末尾。
func (a *AcpAgent) BindOpenSession(scopeKey, sessionID string) *ScopeSession {
	a.mu.Lock()
	session := a.getSessionLocked(scopeKey)
	mcp := a.mcpServer
	session.Lock()
	session.SessionID = sessionID
	session.MCPServer = mcp
	session.Unlock()
	a.moveScopeToEndLocked(scopeKey)
	a.mu.Unlock()
	return session
}

func (a *AcpAgent) latestOpenSessionIDLocked() string {
	for i := len(a.sessionOrder) - 1; i >= 0; i-- {
		scopeKey := a.sessionOrder[i]
		session := a.sessions[scopeKey]
		if session == nil {
			continue
		}
		session.Lock()
		sid := session.SessionID
		session.Unlock()
		if sid != "" {
			return sid
		}
	}
	return ""
}

// LatestOpenSessionID 返回最近绑定的外部会话 ID。
func (a *AcpAgent) LatestOpenSessionID() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.latestOpenSessionIDLocked()
}

// SessionByScope 按 scope_key 查找会话（不存在返回 nil）。
func (a *AcpAgent) SessionByScope(scopeKey string) *ScopeSession {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sessions[scopeKey]
}

// ---------------------------------------------------------------------------
// 作用域/会话粒度与遗留状态
// ---------------------------------------------------------------------------

// UsesPerChatSessions 判断是否按聊天流独立维护会话。
func (a *AcpAgent) UsesPerChatSessions() bool {
	return UsesPerChatSessions(a.config)
}

// EffectiveSessionScope 返回实际生效的会话隔离粒度。
func (a *AcpAgent) EffectiveSessionScope() string {
	return EffectiveSessionScope(a.config)
}

// EffectiveMaxConcurrentTurns 返回不同聊天流并发回合上限。
func (a *AcpAgent) EffectiveMaxConcurrentTurns() int {
	return EffectiveMaxConcurrentTurns(a.config)
}

// HasLegacySharedSession 判断是否存在升级前遗留的顶层共享 session_id（per_chat 模式）。
func (a *AcpAgent) HasLegacySharedSession() bool {
	if !a.UsesPerChatSessions() {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	sid, ok := a.backendState["session_id"].(string)
	return ok && strings.TrimSpace(sid) != ""
}

// ---------------------------------------------------------------------------
// 回合令牌 / 取消回执
// ---------------------------------------------------------------------------

// RegisterScopeTurn 同步登记指定会话的当前回合令牌与单调回合序号。
func (a *AcpAgent) RegisterScopeTurn(scopeKey, turnToken string) {
	session := a.GetSession(scopeKey)
	session.Lock()
	defer session.Unlock()
	if session.TurnToken != turnToken {
		session.TurnSeq++
		session.Cancelling = false
		session.ApprovalNotified = false
		session.ActiveTaskIDs = map[string]struct{}{}
	}
	session.TurnToken = turnToken
	session.LastTurnToken = turnToken
}

// ClearScopeTurn 清理已完成或启动前被取消回合的活跃令牌与取消标记。
func (a *AcpAgent) ClearScopeTurn(scopeKey, turnToken string) {
	if turnToken == "" {
		return
	}
	a.mu.Lock()
	session := a.sessions[scopeKey]
	a.mu.Unlock()
	if session == nil {
		return
	}
	session.Lock()
	defer session.Unlock()
	if session.PromptActiveToken == turnToken {
		session.PromptActiveToken = ""
	}
	if session.TurnToken == turnToken {
		session.TurnToken = ""
		session.Cancelling = false
		session.ApprovalNotified = false
	}
}

// CurrentTurnToken 返回某作用域当前活跃回合令牌。
func (a *AcpAgent) CurrentTurnToken(scopeKey string) string {
	a.mu.Lock()
	session := a.sessions[scopeKey]
	a.mu.Unlock()
	if session == nil {
		return ""
	}
	session.Lock()
	defer session.Unlock()
	return session.TurnToken
}

// LastTurnToken 返回某作用域最近一次回合令牌。
func (a *AcpAgent) LastTurnToken(scopeKey string) string {
	a.mu.Lock()
	session := a.sessions[scopeKey]
	a.mu.Unlock()
	if session == nil {
		return ""
	}
	session.Lock()
	defer session.Unlock()
	return session.LastTurnToken
}

// MarkScopeCancelling 按回合同步标记指定会话进入取消态，不影响同会话后续新回合。
func (a *AcpAgent) MarkScopeCancelling(scopeKey string) {
	a.mu.Lock()
	session := a.sessions[scopeKey]
	connection := a.connection
	_ = connection
	a.mu.Unlock()
	if session != nil {
		session.Lock()
		if session.TurnToken != "" {
			session.Cancelling = true
		}
		session.Unlock()
	}
	a.permissions.CancelScope(scopeKey)
}

// RecordTurnCancelResult 记录指定回合的取消结果。
func (a *AcpAgent) RecordTurnCancelResult(scopeKey, turnToken string, acknowledged, sessionDetached bool) {
	if turnToken == "" {
		return
	}
	session := a.GetSession(scopeKey)
	session.Lock()
	session.LastCancelOutcome = [3]any{turnToken, acknowledged, sessionDetached}
	session.Unlock()
}

// ReadTurnCancelOutcome 幂等读取指定回合的取消结果 (acknowledged, session_detached)。
func (a *AcpAgent) ReadTurnCancelOutcome(turnToken string) (bool, bool) {
	if turnToken == "" {
		return true, false
	}
	a.mu.Lock()
	sessions := make([]*ScopeSession, 0, len(a.sessionOrder))
	for _, key := range a.sessionOrder {
		if s := a.sessions[key]; s != nil {
			sessions = append(sessions, s)
		}
	}
	a.mu.Unlock()
	for _, session := range sessions {
		session.Lock()
		outcome := session.LastCancelOutcome
		session.Unlock()
		token, ack, detached, ok := parseCancelOutcome(outcome)
		if ok && token == turnToken {
			return ack, detached
		}
	}
	return true, false
}

func parseCancelOutcome(outcome any) (string, bool, bool, bool) {
	switch v := outcome.(type) {
	case [3]any:
		token, _ := v[0].(string)
		ack, _ := v[1].(bool)
		detached, _ := v[2].(bool)
		return token, ack, detached, true
	case []any:
		if len(v) == 3 {
			token, _ := v[0].(string)
			ack, _ := v[1].(bool)
			detached, _ := v[2].(bool)
			return token, ack, detached, true
		}
	}
	return "", false, false, false
}

// TurnClaimedTaskIDs 返回指定回合认领的活跃任务 ID 集合副本。
func (a *AcpAgent) TurnClaimedTaskIDs(turnToken string) map[string]struct{} {
	out := map[string]struct{}{}
	if turnToken == "" {
		return out
	}
	a.mu.Lock()
	sessions := make([]*ScopeSession, 0, len(a.sessionOrder))
	for _, key := range a.sessionOrder {
		if s := a.sessions[key]; s != nil {
			sessions = append(sessions, s)
		}
	}
	a.mu.Unlock()
	for _, session := range sessions {
		session.Lock()
		match := session.TurnToken == turnToken || session.LastTurnToken == turnToken
		if match {
			for id := range session.ActiveTaskIDs {
				out[id] = struct{}{}
			}
		}
		session.Unlock()
		if match {
			return out
		}
	}
	return out
}

// State 返回聚合活动状态。
func (a *AcpAgent) State() ScopeActivityState { return a.tracker.AggregateState() }

func (a *AcpAgent) pendingLocked() map[string]any {
	if len(a.pendingTurns) == 0 {
		return nil
	}
	for _, key := range a.pendingOrder {
		if entry, ok := a.pendingTurns[key]; ok {
			return cloneAnyMap(entry)
		}
	}
	keys := make([]string, 0, len(a.pendingTurns))
	for key := range a.pendingTurns {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return cloneAnyMap(a.pendingTurns[keys[0]])
}

// Pending 返回首个待处理回合快照（无则 nil）。
func (a *AcpAgent) Pending() map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.pendingLocked()
}

func (a *AcpAgent) setPendingTurn(scopeKey string, entry map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, exists := a.pendingTurns[scopeKey]; !exists {
		a.pendingOrder = append(a.pendingOrder, scopeKey)
	}
	a.pendingTurns[scopeKey] = cloneAnyMap(entry)
}

func (a *AcpAgent) popPendingTurn(scopeKey string) map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	entry, ok := a.pendingTurns[scopeKey]
	if !ok {
		return nil
	}
	delete(a.pendingTurns, scopeKey)
	out := make([]string, 0, len(a.pendingOrder))
	for _, key := range a.pendingOrder {
		if key != scopeKey {
			out = append(out, key)
		}
	}
	a.pendingOrder = out
	return cloneAnyMap(entry)
}

// ExternalSessionID 返回当前连接使用的外部会话 ID。
func (a *AcpAgent) ExternalSessionID() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.connectedSID != "" {
		return a.connectedSID
	}
	if sid, ok := a.backendState["session_id"].(string); ok && sid != "" {
		return sid
	}
	return ""
}

// ScopeKeyFor 根据聊天 ID 计算归属 scope_key。
func (a *AcpAgent) ScopeKeyFor(replyTo string) string {
	if !a.UsesPerChatSessions() {
		return SharedScopeKey
	}
	if replyTo != "" {
		return replyTo
	}
	return DirectScopeKey
}

// ChatIDForScope 把 scope_key 映射回聊天 ID（共享/直连/遗留键返回空）。
func (a *AcpAgent) ChatIDForScope(scopeKey string) string {
	if scopeKey == SharedScopeKey || scopeKey == DirectScopeKey || scopeKey == legacyPendingKey {
		return ""
	}
	return scopeKey
}

// ---------------------------------------------------------------------------
// 权限委托与 AcpPermissionHost / DeliveryHost 接口
// ---------------------------------------------------------------------------

// RecordTrackedToolCall 记录/合并某会话的在途工具调用并返回合并结果。
func (a *AcpAgent) RecordTrackedToolCall(sessionID string, update map[string]any) map[string]any {
	return a.permissions.RecordToolCall(sessionID, update)
}

// HandlePermissionRequest 处理一次外部 Agent 权限请求。
func (a *AcpAgent) HandlePermissionRequest(ctx context.Context, params map[string]any) map[string]any {
	return a.permissions.HandleRequest(ctx, params)
}

// MakePermissionWriteGuard 生成写锁内回合有效性守卫。
func (a *AcpAgent) MakePermissionWriteGuard(params map[string]any) func(map[string]any) bool {
	return a.permissions.MakeWriteGuard(params)
}

// MakePermissionDeliveryFailureHandler 生成审批回执投递失败处理回调。
func (a *AcpAgent) MakePermissionDeliveryFailureHandler(conn any, params map[string]any) func(string) {
	return a.permissions.MakeDeliveryFailureHandler(conn, params)
}

// ResolvePermission 应答一条待审批权限请求。
func (a *AcpAgent) ResolvePermission(requestID string, decision PermissionDecision, optionID string) (map[string]any, error) {
	return a.permissions.Resolve(requestID, decision, optionID)
}

// CancelScopePermissions 取消某作用域的全部待审批权限。
func (a *AcpAgent) CancelScopePermissions(scopeKey string) { a.permissions.CancelScope(scopeKey) }

// CancelAllPermissions 取消全部待审批权限。
func (a *AcpAgent) CancelAllPermissions() { a.permissions.CancelAll() }

// IsSessionAbandoned 报告外部会话是否已被摘除/放弃。
func (a *AcpAgent) IsSessionAbandoned(sessionID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.abandoned[sessionID]
	return ok
}

// PendingTurnChatID 返回该作用域待处理回合的 chat_id（无则空串）。
func (a *AcpAgent) PendingTurnChatID(scopeKey string) string {
	a.mu.Lock()
	entry := a.pendingTurns[scopeKey]
	a.mu.Unlock()
	if entry == nil {
		return ""
	}
	return strings.TrimSpace(stringValueOrEmpty(entry["chat_id"]))
}

// ActiveTurnChats 返回该作用域正在执行回合关联的聊天 ID 列表。
func (a *AcpAgent) ActiveTurnChats(scopeKey string) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	chats := a.turnChats[scopeKey]
	if len(chats) == 0 {
		return nil
	}
	out := make([]string, len(chats))
	copy(out, chats)
	return out
}

// RemoteCwd 返回外部 Agent 的远端工作目录（空表示使用 WorkspaceCwd）。
func (a *AcpAgent) RemoteCwd() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.remoteCwd
}

// WorkspaceCwd 返回本地工作区目录。
func (a *AcpAgent) WorkspaceCwd() string {
	a.mu.Lock()
	workspace := a.workspaceCwd
	a.mu.Unlock()
	if workspace != "" {
		return workspace
	}
	if strings.TrimSpace(a.config.ACPCwd) != "" {
		expanded, err := expandUserHome(a.config.ACPCwd, "")
		if err == nil {
			if !filepath.IsAbs(expanded) {
				if abs, absErr := filepath.Abs(expanded); absErr == nil {
					expanded = abs
				}
			}
			return expanded
		}
	}
	return filepath.Join(a.history.Root(), "workspace")
}

// PermissionPolicy 返回当前 ACP 工具权限策略配置。
func (a *AcpAgent) PermissionPolicy() string { return a.config.ACPPermissionPolicy }

// RemoteWorkspace 报告是否处于远端工作区模式（无法核验路径）。
func (a *AcpAgent) RemoteWorkspace() bool { return a.config.ACPRemoteCwd != "" }

// PulsePromptActivity 刷新该作用域的活动信号（重置无进展看门狗）。
func (a *AcpAgent) PulsePromptActivity(scopeKey string) {
	a.mu.Lock()
	session := a.sessions[scopeKey]
	a.mu.Unlock()
	if session == nil {
		return
	}
	session.Lock()
	event := session.ActivityEvent
	session.Unlock()
	if event != nil {
		event.Notify()
	}
}

// NotifyApprovalPending 发送 IM 待审批提示（通过 Service 内部任务通道入队到原聊天）。
func (a *AcpAgent) NotifyApprovalPending(chatID, title, requestID, scopeKey, turnToken string) {
	a.log.Infof("ACP 待审批权限请求: chat=%s title=%s request=%s scope=%s token=%s",
		chatID, title, requestID, scopeKey, turnToken)
	if a.service != nil && strings.TrimSpace(chatID) != "" {
		if err := MessagingReportApprovalPending(a.service, chatID, title, requestID, scopeKey, turnToken); err != nil {
			a.log.Debugf("ACP 待审批 IM 通知未送达: chat=%s err=%v", chatID, err)
		}
	}
}

// CurrentConnection 返回当前 ACP 连接对象。
func (a *AcpAgent) CurrentConnection() any {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.connection
}

// ConnectionMatches 报告当前连接是否仍是 expected（指针 identity 比较）。
func (a *AcpAgent) ConnectionMatches(expected any) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if expected == nil {
		return a.connection == nil
	}
	conn, ok := expected.(*Connection)
	return ok && conn == a.connection
}

// ActiveTurn 返回该作用域的在途回合句柄（无则 nil）。
func (a *AcpAgent) ActiveTurn(scopeKey string) *AcpActiveTurn {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.activeTurns[scopeKey]
}

// DetachAbandonedSession 摘除被放弃的外部会话（保留远端容量计数）。
func (a *AcpAgent) DetachAbandonedSession(scopeKey, sessionID string) {
	a.mu.Lock()
	a.abandoned[sessionID] = struct{}{}
	a.unclosed[sessionID] = struct{}{}
	if session := a.sessions[scopeKey]; session != nil {
		session.Lock()
		match := session.SessionID == sessionID
		session.Unlock()
		if match {
			session.ClearOpenBinding()
		}
	}
	if a.connectedSID == sessionID {
		a.connectedSID = a.latestOpenSessionIDLocked()
	}
	if scopeKey == SharedScopeKey {
		if sid, _ := a.backendState["session_id"].(string); sid == sessionID {
			delete(a.backendState, "session_id")
			delete(a.backendState, "policy")
		}
	} else if sessions, ok := a.backendState["sessions"].(map[string]any); ok {
		if entry, ok := sessions[scopeKey].(map[string]any); ok {
			if sid, _ := entry["session_id"].(string); sid == sessionID {
				delete(entry, "session_id")
				delete(entry, "policy")
			}
		}
	}
	chatID := a.ChatIDForScope(scopeKey)
	a.mu.Unlock()
	a.tracker.ClearSessionControls(scopeKey)
	a.tracker.BindSession(scopeKey, nil, chatID)
}

// SaveRollbackBestEffort 尽力落盘最新状态（失败重试），成功返回 true。
func (a *AcpAgent) SaveRollbackBestEffort(retries int) bool {
	attempts := retries + 1
	if attempts < 1 {
		attempts = 1
	}
	var lastErr error
	for i := 0; i < attempts; i++ {
		if err := a.Save(); err == nil {
			return true
		} else {
			lastErr = err
		}
	}
	if lastErr != nil {
		a.log.Warnf("ACP 回滚写盘失败: %v", lastErr)
	}
	return false
}

// WakeService 唤醒队列调度器（Service 连接后生效）。
func (a *AcpAgent) WakeService() {
	if a.service != nil {
		a.service.Wake()
	}
}

// ---------------------------------------------------------------------------
// 状态持久化
// ---------------------------------------------------------------------------

// StatePath 返回 state.json 路径。
func (a *AcpAgent) StatePath() string {
	return filepath.Join(a.history.Root(), "state.json")
}

// normalizeDesktopStatePath 复刻 Python os.path.normcase（Windows 将 / 转为 \ 并小写）。
func normalizeDesktopStatePath(path string) string {
	if runtime.GOOS == "windows" {
		return strings.ToLower(strings.ReplaceAll(path, "/", "\\"))
	}
	return path
}

// StateKey 返回当前后端状态键（Desktop 按桥接文件路径独立，其它为 agent backend）。
func (a *AcpAgent) StateKey() string {
	if a.config.Connection == AgentConnectionDSHDesktop {
		manifest, err := DesktopManifestPath(a.config)
		if err != nil {
			manifest = a.config.DesktopManifest
		}
		return "acp_desktop:" + normalizeDesktopStatePath(manifest)
	}
	return a.backend
}

func (a *AcpAgent) backendAlias() string { return a.backend }

// SessionRecord 返回某作用域在 backend_state 中的持久化记录（共享模式返回顶层）。
func (a *AcpAgent) SessionRecord(scopeKey string) map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sessionRecordLocked(scopeKey)
}

func (a *AcpAgent) sessionRecordLocked(scopeKey string) map[string]any {
	if scopeKey == SharedScopeKey {
		return a.backendState
	}
	sessions, ok := a.backendState["sessions"].(map[string]any)
	if !ok || sessions == nil {
		sessions = map[string]any{}
		a.backendState["sessions"] = sessions
	}
	entry, ok := sessions[scopeKey].(map[string]any)
	if !ok || entry == nil {
		entry = map[string]any{}
		sessions[scopeKey] = entry
	}
	return entry
}

// Load 从 history.root/state.json 恢复队列、后端状态与任务台账。
func (a *AcpAgent) Load() error {
	if err := a.history.Load(); err != nil {
		return err
	}
	statePath := a.StatePath()
	stateMap, exists, err := readJSONMapIfExists(statePath)
	if err != nil {
		return err
	}
	a.mu.Lock()
	if exists {
		inboxRaw, hasInbox := stateMap["inbox"]
		backendsRaw, hasBackends := stateMap["backends"].(map[string]any)
		if !hasInbox || !hasBackends {
			a.mu.Unlock()
			return fmt.Errorf("解析 ACP 状态文件失败: 缺少 inbox/backends (%s)", statePath)
		}
		a.inbox = toMapSlice(inboxRaw)
		if a.inbox == nil {
			a.inbox = []map[string]any{}
		}
		a.backends = backendsRaw
		stateKey := a.StateKey()
		if currentAny, ok := a.backends[stateKey]; ok {
			current, ok := currentAny.(map[string]any)
			if !ok {
				a.mu.Unlock()
				return fmt.Errorf("解析 ACP 状态文件失败: 后端状态无效 (%s)", statePath)
			}
			backendState, ok := current["backend_state"].(map[string]any)
			if !ok {
				a.mu.Unlock()
				return fmt.Errorf("解析 ACP 状态文件失败: 缺少 backend_state (%s)", statePath)
			}
			a.backendState = backendState
			a.pendingTurns = map[string]map[string]any{}
			a.pendingOrder = nil
			if rawPending, ok := current["pending_turns"].(map[string]any); ok {
				keys := make([]string, 0, len(rawPending))
				for key := range rawPending {
					keys = append(keys, key)
				}
				sort.Strings(keys)
				for _, key := range keys {
					if entry, ok := rawPending[key].(map[string]any); ok {
						a.pendingTurns[key] = cloneAnyMap(entry)
						a.pendingOrder = append(a.pendingOrder, key)
					}
				}
			}
			if legacyAny, ok := current["pending"].(map[string]any); ok && len(a.pendingTurns) == 0 {
				a.pendingTurns[legacyPendingKey] = cloneAnyMap(legacyAny)
				a.pendingOrder = append(a.pendingOrder, legacyPendingKey)
			}
		}
	}
	a.mu.Unlock()

	usesPerChat := a.UsesPerChatSessions()
	a.tracker.RestoreState(a.inboxSnapshot(), a.backendStateSnapshot(), a.ScopeKeyFor, &usesPerChat)
	if a.HasLegacySharedSession() {
		a.log.Warnf("检测到升级前的旧版全局共享 ACP 会话，当前默认使用按聊天流独立会话（per_chat），" +
			"各聊天将建立独立会话；如需继续沿用旧共享会话，请将配置 agent.session_scope 改为 shared。")
	}
	return nil
}

func (a *AcpAgent) inboxSnapshot() []map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]map[string]any, 0, len(a.inbox))
	for _, record := range a.inbox {
		out = append(out, cloneAnyMap(record))
	}
	return out
}

func (a *AcpAgent) backendStateSnapshot() map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	return cloneAnyMap(a.backendState)
}

// Save 把最新队列与后端状态落盘到 history.root/state.json。
func (a *AcpAgent) Save() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.saveLocked(a.inbox)
}

func (a *AcpAgent) saveLocked(inbox []map[string]any) error {
	if inbox == nil {
		inbox = []map[string]any{}
	}
	stateKey := a.StateKey()
	a.backends[stateKey] = map[string]any{
		"pending":       a.pendingLocked(),
		"pending_turns": a.pendingTurns,
		"backend_state": a.backendState,
	}
	state := map[string]any{
		"inbox":    inbox,
		"backends": a.backends,
	}
	a.saveWriteSeq++
	return writeJSONMap(a.StatePath(), state)
}

// RetractEnqueue 只撤回本次尚未发布的队尾任务（原子替换后失败回滚）。
func (a *AcpAgent) RetractEnqueue(taskID string) error {
	statePath := a.StatePath()
	stateMap, exists, err := readJSONMapIfExists(statePath)
	if err != nil || !exists {
		return err
	}
	inbox, ok := stateMap["inbox"].([]any)
	if !ok || len(inbox) == 0 {
		return nil
	}
	last, ok := inbox[len(inbox)-1].(map[string]any)
	if !ok || stringValueOrEmpty(last["id"]) != taskID {
		return nil
	}
	stateMap["inbox"] = inbox[:len(inbox)-1]
	return writeJSONMap(statePath, stateMap)
}

// ---------------------------------------------------------------------------
// 队列入队与取消
// ---------------------------------------------------------------------------

// Record 构造一条待入队记录并把图片打包进 history.root/images。
func (a *AcpAgent) Record(kind string, items []HistoryItem, scopeKey, chatID string) (map[string]any, error) {
	packed, err := a.history.PackImages(items)
	if err != nil {
		return nil, err
	}
	payload := map[string]any{
		"id":    newUUID(),
		"time":  a.now().Format("2006-01-02T15:04:05.999999-07:00"),
		"kind":  kind,
		"items": historyItemsToMaps(packed),
	}
	if scopeKey != "" {
		payload["scope_key"] = scopeKey
	}
	if chatID != "" {
		payload["chat_id"] = chatID
	}
	return payload, nil
}

func historyItemsToMaps(items []HistoryItem) []any {
	out := make([]any, 0, len(items))
	for _, item := range items {
		entry := map[string]any{}
		if len(item.Meta) > 0 {
			entry["meta"] = cloneAnyMap(item.Meta)
		}
		parts := make([]any, 0, len(item.Parts))
		for _, part := range item.Parts {
			partMap := map[string]any{"type": part.Type}
			if part.Text != "" {
				partMap["text"] = part.Text
			}
			if part.MIMEType != "" {
				partMap["mime_type"] = part.MIMEType
			}
			if part.ImageFile != "" {
				partMap["image_file"] = part.ImageFile
			}
			parts = append(parts, partMap)
		}
		entry["parts"] = parts
		out = append(out, entry)
	}
	return out
}

// Enqueue 把一条用户/系统任务持久化入队并登记 tracker；返回 task_id。
func (a *AcpAgent) Enqueue(text string, images []*message.ImageComponent, kind, replyTo, scopeKey string) (string, error) {
	if kind == "" {
		kind = "user"
	}
	parts := []HistoryPart{{Type: "text", Text: text}}
	for _, component := range images {
		if component == nil {
			continue
		}
		attachment, err := NewImageAttachment(component.BinaryData, "")
		if err != nil {
			return "", err
		}
		parts = append(parts, HistoryPart{
			Type:     "image",
			MIMEType: attachment.MIMEType,
			Text:     base64.StdEncoding.EncodeToString(attachment.Data),
		})
	}
	cleanedScope := strings.TrimSpace(scopeKey)
	resolvedScope := a.ScopeKeyFor(replyTo)
	if cleanedScope != "" && a.UsesPerChatSessions() {
		resolvedScope = cleanedScope
	}
	record, err := a.Record(kind, []HistoryItem{{Parts: parts}}, resolvedScope, replyTo)
	if err != nil {
		return "", err
	}
	if replyTo != "" {
		record["reply_to"] = replyTo
	}
	taskID := stringValueOrEmpty(record["id"])

	a.mu.Lock()
	candidate := make([]map[string]any, 0, len(a.inbox)+1)
	candidate = append(candidate, a.inbox...)
	candidate = append(candidate, record)
	if err := a.saveLocked(candidate); err != nil {
		a.mu.Unlock()
		_ = a.RetractEnqueue(taskID)
		return "", err
	}
	a.inbox = candidate
	a.tracker.RegisterQueued(taskID, resolvedScope, replyTo, text)
	a.mu.Unlock()
	// 新用户输入可解除故障暂停（手动暂停不解除）。
	if kind == "user" && a.service != nil {
		_ = a.service.ResumeAfterError()
	}
	a.WakeService()
	return taskID, nil
}

// RemoveUnclaimedBatch 移除显式取消回合尚未认领的原批次任务并标为 cancelled。
func (a *AcpAgent) RemoveUnclaimedBatch(taskIDs []string) []string {
	target := map[string]struct{}{}
	for _, id := range taskIDs {
		if strings.TrimSpace(id) != "" {
			target[id] = struct{}{}
		}
	}
	if len(target) == 0 {
		return []string{}
	}
	a.mu.Lock()
	removed := []string{}
	remaining := make([]map[string]any, 0, len(a.inbox))
	for _, record := range a.inbox {
		id := stringValueOrEmpty(record["id"])
		if _, ok := target[id]; ok {
			removed = append(removed, id)
			a.tracker.MarkQueuedCancelled(id)
		} else {
			remaining = append(remaining, record)
		}
	}
	if len(removed) > 0 {
		a.inbox = remaining
	}
	a.mu.Unlock()
	return removed
}

// PopQueuedTask 从待处理队列移除单条任务并标为 cancelled（不含落盘）。
func (a *AcpAgent) PopQueuedTask(taskID string, chatID *string) (map[string]any, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	index := -1
	for i, record := range a.inbox {
		if stringValueOrEmpty(record["id"]) == taskID {
			index = i
			break
		}
	}
	if index < 0 {
		return nil, nil
	}
	record := a.inbox[index]
	origin := stringValueOrEmpty(record["reply_to"])
	usesPerChat := a.UsesPerChatSessions()
	resolvedScope := ResolveRecordScope(record, a.ScopeKeyFor, &usesPerChat)
	if chatID != nil && origin != *chatID {
		return nil, errors.New("普通聊天只能取消当前聊天发起的任务。")
	}
	a.inbox = append(a.inbox[:index], a.inbox[index+1:]...)
	a.tracker.MarkQueuedCancelled(taskID)
	return map[string]any{
		"cancelled": true,
		"stage":     "queued",
		"task_id":   taskID,
		"scope_key": resolvedScope,
		"chat_id":   origin,
	}, nil
}

// CancelQueued 移除排队任务并落盘；任务不存在返回 nil, nil。
func (a *AcpAgent) CancelQueued(taskID string, chatID *string) (map[string]any, error) {
	result, err := a.PopQueuedTask(taskID, chatID)
	if err != nil || result == nil {
		return result, err
	}
	if err := a.Save(); err != nil {
		return nil, err
	}
	return result, nil
}

// SelectNextRunnableBatch 从 inbox 选择下一条可运行的 scope 批次。
func (a *AcpAgent) SelectNextRunnableBatch(busyScopes map[string]struct{}) (string, []map[string]any, bool) {
	return a.SelectNextRunnableBatchExcluding(busyScopes, nil)
}

// ---------------------------------------------------------------------------
// 会话模式 / 配置选项控制
// ---------------------------------------------------------------------------

// ApplyControlPayload 把 session/set_mode 或 set_config_option 的响应写回 tracker。
func (a *AcpAgent) ApplyControlPayload(
	scopeKey string,
	payload any,
	fallbackModeID string,
	fallbackConfigID string,
	fallbackConfigValue any,
) {
	if payloadMap, ok := payload.(map[string]any); ok {
		topMode := ""
		if raw, ok := payloadMap["currentModeId"].(string); ok && strings.TrimSpace(raw) != "" {
			topMode = strings.TrimSpace(raw)
		}
		if rawModes, ok := payloadMap["modes"].(map[string]any); ok {
			effective := deepCopyAny(rawModes).(map[string]any)
			if strings.TrimSpace(stringValueOrEmpty(effective["currentModeId"])) == "" && topMode != "" {
				effective["currentModeId"] = topMode
			}
			a.tracker.SetSessionModes(scopeKey, effective)
		} else if topMode != "" {
			a.tracker.UpdateCurrentMode(scopeKey, topMode)
		} else if fallbackModeID != "" {
			a.tracker.UpdateCurrentMode(scopeKey, fallbackModeID)
		}

		if rawOptions, ok := payloadMap["configOptions"]; ok && isListLike(rawOptions) {
			a.tracker.SetSessionConfigOptions(scopeKey, rawOptions)
		} else if fallbackConfigID != "" {
			effective := fallbackConfigValue
			if rawVal, hasCurrent := payloadMap["currentValue"]; hasCurrent {
				if s, ok := rawVal.(string); ok {
					effective = s
				} else if b, ok := rawVal.(bool); ok {
					effective = b
				}
			} else if rawVal, hasValue := payloadMap["value"]; hasValue {
				if s, ok := rawVal.(string); ok {
					effective = s
				} else if b, ok := rawVal.(bool); ok {
					effective = b
				}
			}
			a.tracker.ApplyScalarConfigOption(scopeKey, fallbackConfigID, effective)
		}
		return
	}
	if fallbackModeID != "" {
		a.tracker.UpdateCurrentMode(scopeKey, fallbackModeID)
	}
	if fallbackConfigID != "" {
		a.tracker.ApplyScalarConfigOption(scopeKey, fallbackConfigID, fallbackConfigValue)
	}
}

func isListLike(v any) bool {
	switch v.(type) {
	case []any, []map[string]any:
		return true
	default:
		return false
	}
}

func deepCopyAny(v any) any {
	switch val := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, item := range val {
			out[k] = deepCopyAny(item)
		}
		return out
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			out[i] = deepCopyAny(item)
		}
		return out
	case []map[string]any:
		out := make([]map[string]any, len(val))
		for i, item := range val {
			out[i] = deepCopyAny(item).(map[string]any)
		}
		return out
	case []string:
		return append([]string(nil), val...)
	default:
		return val
	}
}

func (a *AcpAgent) activeSessionForControl(scopeKey string) (*Connection, *ScopeSession, string, error) {
	a.mu.Lock()
	connection := a.connection
	session := a.sessions[scopeKey]
	a.mu.Unlock()
	sessionID := ""
	if session != nil {
		session.Lock()
		sessionID = session.SessionID
		session.Unlock()
	}
	if connection == nil || connection.Failure() != nil || session == nil || sessionID == "" {
		return nil, nil, "", errors.New("目标聊天尚未建立活动的外部 ACP 会话。")
	}
	return connection, session, sessionID, nil
}

// SetSessionMode 发送 session/set_mode 并刷新模式与配置状态。
func (a *AcpAgent) SetSessionMode(ctx context.Context, scopeKey, modeID string) (map[string]any, error) {
	connection, session, sessionID, err := a.activeSessionForControl(scopeKey)
	if err != nil {
		return nil, err
	}
	session.Lock()
	session.ControlsVersion++
	reqVersion := session.ControlsVersion
	session.Unlock()
	raw, err := connection.requestWithTimeout(ctx, "session/set_mode", map[string]any{
		"sessionId": sessionID,
		"modeId":    modeID,
	}, ACPConfigTimeout(a.config))
	if err != nil {
		return nil, err
	}
	if a.Connection() != connection || a.OpenSessionID(scopeKey) != sessionID {
		return nil, errors.New("目标 ACP 会话在切换期间已变更或重置，请刷新后重试。")
	}
	session.Lock()
	if session.ControlsVersion == reqVersion {
		a.ApplyControlPayload(scopeKey, decodeJSONAny(raw), modeID, "", nil)
	}
	session.Unlock()

	liveModes := a.tracker.GetSessionModes(scopeKey)
	actualMode := modeID
	if liveModes != nil {
		if current := strings.TrimSpace(stringValueOrEmpty(liveModes["current_mode_id"])); current != "" {
			actualMode = current
		}
	}
	return map[string]any{
		"updated":        true,
		"scope_key":      scopeKey,
		"chat_id":        a.ChatIDForScope(scopeKey),
		"session_id":     sessionID,
		"mode_id":        actualMode,
		"config_options": a.tracker.GetSessionConfigOptions(scopeKey),
	}, nil
}

// SetSessionConfig 发送 session/set_config_option 并刷新配置选项状态。
func (a *AcpAgent) SetSessionConfig(ctx context.Context, scopeKey, configID string, value any) (map[string]any, error) {
	connection, session, sessionID, err := a.activeSessionForControl(scopeKey)
	if err != nil {
		return nil, err
	}
	cfgIDClean := strings.TrimSpace(configID)
	payload := map[string]any{
		"sessionId": sessionID,
		"configId":  configID,
		"value":     value,
	}
	if _, isBool := value.(bool); isBool {
		payload["type"] = "boolean"
	}
	session.Lock()
	session.ControlsVersion++
	reqVersion := session.ControlsVersion
	session.Unlock()
	raw, err := connection.requestWithTimeout(ctx, MethodSetConfigOption, payload, ACPConfigTimeout(a.config))
	if err != nil {
		return nil, err
	}
	if a.Connection() != connection || a.OpenSessionID(scopeKey) != sessionID {
		return nil, errors.New("目标 ACP 会话在切换期间已变更或重置，请刷新后重试。")
	}
	session.Lock()
	if session.ControlsVersion == reqVersion {
		a.ApplyControlPayload(scopeKey, decodeJSONAny(raw), "", configID, value)
	}
	session.Unlock()

	updatedOptions := a.tracker.GetSessionConfigOptions(scopeKey)
	actualValue := value
	for _, option := range updatedOptions {
		if strings.TrimSpace(stringValueOrEmpty(option["id"])) != cfgIDClean {
			continue
		}
		if rawLive, ok := option["current_value"]; ok {
			if s, ok := rawLive.(string); ok {
				actualValue = s
				break
			}
			if b, ok := rawLive.(bool); ok {
				actualValue = b
				break
			}
		}
	}
	result := map[string]any{
		"updated":        true,
		"scope_key":      scopeKey,
		"chat_id":        a.ChatIDForScope(scopeKey),
		"session_id":     sessionID,
		"config_id":      configID,
		"value":          actualValue,
		"config_options": updatedOptions,
	}
	if liveModes := a.tracker.GetSessionModes(scopeKey); liveModes != nil {
		if current := strings.TrimSpace(stringValueOrEmpty(liveModes["current_mode_id"])); current != "" {
			result["mode_id"] = current
		}
	}
	return result, nil
}

// ---------------------------------------------------------------------------
// JSON 辅助
// ---------------------------------------------------------------------------

func decodeJSONAny(raw []byte) any {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil
	}
	var out any
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		return nil
	}
	return out
}

func readJSONMapIfExists(path string) (map[string]any, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("读取 JSON 文件失败 %s: %w", path, err)
	}
	var parsed any
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.UseNumber()
	if err := dec.Decode(&parsed); err != nil {
		return nil, false, fmt.Errorf("解析 JSON 文件失败 %s: %w", path, err)
	}
	obj, ok := parsed.(map[string]any)
	if !ok {
		return nil, false, fmt.Errorf("JSON 文件顶层必须是对象: %s", path)
	}
	return obj, true, nil
}

func writeJSONMap(path string, value any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("创建状态目录失败: %w", err)
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化状态失败: %w", err)
	}
	temp := path + ".tmp"
	if err := os.WriteFile(temp, data, 0o644); err != nil {
		return fmt.Errorf("写入状态失败: %w", err)
	}
	if err := os.Rename(temp, path); err != nil {
		// Windows 下 os.Rename 不覆盖已存在目标，退化为先删后替换。
		if removeErr := os.Remove(path); removeErr == nil || errors.Is(removeErr, os.ErrNotExist) {
			if err2 := os.Rename(temp, path); err2 == nil {
				return nil
			}
		}
		_ = os.Remove(temp)
		return fmt.Errorf("替换状态文件失败: %w", err)
	}
	return nil
}
