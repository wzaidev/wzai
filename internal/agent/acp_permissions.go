package agent

// 本文件对应 Python 版 src/agent/acp_permissions.py（MaiBot v1.5.0）：
// ACP 在途工具调用补全、权限审批请求处理、写锁守卫与 WebUI 审批应答。
//
// Python 版通过 AcpAgent 实例读写会话状态；Go 版用 AcpPermissionHost 接口
// 解耦（未来的 AcpAgent/AcpService 实现它即可），并保留可选的交付失败回调扩展。

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/maibot/maibot/internal/common/logger"
)

var acpPermissionsLog = logger.Get("agent.acp")

// AcpPermissionHost 是权限控制器需要的宿主能力（由 AcpAgent 实现）。
type AcpPermissionHost interface {
	// FindSessionByID 按外部会话 ID 查找当前会话（不存在返回 nil）。
	FindSessionByID(sessionID string) *ScopeSession
	// SessionByScope 按 scope_key 查找会话状态（不存在返回 nil）。
	SessionByScope(scopeKey string) *ScopeSession
	// IsSessionAbandoned 报告外部会话是否已被摘除/放弃。
	IsSessionAbandoned(sessionID string) bool
	// PendingTurnChatID 返回该作用域待处理回合的 chat_id（无则空串）。
	PendingTurnChatID(scopeKey string) string
	// ActiveTurnChats 返回该作用域正在执行回合关联的聊天 ID 列表。
	ActiveTurnChats(scopeKey string) []string
	// RemoteCwd 返回外部 Agent 的远端工作目录（空表示使用 WorkspaceCwd）。
	RemoteCwd() string
	// WorkspaceCwd 返回本地工作区目录。
	WorkspaceCwd() string
	// PermissionPolicy 返回当前 ACP 工具权限策略配置。
	PermissionPolicy() string
	// RemoteWorkspace 报告是否处于远端工作区模式（无法核验路径）。
	RemoteWorkspace() bool
	// Tracker 返回任务台账追踪器。
	Tracker() *AgentTaskTracker
	// PulsePromptActivity 刷新该作用域的活动信号（重置无进展看门狗）。
	PulsePromptActivity(scopeKey string)
	// NotifyApprovalPending 发送 IM 待审批提示（异步触发，失败仅记日志）。
	NotifyApprovalPending(chatID, title, requestID, scopeKey, turnToken string)
	// ChatIDForScope 返回 scope_key 对应的聊天 ID（供审批应答回报）。
	ChatIDForScope(scopeKey string) string
}

// AcpActiveTurn 是宿主正在执行的回合句柄的最小视图。
type AcpActiveTurn struct {
	Cancelled  bool
	TaskDone   bool
	CancelTask func()
}

// AcpPermissionDeliveryHost 是权限控制器可选扩展：用于审批回执投递失败时
// 取消/摘除受影响回合（对应 Python 版 _handle_delivery_failed）。
type AcpPermissionDeliveryHost interface {
	AcpPermissionHost
	// CurrentConnection 返回当前 ACP 连接对象（用于身份比较）。
	CurrentConnection() any
	// ConnectionMatches 报告当前连接是否仍是 expected（identity 比较）。
	ConnectionMatches(expected any) bool
	// ActiveTurn 返回该作用域的在途回合句柄（无则 nil）。
	ActiveTurn(scopeKey string) *AcpActiveTurn
	// MarkScopeCancelling 标记该作用域进入取消收尾。
	MarkScopeCancelling(scopeKey string)
	// DetachAbandonedSession 摘除被放弃的外部会话（保留远端容量计数）。
	DetachAbandonedSession(scopeKey, sessionID string)
	// SaveRollbackBestEffort 尽力落盘回滚（成功返回 true）。
	SaveRollbackBestEffort(retries int) bool
	// WakeService 唤醒队列调度器。
	WakeService()
}

type permissionResolution struct {
	decision PermissionDecision
	optionID string
}

type permissionWaiter struct {
	scopeKey   string
	options    []map[string]any
	resolveCh  chan permissionResolution
	cancelCh   chan struct{}
	cancelOnce sync.Once
	done       bool // 由 AcpPermissionController.mu 保护
}

func (w *permissionWaiter) cancel() {
	w.cancelOnce.Do(func() { close(w.cancelCh) })
}

// AcpPermissionController 组合式 ACP 权限审批控制器，集中管理在途工具补全、
// 审批等待与写锁复核。
type AcpPermissionController struct {
	host     AcpPermissionHost
	mu       sync.Mutex
	waiters  map[string]*permissionWaiter
	reqSeq   atomic.Uint64
	newReqID func() string
}

// NewAcpPermissionController 创建权限审批控制器。
func NewAcpPermissionController(host AcpPermissionHost) *AcpPermissionController {
	c := &AcpPermissionController{
		host:     host,
		waiters:  map[string]*permissionWaiter{},
		newReqID: newPermissionRequestID,
	}
	return c
}

func newPermissionRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	// 随机源不可用时的确定回退：时间无关的进程内单调编号（仅测试/极端环境）。
	return fmt.Sprintf("%032x", atomic.AddUint64(&permissionFallbackSeq, 1))
}

var permissionFallbackSeq uint64

func cancelledPermissionResponse() map[string]any {
	return map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}
}

// RecordToolCall 按会话缓存最近在途 toolCall，以便补全权限请求与增量 tool_call_update。
func (c *AcpPermissionController) RecordToolCall(sessionID string, update map[string]any) map[string]any {
	toolCallID, _ := update["toolCallId"].(string)
	if toolCallID == "" {
		return cloneAnyMap(update)
	}
	session := c.host.FindSessionByID(sessionID)
	if session == nil {
		return cloneAnyMap(update)
	}
	session.Lock()
	defer session.Unlock()
	var existing map[string]any
	if session.TrackedToolCalls != nil {
		existing = session.TrackedToolCalls[toolCallID]
	}
	merged := map[string]any{"toolCallId": toolCallID}
	if existing != nil {
		for k, v := range existing {
			merged[k] = v
		}
	}
	for _, key := range []string{"kind", "title", "name", "status", "locations", "content", "rawInput"} {
		if v, ok := update[key]; ok && v != nil {
			merged[key] = v
		}
	}
	var prevPaths ChangedPaths
	if existing != nil {
		if p, ok := existing["_changed_paths"].(ChangedPaths); ok {
			prevPaths = p
		}
	}
	updatePaths := ExtractChangedPaths(update)
	merged["_changed_paths"] = MergeChangedPaths(prevPaths, updatePaths)

	explicitKind := ""
	if rawKind, ok := update["kind"].(string); ok {
		explicitKind = strings.ToLower(strings.TrimSpace(rawKind))
	}
	_, kindIsRead := readToolKinds[explicitKind]
	_, kindIsMutation := mutationToolKinds[explicitKind]
	explicitNonRead := explicitKind != "" && !kindIsRead
	explicitNonMutation := explicitKind != "" && !kindIsRead && !kindIsMutation

	prevWriteOrExec := false
	prevExec := false
	if existing != nil {
		if b, ok := existing["_has_write_or_exec"].(bool); ok {
			prevWriteOrExec = b
		}
		if b, ok := existing["_has_exec"].(bool); ok {
			prevExec = b
		}
	}
	merged["_has_write_or_exec"] = prevWriteOrExec || explicitNonRead ||
		HasWriteOrExecEvidence(update, nil, updatePaths)
	merged["_has_exec"] = prevExec || explicitNonMutation || HasExecEvidence(update, nil)

	session.setTrackedToolCallLocked(toolCallID, merged)
	return merged
}

// enrichToolCall 补全权限请求中的工具调用（用同 callID 的在途记录补齐缺失字段），
// 并合并历史/本次的路径与写执行证据。
func (c *AcpPermissionController) enrichToolCall(sessionID string, toolCall map[string]any) (map[string]any, ChangedPaths, bool, bool) {
	enriched := cloneAnyMap(toolCall)
	if enriched == nil {
		enriched = map[string]any{}
	}
	callID, _ := enriched["toolCallId"].(string)
	var tracked map[string]any
	if session := c.host.FindSessionByID(sessionID); session != nil && callID != "" {
		session.Lock()
		if session.TrackedToolCalls != nil {
			tracked = session.TrackedToolCalls[callID]
		}
		if tracked != nil {
			for _, key := range []string{"kind", "title", "name", "locations", "content", "rawInput"} {
				if enriched[key] == nil && tracked[key] != nil {
					enriched[key] = tracked[key]
				}
			}
			// 复制一份内部状态，避免锁外读取被并发修改。
			copied := make(map[string]any, len(tracked))
			for k, v := range tracked {
				copied[k] = v
			}
			tracked = copied
		}
		session.Unlock()
	}
	var trackedPaths ChangedPaths
	priorWriteExec := false
	priorExec := false
	if tracked != nil {
		if p, ok := tracked["_changed_paths"].(ChangedPaths); ok {
			trackedPaths = p
		}
		priorWriteExec, _ = tracked["_has_write_or_exec"].(bool)
		priorExec, _ = tracked["_has_exec"].(bool)
	}
	requestPaths := ExtractChangedPaths(enriched)
	return enriched, MergeChangedPaths(trackedPaths, requestPaths), priorWriteExec, priorExec
}

func (c *AcpPermissionController) isStale(sessionID, scopeKey, capturedTurnToken string) bool {
	if c.host.IsSessionAbandoned(sessionID) {
		return true
	}
	session := c.host.SessionByScope(scopeKey)
	if session == nil {
		return true
	}
	session.Lock()
	defer session.Unlock()
	if session.SessionID != sessionID {
		return true
	}
	return session.TurnToken != capturedTurnToken || session.Cancelling
}

// MakeWriteGuard 在收到权限请求当下同步捕获 (sessionId, scope_key, turn_token)，
// 供写锁内精确复核：只有选中且仍属于同一回合的应答才可放行。
func (c *AcpPermissionController) MakeWriteGuard(params map[string]any) func(result map[string]any) bool {
	sessionID := trimTruthyString(params["sessionId"])
	session := c.host.FindSessionByID(sessionID)
	capturedScope := ""
	capturedToken := ""
	if session != nil {
		session.Lock()
		capturedScope = session.ScopeKey
		capturedToken = session.TurnToken
		session.Unlock()
	}
	return func(result map[string]any) bool {
		outcome, ok := result["outcome"].(map[string]any)
		if !ok || outcome["outcome"] != "selected" {
			return true
		}
		if capturedScope == "" || capturedToken == "" {
			return false
		}
		return !c.isStale(sessionID, capturedScope, capturedToken)
	}
}

// MakeDeliveryFailureHandler 捕获当前连接、作用域与回合序号，
// 确保审批投递失败回调不误伤新回合或已收尾回合。
func (c *AcpPermissionController) MakeDeliveryFailureHandler(connection any, params map[string]any) func(reason string) {
	_, implementsDelivery := c.host.(AcpPermissionDeliveryHost)
	if !implementsDelivery {
		return func(string) {}
	}
	sessionID := trimTruthyString(params["sessionId"])
	session := c.host.FindSessionByID(sessionID)
	capturedScope := ""
	capturedToken := ""
	capturedTurnSeq := 0
	if session != nil {
		session.Lock()
		capturedScope = session.ScopeKey
		capturedToken = session.TurnToken
		capturedTurnSeq = session.TurnSeq
		session.Unlock()
	}
	return func(reason string) {
		c.handleDeliveryFailed(sessionID, reason, connection, capturedScope, capturedToken, capturedTurnSeq)
	}
}

func (c *AcpPermissionController) handleDeliveryFailed(
	sessionID, reason string,
	expectedConnection any,
	expectedScope, expectedTurnToken string,
	expectedTurnSeq int,
) {
	agent, ok := c.host.(AcpPermissionDeliveryHost)
	if !ok {
		return
	}
	if !agent.ConnectionMatches(expectedConnection) || sessionID == "" || expectedScope == "" {
		return
	}
	session := agent.SessionByScope(expectedScope)
	if session == nil {
		return
	}
	session.Lock()
	sidMatch := session.SessionID == sessionID
	turnSeq := session.TurnSeq
	turnToken := session.TurnToken
	cancelling := session.Cancelling
	promptActive := session.PromptActiveToken
	session.Unlock()
	if !sidMatch {
		return
	}
	if turnSeq != expectedTurnSeq {
		acpPermissionsLog.Debugf(
			"忽略陈旧审批投递失败回调（会话已进入新回合）: scope=%s session=%s expected_seq=%d current_seq=%d",
			expectedScope, sessionID, expectedTurnSeq, turnSeq)
		return
	}

	activeTurn := agent.ActiveTurn(expectedScope)
	turnTaskRunning := activeTurn != nil && !activeTurn.TaskDone
	alreadyCancelling := (activeTurn != nil && activeTurn.Cancelled) || cancelling
	if alreadyCancelling && turnTaskRunning {
		acpPermissionsLog.Warnf(
			"ACP 审批回执未能送达，受影响回合已在取消收尾中，跳过重复 cancel(): scope=%s session=%s reason=%s",
			expectedScope, sessionID, reason)
		agent.MarkScopeCancelling(expectedScope)
		activeTurn.Cancelled = true
		return
	}

	// 仅当对应 ACP session/prompt 仍在远端执行中时才取消回合；已完成落盘/刷盘阶段仅摘除 SID。
	promptInFlight := promptActive != "" && turnTaskRunning &&
		(expectedTurnToken == "" || promptActive == expectedTurnToken)
	if promptInFlight && activeTurn != nil {
		acpPermissionsLog.Warnf(
			"ACP 审批回执未能送达，主动中止受影响会话回合: scope=%s session=%s reason=%s",
			expectedScope, sessionID, reason)
		agent.MarkScopeCancelling(expectedScope)
		activeTurn.Cancelled = true
		if activeTurn.CancelTask != nil {
			activeTurn.CancelTask()
		}
		return
	}

	acpPermissionsLog.Warnf(
		"ACP 审批回执未能送达，完整摘除受影响会话并保留远端容量计数: scope=%s session=%s reason=%s",
		expectedScope, sessionID, reason)
	agent.DetachAbandonedSession(expectedScope, sessionID)
	if !agent.SaveRollbackBestEffort(2) {
		acpPermissionsLog.Warnf("摘除审批投递失败的 ACP 会话后落盘失败: scope=%s session=%s", expectedScope, sessionID)
	}
	agent.WakeService()
	_ = turnToken
}

// HandleRequest 处理一次 ACP session/request_permission 请求。
//
// 三档纯客户端策略先判定：allow 立即用 allow_once 放行；deny 拒绝；
// 其余登记待审批并阻塞等待 Resolve/CancelScope/CancelAll 或 ctx 取消。
func (c *AcpPermissionController) HandleRequest(ctx context.Context, params map[string]any) map[string]any {
	if ctx == nil {
		ctx = context.Background()
	}
	sessionID := trimTruthyString(params["sessionId"])
	if sessionID == "" || c.host.IsSessionAbandoned(sessionID) {
		return cancelledPermissionResponse()
	}
	session := c.host.FindSessionByID(sessionID)
	if session == nil {
		return cancelledPermissionResponse()
	}
	session.Lock()
	scopeKey := session.ScopeKey
	capturedTurnToken := session.TurnToken
	cancelling := session.Cancelling
	session.Unlock()
	if capturedTurnToken == "" || cancelling {
		return cancelledPermissionResponse()
	}

	options := toMapSlice(params["options"])
	toolCall := asStringAnyMap(params["toolCall"])
	if toolCall == nil {
		toolCall = map[string]any{}
	}
	var subject map[string]any
	if s, ok := params["subject"].(map[string]any); ok {
		subject = s
	}

	enrichedCall, changedPaths, priorWriteExec, priorExec := c.enrichToolCall(sessionID, toolCall)
	replyChatID := strings.TrimSpace(c.host.PendingTurnChatID(scopeKey))
	if replyChatID == "" {
		for _, cid := range c.host.ActiveTurnChats(scopeKey) {
			if cleaned := strings.TrimSpace(fmt.Sprint(cid)); cleaned != "" {
				replyChatID = cleaned
				break
			}
		}
	}
	cwd := c.host.RemoteCwd()
	if cwd == "" {
		cwd = c.host.WorkspaceCwd()
	}
	policyMode := c.host.PermissionPolicy()
	paths := changedPaths
	disposition, withinWS := EvaluatePermissionPolicy(
		PermissionPolicyMode(policyMode),
		cloneAnyMap(enrichedCall),
		PermissionPolicyOptions{
			Subject:           subject,
			ChangedPaths:      &paths,
			Cwd:               &cwd,
			RemoteWorkspace:   c.host.RemoteWorkspace(),
			HasPriorWriteExec: priorWriteExec,
			HasPriorExec:      priorExec,
		},
	)
	if c.isStale(sessionID, scopeKey, capturedTurnToken) {
		return cancelledPermissionResponse()
	}
	if disposition == PermissionAllow {
		// 自动放行始终使用 allow_once，不静默向外部 CLI 写入持久授权。
		response, _ := SelectPermissionOption(options, PermissionAllowOnce)
		return response
	}
	if disposition == PermissionDeny {
		return PickPermissionOption(options, PermissionRejectOnce)
	}

	requestID := c.newReqID()
	waiter := &permissionWaiter{
		scopeKey:  scopeKey,
		options:   options,
		resolveCh: make(chan permissionResolution, 1),
		cancelCh:  make(chan struct{}),
	}
	c.mu.Lock()
	c.waiters[requestID] = waiter
	c.mu.Unlock()

	session.Lock()
	if session.PendingPermissionIDs == nil {
		session.PendingPermissionIDs = map[string]struct{}{}
	}
	session.PendingPermissionIDs[requestID] = struct{}{}
	session.Unlock()

	title := "外部工具调用"
	for _, key := range []string{"title", "name", "toolName", "kind"} {
		if v := enrichedCall[key]; pyTruthy(v) {
			title = displayString(v)
			break
		}
	}
	toolCallID, _ := enrichedCall["toolCallId"].(string)
	tracker := c.host.Tracker()
	if tracker != nil {
		changedForRecord := []string{}
		if !changedPaths.Unknown {
			changedForRecord = cloneStringSlice(changedPaths.Paths)
		}
		tracker.AddPendingPermission(PendingPermissionOptions{
			RequestID:       requestID,
			ScopeKey:        scopeKey,
			ChatID:          replyChatID,
			SessionID:       sessionID,
			ToolCallID:      toolCallID,
			ToolKind:        ResolveToolKind(enrichedCall, subject),
			Title:           title,
			Detail:          FormatPermissionDetail(enrichedCall, params),
			ChangedPaths:    changedForRecord,
			PathsUnknown:    changedPaths.Unknown,
			WithinWorkspace: cloneBoolPtr(withinWS),
			Options:         options,
		})
	}
	c.host.PulsePromptActivity(scopeKey)

	notify := false
	if replyChatID != "" {
		session.Lock()
		if !session.ApprovalNotified {
			session.ApprovalNotified = true
			notify = true
		}
		session.Unlock()
	}
	if notify {
		go func() {
			defer func() {
				if r := recover(); r != nil {
					acpPermissionsLog.Debugf("发送 IM 待审批提示失败: chat=%s panic=%v", replyChatID, r)
				}
			}()
			c.host.NotifyApprovalPending(replyChatID, title, requestID, scopeKey, capturedTurnToken)
		}()
	}

	var res permissionResolution
	gotResolution := false
waitLoop:
	for {
		select {
		case res = <-waiter.resolveCh:
			gotResolution = true
			break waitLoop
		case <-waiter.cancelCh:
			break waitLoop
		case <-ctx.Done():
			break waitLoop
		}
	}

	// finally：移除等待者、待审批标记与台账记录并刷新活动。
	c.mu.Lock()
	if current, ok := c.waiters[requestID]; ok && current == waiter {
		delete(c.waiters, requestID)
	}
	waiter.done = true
	c.mu.Unlock()
	session.Lock()
	delete(session.PendingPermissionIDs, requestID)
	session.Unlock()
	if tracker != nil {
		tracker.RemovePendingPermission(requestID)
	}
	c.host.PulsePromptActivity(scopeKey)

	if !gotResolution {
		return cancelledPermissionResponse()
	}
	if c.isStale(sessionID, scopeKey, capturedTurnToken) {
		return cancelledPermissionResponse()
	}
	if res.optionID != "" {
		return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": res.optionID}}
	}
	response, _ := SelectPermissionOption(options, res.decision)
	return response
}

// Resolve 响应一条挂起的 ACP 工具权限请求：保留原始 optionID 且严格校验其
// kind 与 decision 一致。对应 WebUI 审批应答入口。
func (c *AcpPermissionController) Resolve(requestID string, decision PermissionDecision, optionID string) (map[string]any, error) {
	c.mu.Lock()
	waiter, ok := c.waiters[requestID]
	if !ok {
		c.mu.Unlock()
		return nil, fmt.Errorf("该权限审批请求不存在或已处理。")
	}
	if waiter.done {
		c.mu.Unlock()
		return nil, fmt.Errorf("该权限审批请求已完成。")
	}
	scopeKey := waiter.scopeKey
	if optionID != "" {
		var matched map[string]any
		for _, opt := range waiter.options {
			if opt != nil && fmt.Sprint(opt["optionId"]) == optionID {
				matched = opt
				break
			}
		}
		if matched == nil {
			c.mu.Unlock()
			return nil, fmt.Errorf("权限审批选项不存在于当前请求：%s", optionID)
		}
		optKind := displayString(matched["kind"])
		if optKind != string(decision) {
			c.mu.Unlock()
			return nil, fmt.Errorf("权限审批选项 %s 的类型（%s）与提交决策 %s 不一致。", optionID, optKind, decision)
		}
	}
	waiter.done = true
	waiter.resolveCh <- permissionResolution{decision: decision, optionID: optionID}
	c.mu.Unlock()

	tracker := c.host.Tracker()
	if tracker != nil {
		tracker.RemovePendingPermission(requestID)
	}
	if session := c.host.SessionByScope(scopeKey); session != nil {
		session.Lock()
		delete(session.PendingPermissionIDs, requestID)
		if tracker == nil || !tracker.HasPendingPermissions(scopeKey) {
			session.ApprovalNotified = false
		}
		session.Unlock()
	}
	c.host.PulsePromptActivity(scopeKey)
	return map[string]any{
		"resolved":   true,
		"request_id": requestID,
		"decision":   string(decision),
		"option_id":  optionID,
		"scope_key":  scopeKey,
		"chat_id":    c.host.ChatIDForScope(scopeKey),
	}, nil
}

// CancelScope 取消某作用域下全部挂起的权限审批等待。
func (c *AcpPermissionController) CancelScope(scopeKey string) {
	type pending struct {
		id     string
		waiter *permissionWaiter
	}
	var pendingList []pending
	c.mu.Lock()
	for reqID, waiter := range c.waiters {
		if waiter.scopeKey != scopeKey {
			continue
		}
		pendingList = append(pendingList, pending{reqID, waiter})
		delete(c.waiters, reqID)
		waiter.done = true
	}
	c.mu.Unlock()
	for _, p := range pendingList {
		p.waiter.cancel()
	}
	if session := c.host.SessionByScope(scopeKey); session != nil {
		session.Lock()
		session.PendingPermissionIDs = map[string]struct{}{}
		session.Unlock()
	}
	if tracker := c.host.Tracker(); tracker != nil {
		tracker.ClearScopePermissions(scopeKey)
	}
	c.host.PulsePromptActivity(scopeKey)
}

// CancelAll 取消全部挂起的权限审批等待（运行时关停时调用）。
func (c *AcpPermissionController) CancelAll() {
	affectedScopes := map[string]struct{}{}
	type pending struct {
		id     string
		waiter *permissionWaiter
	}
	var pendingList []pending
	c.mu.Lock()
	for reqID, waiter := range c.waiters {
		affectedScopes[waiter.scopeKey] = struct{}{}
		pendingList = append(pendingList, pending{reqID, waiter})
		delete(c.waiters, reqID)
		waiter.done = true
	}
	c.mu.Unlock()
	tracker := c.host.Tracker()
	for _, p := range pendingList {
		p.waiter.cancel()
		if tracker != nil {
			tracker.RemovePendingPermission(p.id)
		}
	}
	for scopeKey := range affectedScopes {
		if session := c.host.SessionByScope(scopeKey); session != nil {
			session.Lock()
			session.PendingPermissionIDs = map[string]struct{}{}
			session.Unlock()
		}
		c.host.PulsePromptActivity(scopeKey)
	}
}

// trimTruthyString 对应 Python str(value or "").strip() 的常见用法。
func trimTruthyString(v any) string {
	if !pyTruthy(v) {
		return ""
	}
	return strings.TrimSpace(displayString(v))
}

func displayString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	if v == nil {
		return "None"
	}
	return fmt.Sprint(v)
}
