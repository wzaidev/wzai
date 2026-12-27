package agent

// 本文件对应 MaiBot v1.5.0 src/agent/acp_agent.py 的连接池/回收/驱逐、
// connect(_locked)、reset_scope 与 close 增量：
//   - _ensure_transport_locked / _recycle_transport_locked：建立 MCP 挂载 + ACP 连接、
//     握手与失败回收；
//   - _evict_excess_sessions / _evict_session_binding / _unbind_idle_open_sessions_for_recycle：
//     max_chat_sessions 上限下的空闲会话驱逐（优先 session/close，必要时整连接回收）；
//   - connect(_locked)：会话新建/恢复（resume → load 回退）、模型选择、落盘提交与失败回滚；
//   - reset_scope：显式重置外部会话绑定并尽量关闭远端会话；
//   - close：取消审批、关闭远端会话/连接、清理状态并落盘。
//
// Go 版为同步实现；Python 版的后台迟到 open 回收任务（_schedule_aborted_open_cleanup）
// 将在后续批次补齐。

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// CancelAllPermissions 已由状态核心提供；此处复用。

func (a *AcpAgent) defaultMCPMount() (map[string]any, error) {
	server := NewMCPServer(nil, AgentID)
	return server.Mount(), nil
}

func (a *AcpAgent) mountSnapshot() (map[string]any, func() error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.mount, a.mcpCleanup
}

func loadSessionCapability(caps map[string]any) bool {
	if caps == nil {
		return false
	}
	if v, ok := caps["loadSession"].(bool); ok {
		return v
	}
	return false
}

func setContains(set map[string]struct{}, key string) bool {
	if set == nil || key == "" {
		return false
	}
	_, ok := set[key]
	return ok
}

// ensureTransportLocked 确保当前存在已握手的 ACP 连接；调用方需持有 connectMu。
func (a *AcpAgent) ensureTransportLocked(ctx context.Context) error {
	if a.Connection() != nil {
		a.mu.Lock()
		recycling := a.recycleFlag
		a.mu.Unlock()
		conn := a.Connection()
		if conn != nil && (conn.Failure() != nil || recycling) {
			if err := a.recycleTransportLocked(); err != nil {
				return err
			}
		}
	}
	if a.Connection() != nil {
		return nil
	}
	cwd, err := resolveLocalACPCwd(a.config, "")
	if err != nil {
		return err
	}
	remoteCwd, err := SessionCwd(a.config, cwd)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		return fmt.Errorf("创建 ACP 工作目录失败: %w", err)
	}
	a.mu.Lock()
	storedCwd, hasStoredCwd := a.backendState["cwd"]
	mountFactory := a.mountFactory
	transportFactory := a.transportFactory
	cleanup := a.mcpCleanup
	a.mu.Unlock()
	if hasStoredCwd {
		if stored, ok := storedCwd.(string); !ok || stored != remoteCwd {
			return errors.New("ACP 会话的主机工作目录已改变，请恢复原工作目录再连接。")
		}
	}

	var mount map[string]any
	if mountFactory != nil {
		mount, err = mountFactory()
	} else {
		mount, err = a.defaultMCPMount()
	}
	if err != nil {
		return err
	}
	if mount == nil {
		return errors.New("ACP MCP 挂载配置缺失")
	}

	var mcpPort *int
	if a.config.MCPPort != 0 {
		port := a.config.MCPPort
		mcpPort = &port
	}
	var transport Transport
	if transportFactory != nil {
		transport, err = transportFactory(ctx, a.config, cwd, mcpPort)
	} else {
		transport, err = OpenACPTransport(ctx, a.config, cwd, mcpPort)
	}
	if err != nil {
		return err
	}

	connection := NewConnection(transport, ConnectionOptions{
		Timeout:    ACPConfigTimeout(a.config),
		ClientName: "maibot-agent",
		OnSessionUpdateParams: func(params map[string]any) {
			_ = a.HandleUpdate(params)
		},
		PermissionHandler: func(ctx context.Context, params map[string]any) (map[string]any, error) {
			return a.permissions.HandleRequest(ctx, params), nil
		},
		PermissionGuardFactory: a.permissions.MakeWriteGuard,
		PermissionDeliveryFailureFactory: func(conn *Connection, params map[string]any) func(string) {
			return a.permissions.MakeDeliveryFailureHandler(conn, params)
		},
	})
	a.mu.Lock()
	a.connection = connection
	a.mount = mount
	a.mcpCleanup = cleanup
	a.remoteCwd = remoteCwd
	a.mu.Unlock()

	caps, err := connection.InitializeWithConfig(ctx, a.config, cwd, "maibot-agent", mcpPort)
	if err != nil {
		_ = a.recycleTransportLocked()
		return err
	}
	if caps != nil {
		a.SetCapabilities(caps.Raw)
	}
	return nil
}

// recycleTransportLocked 回收底层连接与 MCP 挂载，并清空会话绑定（调用方持有 connectMu）。
func (a *AcpAgent) recycleTransportLocked() error {
	a.permissions.CancelAll()
	a.mu.Lock()
	for _, session := range a.sessions {
		if session == nil {
			continue
		}
		session.Lock()
		sid := session.SessionID
		session.Unlock()
		if sid != "" {
			a.abandoned[sid] = struct{}{}
			a.unclosed[sid] = struct{}{}
		}
	}
	for _, session := range a.sessions {
		if session != nil {
			session.ClearOpenBinding()
		}
	}
	a.connectedSID = ""
	a.mount = nil
	conn := a.connection
	cleanup := a.mcpCleanup
	if conn == nil && cleanup == nil {
		a.recycleFlag = false
		a.abandoned = map[string]struct{}{}
		a.unclosed = map[string]struct{}{}
		a.pendingSlots = map[string]struct{}{}
		a.reapTasks = map[string]any{}
		a.mu.Unlock()
		return nil
	}
	a.recycleFlag = true
	a.mu.Unlock()

	var closeErr error
	mcpClosed := cleanup == nil
	if cleanup != nil {
		if err := cleanup(); err != nil {
			closeErr = err
			a.log.Warnf("关闭旧 ACP MCP 服务时出现异常: %v", err)
		} else {
			mcpClosed = true
		}
	}
	connClosed := conn == nil
	if conn != nil {
		if err := conn.Close(); err != nil {
			closeErr = err
			a.log.Warnf("关闭旧 ACP 底层连接时出现异常: %v", err)
		} else {
			connClosed = true
		}
	}
	a.mu.Lock()
	if mcpClosed {
		a.mcpCleanup = nil
	}
	if connClosed && mcpClosed {
		if a.connection == conn {
			a.connection = nil
		}
		a.recycleFlag = false
		a.abandoned = map[string]struct{}{}
		a.unclosed = map[string]struct{}{}
		a.pendingSlots = map[string]struct{}{}
		a.reapTasks = map[string]any{}
	} else if connClosed && conn != nil && a.connection == conn {
		a.connection = nil
	}
	a.mu.Unlock()
	a.WakeService()
	if closeErr != nil {
		return closeErr
	}
	if !connClosed || !mcpClosed {
		return errors.New("ACP 旧连接回收未确认")
	}
	return nil
}

func (a *AcpAgent) unbindIdleOpenSessionsForRecycle(resumable bool) {
	openItems := a.OpenSessionItems()
	openScopes := make([]string, 0, len(openItems))
	for _, item := range openItems {
		openScopes = append(openScopes, item[0])
	}
	if !resumable {
		a.mu.Lock()
		if sessions, ok := a.backendState["sessions"].(map[string]any); ok {
			for _, scope := range openScopes {
				delete(sessions, scope)
			}
		}
		a.mu.Unlock()
	}
	for _, scope := range openScopes {
		a.tracker.BindSession(scope, nil, a.ChatIDForScope(scope))
	}
}

func (a *AcpAgent) evictSessionBinding(victimScope string, resumable bool) {
	a.mu.Lock()
	session := a.sessions[victimScope]
	a.mu.Unlock()
	if session != nil {
		session.ClearOpenBinding()
	}
	if !resumable {
		a.mu.Lock()
		if sessions, ok := a.backendState["sessions"].(map[string]any); ok {
			delete(sessions, victimScope)
		}
		a.mu.Unlock()
	}
	a.tracker.BindSession(victimScope, nil, a.ChatIDForScope(victimScope))
}

// evictExcessSessionsLocked 在超过 max_chat_sessions 时驱逐最旧空闲会话；
// 调用方需持有 connectMu。reusingUnclosedSid 非空表示该未关闭会话将被复用，不计入超额占用。
func (a *AcpAgent) evictExcessSessionsLocked(reusingUnclosedSid string) error {
	maxSessions := a.config.MaxChatSessions
	if maxSessions < 1 {
		maxSessions = 1
	}
	resumable := ResolveResumeMethod(a.Capabilities()) != ""
	supportsClose := a.supportsSessionClose()
	for {
		openItems := a.OpenSessionItems()
		a.mu.Lock()
		unclosedOther := 0
		for sid := range a.unclosed {
			if reusingUnclosedSid != "" && sid == reusingUnclosedSid {
				continue
			}
			unclosedOther++
		}
		pendingOpenCount := len(a.pendingSlots)
		a.mu.Unlock()
		if len(openItems)+unclosedOther+pendingOpenCount < maxSessions {
			return nil
		}
		activeScopes := a.ActiveScopeKeys()
		openScopeSet := map[string]struct{}{}
		for _, item := range openItems {
			openScopeSet[item[0]] = struct{}{}
		}
		hasActiveOpenSibling := false
		for scope := range activeScopes {
			if _, ok := openScopeSet[scope]; ok {
				hasActiveOpenSibling = true
				break
			}
		}
		if (unclosedOther > 0 || pendingOpenCount > 0) && !hasActiveOpenSibling {
			a.unbindIdleOpenSessionsForRecycle(resumable)
			return a.recycleTransportLocked()
		}
		victimScope := ""
		victimSid := ""
		for _, item := range openItems {
			if _, active := activeScopes[item[0]]; active {
				continue
			}
			victimScope = item[0]
			victimSid = item[1]
			break
		}
		if victimScope == "" {
			return &AgentCapacityDeferredError{
				Message: "当前活跃 ACP 会话已达 max_chat_sessions 上限，请等待其他会话回合结束。",
			}
		}
		conn := a.Connection()
		if supportsClose && conn != nil && conn.Failure() == nil {
			timeout := minDuration(ACPConfigTimeout(a.config), 2*time.Second)
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			_, err := conn.requestWithTimeout(ctx, "session/close", map[string]any{"sessionId": victimSid}, timeout)
			cancel()
			if err != nil {
				if !hasActiveOpenSibling {
					a.log.Warnf("关闭最旧空闲 ACP 会话失败，将回收整条连接以释放远端会话: %s", victimSid)
					a.unbindIdleOpenSessionsForRecycle(resumable)
					return a.recycleTransportLocked()
				}
				a.log.Warnf("关闭最旧空闲 ACP 会话失败且存在并发回合，转为未关闭占用并延期新会话: %s", victimSid)
				a.evictSessionBinding(victimScope, resumable)
				a.mu.Lock()
				a.abandoned[victimSid] = struct{}{}
				a.unclosed[victimSid] = struct{}{}
				a.mu.Unlock()
				return &AgentCapacityDeferredError{
					Message: fmt.Sprintf("无法关闭最旧空闲 ACP 会话 %s，已阻止超过 max_chat_sessions 上限", victimSid),
				}
			}
		} else if !supportsClose {
			if !hasActiveOpenSibling {
				a.unbindIdleOpenSessionsForRecycle(resumable)
				return a.recycleTransportLocked()
			}
			return &AgentCapacityDeferredError{
				Message: "外部 Agent 未声明 session/close 且存在并发回合，无法在不超限的情况下驱逐空闲会话。",
			}
		}
		a.evictSessionBinding(victimScope, resumable)
	}
}

func (a *AcpAgent) tryCloseRemoteSession(
	conn *Connection,
	sessionID string,
	abandonOnUncertain bool,
	contextLabel string,
) {
	if conn == nil || conn.Failure() != nil || !a.supportsSessionClose() || sessionID == "" {
		return
	}
	timeout := minDuration(ACPConfigTimeout(a.config), 2*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	_, err := conn.requestWithTimeout(ctx, "session/close", map[string]any{"sessionId": sessionID}, timeout)
	cancel()
	if err == nil {
		a.mu.Lock()
		if a.connection == conn {
			delete(a.unclosed, sessionID)
		}
		a.mu.Unlock()
		a.WakeService()
		return
	}
	var reqErr *ACPRequestError
	if errors.As(err, &reqErr) {
		a.log.Debugf("对端明确拒绝关闭 ACP 会话(%s): session=%s", contextLabel, sessionID)
		return
	}
	if abandonOnUncertain {
		a.mu.Lock()
		if a.connection == conn {
			a.abandoned[sessionID] = struct{}{}
		}
		a.mu.Unlock()
	}
	a.log.Debugf("关闭 ACP 会话未获确认(%s): session=%s", contextLabel, sessionID)
}

func (a *AcpAgent) closeUncommittedSession(conn *Connection, resolvedScope, sessionID string, wasSaved bool) {
	if sessionID == "" {
		return
	}
	a.mu.Lock()
	if a.connection == conn {
		if !wasSaved {
			a.abandoned[sessionID] = struct{}{}
		}
		a.unclosed[sessionID] = struct{}{}
	}
	a.mu.Unlock()
	a.tryCloseRemoteSession(conn, sessionID, true, "uncommitted:"+resolvedScope)
}

// openSessionOutcome 是后台打开会话任务的结果（供迟到 open 回收器使用）。
type openSessionOutcome struct {
	info *SessionInfo
	err  error
}

// scheduleAbortedOpenCleanup 为超时/取消的 open_session 保留远端预留，在有界宽限期内
// 回收迟到 sessionId 并按连接串行化关闭与释放槽位（对应 Python _schedule_aborted_open_cleanup）。
func (a *AcpAgent) scheduleAbortedOpenCleanup(
	conn *Connection,
	slotID string,
	openCh <-chan openSessionOutcome,
	savedSid string,
	reserveSlot bool,
) {
	a.mu.Lock()
	if a.connection != conn {
		a.mu.Unlock()
		return
	}
	if reserveSlot {
		a.pendingSlots[slotID] = struct{}{}
	}
	reapGrace := ACPConfigTimeout(a.config)
	if reapGrace < 5*time.Second {
		reapGrace = 5 * time.Second
	}
	if reapGrace > 30*time.Second {
		reapGrace = 30 * time.Second
	}
	doneCh := make(chan struct{})
	taskID := newUUID()
	a.cleanupTasks[taskID] = doneCh
	if savedSid != "" {
		a.reapTasks[savedSid] = doneCh
	}
	a.mu.Unlock()

	go func() {
		defer func() {
			a.mu.Lock()
			if savedSid != "" {
				if current, ok := a.reapTasks[savedSid]; ok {
					if ch, ok := current.(chan struct{}); ok && ch == doneCh {
						delete(a.reapTasks, savedSid)
					}
				}
			}
			delete(a.cleanupTasks, taskID)
			a.mu.Unlock()
			close(doneCh)
			a.WakeService()
		}()
		timer := time.NewTimer(reapGrace)
		defer timer.Stop()
		select {
		case outcome := <-openCh:
			a.mu.Lock()
			if outcome.err != nil {
				if a.connection == conn {
					delete(a.pendingSlots, slotID)
				}
				a.mu.Unlock()
				return
			}
			lateSid := savedSid
			if lateSid == "" && outcome.info != nil {
				lateSid = outcome.info.SessionID
			}
			if lateSid == "" {
				if a.connection == conn {
					delete(a.pendingSlots, slotID)
				}
				a.mu.Unlock()
				return
			}
			bound := false
			for _, scopeKey := range a.sessionOrder {
				session := a.sessions[scopeKey]
				if session == nil {
					continue
				}
				session.Lock()
				if session.SessionID == lateSid {
					bound = true
				}
				session.Unlock()
				if bound {
					break
				}
			}
			if bound {
				if a.connection == conn {
					delete(a.pendingSlots, slotID)
				}
				a.mu.Unlock()
				a.WakeService()
				return
			}
			if savedSid == "" {
				a.abandoned[lateSid] = struct{}{}
			}
			a.unclosed[lateSid] = struct{}{}
			if a.connection == conn {
				delete(a.pendingSlots, slotID)
			}
			a.mu.Unlock()
			a.connectMu.Lock()
			a.tryCloseRemoteSession(conn, lateSid, true, "late_open")
			a.connectMu.Unlock()
		case <-timer.C:
			// 宽限期内未拿到迟到响应：释放在途预留，避免容量长期被占用。
			a.mu.Lock()
			if a.connection == conn {
				delete(a.pendingSlots, slotID)
			}
			a.mu.Unlock()
		}
	}()
}

// Connect 打开或恢复指定作用域的外部 ACP 会话并返回 session_id。
func (a *AcpAgent) Connect(ctx context.Context, scopeKey string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	resolvedScope := scopeKey
	if resolvedScope == "" {
		resolvedScope = a.ScopeKeyFor("")
	}
	for {
		a.mu.Lock()
		entry := a.sessionRecordLocked(resolvedScope)
		savedSid := stringValueOrEmpty(entry["session_id"])
		var pendingReaper chan struct{}
		if savedSid != "" {
			if raw, ok := a.reapTasks[savedSid]; ok {
				if ch, ok := raw.(chan struct{}); ok {
					pendingReaper = ch
				}
			}
		}
		a.mu.Unlock()
		if pendingReaper != nil {
			select {
			case <-pendingReaper:
				continue
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}

		a.connectMu.Lock()
		a.mu.Lock()
		entry = a.sessionRecordLocked(resolvedScope)
		savedSid = stringValueOrEmpty(entry["session_id"])
		pendingReaper = nil
		if savedSid != "" {
			if raw, ok := a.reapTasks[savedSid]; ok {
				if ch, ok := raw.(chan struct{}); ok {
					pendingReaper = ch
				}
			}
		}
		a.mu.Unlock()
		if pendingReaper != nil {
			a.connectMu.Unlock()
			select {
			case <-pendingReaper:
				continue
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		connected, err := a.connectLocked(ctx, resolvedScope)
		a.connectMu.Unlock()
		if err != nil {
			return "", err
		}
		if connected == "" {
			return "", errors.New("ACP 会话连接失败")
		}
		return connected, nil
	}
}

func (a *AcpAgent) connectLocked(ctx context.Context, resolvedScope string) (string, error) {
	if err := a.ensureTransportLocked(ctx); err != nil {
		return "", err
	}
	if existing := a.OpenSessionID(resolvedScope); existing != "" {
		a.mu.Lock()
		a.moveScopeToEndLocked(resolvedScope)
		a.connectedSID = existing
		a.mu.Unlock()
		return existing, nil
	}

	entry := a.SessionRecord(resolvedScope)
	a.mu.Lock()
	savedRaw, _ := entry["session_id"].(string)
	savedSid := ""
	if savedRaw != "" {
		savedSid = savedRaw
	}
	reusingUnclosed := ""
	if savedSid != "" && setContains(a.unclosed, savedSid) && !setContains(a.abandoned, savedSid) {
		reusingUnclosed = savedSid
	}
	a.mu.Unlock()

	if a.UsesPerChatSessions() {
		if err := a.evictExcessSessionsLocked(reusingUnclosed); err != nil {
			return "", err
		}
		if a.Connection() == nil {
			if err := a.ensureTransportLocked(ctx); err != nil {
				return "", err
			}
		}
	}

	conn := a.Connection()
	mount, _ := a.mountSnapshot()
	if conn == nil || mount == nil {
		return "", errors.New("ACP 连接未就绪")
	}

	entry = a.SessionRecord(resolvedScope)
	a.mu.Lock()
	savedRaw, _ = entry["session_id"].(string)
	savedSid = ""
	if savedRaw != "" {
		savedSid = savedRaw
	}
	_, savedAbandoned := a.abandoned[savedSid]
	a.mu.Unlock()

	if savedSid != "" && savedAbandoned {
		openItems := a.OpenSessionItems()
		activeScopes := a.ActiveScopeKeys()
		hasActiveOpen := false
		for _, item := range openItems {
			if _, ok := activeScopes[item[0]]; ok {
				hasActiveOpen = true
				break
			}
		}
		if !hasActiveOpen {
			resumableFlag := ResolveResumeMethod(a.Capabilities()) != ""
			a.unbindIdleOpenSessionsForRecycle(resumableFlag)
			if err := a.recycleTransportLocked(); err != nil {
				return "", err
			}
			if err := a.ensureTransportLocked(ctx); err != nil {
				return "", err
			}
			conn = a.Connection()
			mount, _ = a.mountSnapshot()
			if conn == nil || mount == nil {
				return "", errors.New("ACP 连接未就绪")
			}
		} else {
			return "", &AgentCapacityDeferredError{
				Message: fmt.Sprintf("外部 ACP 会话 %s 仍在旧连接废弃列表中，等待并发回合排空回收连接后再恢复。", savedSid),
			}
		}
	}

	caps := a.Capabilities()
	resumeMethod := ResolveResumeMethod(caps)
	if savedSid != "" && resumeMethod == "" {
		return "", errors.New("外部 Agent 未声明 session/resume 或 session/load 能力，不能恢复已记录的会话；如需重新开始请先重置该会话")
	}
	effectiveMount, err := BuildMCPServerMount(caps, mount, a.config.ACPRemoteCwd, "")
	if err != nil {
		return "", err
	}
	remote := a.RemoteCwd()
	scopeSession := a.GetSession(resolvedScope)

	a.mu.Lock()
	prevEntry := cloneAnyMap(entry)
	prevSharedVal, prevSharedPresent := a.backendState["session_id"]
	prevCwdVal, prevCwdPresent := a.backendState["cwd"]
	prevConnectedSid := a.connectedSID
	a.mu.Unlock()
	prevTrackedSid := a.tracker.BoundSessionID(resolvedScope)
	prevModes := a.tracker.GetSessionModes(resolvedScope)
	prevConfigOptions := a.tracker.GetSessionConfigOptions(resolvedScope)
	scopeSession.Lock()
	prevControlsVersion := scopeSession.ControlsVersion
	scopeSession.Unlock()

	rollbackBinding := func(targetSid string) {
		scopeSession.Lock()
		match := scopeSession.SessionID == targetSid
		scopeSession.Unlock()
		if match {
			scopeSession.ClearOpenBinding()
		}
		scopeSession.Lock()
		scopeSession.ControlsVersion = prevControlsVersion
		scopeSession.Unlock()
		a.mu.Lock()
		a.connectedSID = prevConnectedSid
		for k := range entry {
			delete(entry, k)
		}
		for k, v := range prevEntry {
			entry[k] = deepCopyAny(v)
		}
		if prevSharedPresent {
			a.backendState["session_id"] = prevSharedVal
		} else {
			delete(a.backendState, "session_id")
		}
		if prevCwdPresent {
			a.backendState["cwd"] = prevCwdVal
		} else {
			delete(a.backendState, "cwd")
		}
		a.mu.Unlock()
		a.tracker.RestoreSessionControls(resolvedScope, prevModes, prevConfigOptions)
		a.tracker.BindSession(resolvedScope, prevTrackedSid, a.ChatIDForScope(resolvedScope))
	}
	bindOpened := func(sessionInfo *SessionInfo, sid string) {
		a.mu.Lock()
		delete(a.unclosed, sid)
		delete(a.abandoned, sid)
		a.connectedSID = sid
		a.mu.Unlock()
		a.BindOpenSession(resolvedScope, sid)
		scopeSession.Lock()
		scopeSession.ControlsVersion++
		scopeSession.Unlock()
		a.tracker.BindSession(resolvedScope, &sid, a.ChatIDForScope(resolvedScope))
		var payload any
		if sessionInfo != nil && sessionInfo.Raw != nil {
			payload = sessionInfo.Raw
		} else if sessionInfo != nil {
			payload = map[string]any{}
		}
		a.ApplyControlPayload(resolvedScope, payload, "", "", nil)
	}
	timeout := ACPConfigTimeout(a.config)
	openWithLoad := func(targetSid string) (*SessionInfo, error) {
		scopeSession.Lock()
		scopeSession.ReplayingSessionID = targetSid
		scopeSession.Unlock()
		defer func() {
			scopeSession.Lock()
			scopeSession.ReplayingSessionID = ""
			scopeSession.Unlock()
		}()
		return conn.OpenSessionWithMount(context.Background(), remote, effectiveMount, targetSid, "load", -1)
	}
	performOpen := func() (*SessionInfo, error) {
		if savedSid == "" {
			return conn.OpenSessionWithMount(context.Background(), remote, effectiveMount, "", "", -1)
		}
		if resumeMethod == "load" {
			return openWithLoad(savedSid)
		}
		info, openErr := conn.OpenSessionWithMount(context.Background(), remote, effectiveMount, savedSid, resumeMethod, -1)
		if openErr != nil {
			var reqErr *ACPRequestError
			if errors.As(openErr, &reqErr) && reqErr.ErrorData.Code == CodeMethodNotFound && loadSessionCapability(caps) {
				return openWithLoad(savedSid)
			}
		}
		return info, openErr
	}

	finishError := func(err error) (string, error) {
		openItems := a.OpenSessionItems()
		activeScopes := a.ActiveScopeKeys()
		otherActive := false
		for scope := range activeScopes {
			if scope != resolvedScope {
				otherActive = true
				break
			}
		}
		if len(openItems) == 0 && !otherActive {
			_ = a.recycleTransportLocked()
		}
		return "", err
	}

	openCh := make(chan openSessionOutcome, 1)
	go func() {
		info, openErr := performOpen()
		openCh <- openSessionOutcome{info: info, err: openErr}
	}()
	openTimer := time.NewTimer(timeout)
	var sessionInfo *SessionInfo
	select {
	case outcome := <-openCh:
		openTimer.Stop()
		sessionInfo, err = outcome.info, outcome.err
		if err != nil {
			return finishError(err)
		}
	case <-openTimer.C:
		openErr := fmt.Errorf("等待 ACP 会话打开超时（%gs）: %w", a.config.ACPTimeout, context.DeadlineExceeded)
		a.scheduleAbortedOpenCleanup(conn, "open:"+newUUID(), openCh, savedSid, reusingUnclosed == "")
		return finishError(openErr)
	case <-ctx.Done():
		openTimer.Stop()
		a.scheduleAbortedOpenCleanup(conn, "open:"+newUUID(), openCh, savedSid, reusingUnclosed == "")
		return finishError(ctx.Err())
	}
	if err != nil {
		return finishError(err)
	}
	connSid := savedSid
	if connSid == "" && sessionInfo != nil {
		connSid = sessionInfo.SessionID
	}
	if connSid == "" {
		if savedSid != "" {
			a.closeUncommittedSession(conn, resolvedScope, savedSid, true)
		}
		return finishError(errors.New("ACP 会话未返回 sessionId"))
	}
	bindOpened(sessionInfo, connSid)

	if strings.TrimSpace(a.config.ACPModel) != "" {
		modelResult, modelErr := conn.SelectModelWithConfig(ctx, a.config, sessionInfo)
		if modelErr != nil {
			rollbackBinding(connSid)
			a.closeUncommittedSession(conn, resolvedScope, connSid, savedSid != "")
			return finishError(modelErr)
		}
		if modelResult != nil {
			a.ApplyControlPayload(resolvedScope, modelResult, "", "", nil)
		}
	}

	resumable := ResolveResumeMethod(a.Capabilities()) != ""
	a.mu.Lock()
	liveEntry := a.sessionRecordLocked(resolvedScope)
	if resumable {
		liveEntry["session_id"] = connSid
		if resolvedScope == SharedScopeKey {
			a.backendState["session_id"] = connSid
		}
	} else {
		delete(liveEntry, "session_id")
		if resolvedScope == SharedScopeKey {
			delete(a.backendState, "session_id")
		}
	}
	liveEntry["updated_at"] = float64(time.Now().Unix())
	a.backendState["cwd"] = remote
	a.mu.Unlock()
	if err := a.Save(); err != nil {
		rollbackBinding(connSid)
		_ = a.SaveRollbackBestEffort(1)
		a.closeUncommittedSession(conn, resolvedScope, connSid, savedSid != "")
		return finishError(err)
	}
	return connSid, nil
}

// ResetScope 显式重置指定会话的外部 ACP 绑定，使下一轮任务开启全新外部会话。
func (a *AcpAgent) ResetScope(scopeKey string) (map[string]any, error) {
	a.connectMu.Lock()
	defer a.connectMu.Unlock()

	a.mu.Lock()
	previousSid := ""
	wasOpenOnConnection := false
	if session, ok := a.sessions[scopeKey]; ok && session != nil {
		session.Lock()
		previousSid = session.SessionID
		session.Unlock()
		wasOpenOnConnection = previousSid != ""
		delete(a.sessions, scopeKey)
		a.sessionOrder = removeStringFromSlice(a.sessionOrder, scopeKey)
	}
	if previousSid != "" && a.connectedSID == previousSid {
		a.connectedSID = a.latestOpenSessionIDLocked()
	}
	if scopeKey == SharedScopeKey {
		if stored, exists := a.backendState["session_id"]; exists {
			delete(a.backendState, "session_id")
			if previousSid == "" {
				if storedStr, ok := stored.(string); ok {
					previousSid = storedStr
				}
			}
		}
		delete(a.backendState, "policy")
	} else if sessions, ok := a.backendState["sessions"].(map[string]any); ok {
		if removedAny, exists := sessions[scopeKey]; exists {
			delete(sessions, scopeKey)
			if previousSid == "" {
				if removed, ok := removedAny.(map[string]any); ok {
					if stored, ok := removed["session_id"].(string); ok {
						previousSid = stored
					}
				}
			}
		}
	}
	conn := a.connection
	if previousSid != "" {
		a.abandoned[previousSid] = struct{}{}
		if wasOpenOnConnection && conn != nil {
			a.unclosed[previousSid] = struct{}{}
		}
	}
	if _, exists := a.pendingTurns[scopeKey]; exists {
		delete(a.pendingTurns, scopeKey)
		a.pendingOrder = removeStringFromSlice(a.pendingOrder, scopeKey)
	}
	a.mu.Unlock()

	a.permissions.CancelScope(scopeKey)
	a.tracker.ClearScope(scopeKey)

	if previousSid != "" && conn != nil && conn.Failure() == nil && a.supportsSessionClose() {
		timeout := minDuration(ACPConfigTimeout(a.config), 2*time.Second)
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		_, err := conn.requestWithTimeout(ctx, "session/close", map[string]any{"sessionId": previousSid}, timeout)
		cancel()
		if err != nil {
			a.log.Debugf("重置会话时关闭外部 ACP 会话失败: session=%s err=%v", previousSid, err)
		} else {
			a.mu.Lock()
			if a.connection == conn {
				delete(a.unclosed, previousSid)
			}
			a.mu.Unlock()
			a.WakeService()
		}
	}
	_ = a.Save()
	a.WakeService()
	var previousValue any
	if previousSid != "" {
		previousValue = previousSid
	}
	return map[string]any{
		"reset":               true,
		"scope_key":           scopeKey,
		"chat_id":             a.ChatIDForScope(scopeKey),
		"previous_session_id": previousValue,
	}, nil
}

// Close 关闭当前 ACP Agent（取消审批、关闭远端会话/连接、清空运行态并落盘）。
func (a *AcpAgent) Close() error {
	a.permissions.CancelAll()
	openItems := a.OpenSessionItems()
	openSids := make([]string, 0, len(openItems)+1)
	seen := map[string]struct{}{}
	for _, item := range openItems {
		if item[1] != "" {
			if _, ok := seen[item[1]]; !ok {
				seen[item[1]] = struct{}{}
				openSids = append(openSids, item[1])
			}
		}
	}

	a.mu.Lock()
	if a.connectedSID != "" {
		if _, ok := seen[a.connectedSID]; !ok {
			seen[a.connectedSID] = struct{}{}
			openSids = append(openSids, a.connectedSID)
		}
	}
	conn := a.connection
	cleanup := a.mcpCleanup
	a.sessions = map[string]*ScopeSession{}
	a.sessionOrder = nil
	a.abandoned = map[string]struct{}{}
	a.unclosed = map[string]struct{}{}
	a.pendingSlots = map[string]struct{}{}
	a.reapTasks = map[string]any{}
	a.cleanupTasks = map[string]any{}
	a.connectedSID = ""
	a.mount = nil
	a.mcpCleanup = nil
	a.recycleFlag = conn != nil
	a.mu.Unlock()

	var firstErr error
	if cleanup != nil {
		if err := cleanup(); err != nil {
			a.log.Warnf("关闭旧 ACP MCP 服务时出现异常: %v", err)
			firstErr = err
		}
	}
	if conn != nil {
		if conn.Failure() == nil && a.supportsSessionClose() {
			for _, sid := range openSids {
				timeout := minDuration(ACPConfigTimeout(a.config), 2*time.Second)
				ctx, cancel := context.WithTimeout(context.Background(), timeout)
				_, err := conn.requestWithTimeout(ctx, "session/close", map[string]any{"sessionId": sid}, timeout)
				cancel()
				if err != nil {
					a.log.Debugf("关闭 ACP 会话失败: session=%s err=%v", sid, err)
				}
			}
		}
		if err := conn.Close(); err != nil {
			a.log.Warnf("关闭旧 ACP 底层连接时出现异常: %v", err)
			if firstErr == nil {
				firstErr = err
			}
		}
		a.mu.Lock()
		if a.connection == conn {
			a.connection = nil
		}
		a.recycleFlag = false
		a.mu.Unlock()
	}
	if err := a.Save(); err != nil && firstErr == nil {
		firstErr = err
	}
	a.WakeService()
	return firstErr
}
