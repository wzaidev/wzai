package agent

// 本文件对应 MaiBot v1.5.0 src/agent/acp_agent.py 的批调度与不确定任务清理：
//   - _can_schedule_scope：基于远端会话占用/待建名额/废弃未关闭会话判断可否调度；
//   - _scope_needs_drain_barrier：较早排队会话被活跃兄弟占槽时的排空栅栏；
//   - select_next_runnable_batch（含 excluded_scopes 与 per_chat 调度准入）；
//   - _drain_uncertain_pending：清理进程中断遗留的 pending_turns 并记录未知结果告警。

func (a *AcpAgent) isRecycling() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.recycleFlag
}

func (a *AcpAgent) supportsSessionClose() bool {
	caps := a.Capabilities()
	sessionCaps, ok := caps["sessionCapabilities"].(map[string]any)
	if !ok {
		return false
	}
	_, ok = sessionCaps["close"]
	return ok
}

func (a *AcpAgent) connectionFailure() bool {
	a.mu.Lock()
	conn := a.connection
	a.mu.Unlock()
	return conn != nil && conn.Failure() != nil
}

func (a *AcpAgent) hasUnclosedSession(sessionID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.unclosed[sessionID]
	return ok
}

func (a *AcpAgent) isAbandonedSession(sessionID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.abandoned[sessionID]
	return ok
}

func (a *AcpAgent) hasPendingOpenSlots() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.pendingSlots) > 0
}

func (a *AcpAgent) savedSessionIDLocked(scopeKey string) string {
	if scopeKey == SharedScopeKey {
		sid, _ := a.backendState["session_id"].(string)
		return sid
	}
	sessions, ok := a.backendState["sessions"].(map[string]any)
	if !ok {
		return ""
	}
	entry, ok := sessions[scopeKey].(map[string]any)
	if !ok {
		return ""
	}
	sid, _ := entry["session_id"].(string)
	return sid
}

// CanScheduleScope 检查在当前远端会话占用与已准入待建名额下是否能安全调度 scope。
func (a *AcpAgent) CanScheduleScope(scopeKey string, busyScopes map[string]struct{}) bool {
	if !a.UsesPerChatSessions() {
		return true
	}
	if a.isRecycling() {
		return false
	}
	openItems := a.OpenSessionItems()
	openScopes := make(map[string]struct{}, len(openItems))
	for _, item := range openItems {
		openScopes[item[0]] = struct{}{}
	}
	activeScopes := a.ActiveScopeKeys()
	allBusy := make(map[string]struct{}, len(busyScopes)+len(activeScopes))
	for scope := range busyScopes {
		allBusy[scope] = struct{}{}
	}
	for scope := range activeScopes {
		allBusy[scope] = struct{}{}
	}
	activeOpen := map[string]struct{}{}
	pendingNew := map[string]struct{}{}
	for scope := range allBusy {
		if _, ok := openScopes[scope]; ok {
			activeOpen[scope] = struct{}{}
		} else {
			pendingNew[scope] = struct{}{}
		}
	}
	if a.connectionFailure() {
		return len(activeOpen) == 0 && len(pendingNew) == 0
	}
	if _, ok := openScopes[scopeKey]; ok {
		return true
	}
	maxSessions := a.config.MaxChatSessions
	if maxSessions < 1 {
		maxSessions = 1
	}
	a.mu.Lock()
	savedSid := a.savedSessionIDLocked(scopeKey)
	_, savedInUnclosed := a.unclosed[savedSid]
	_, savedInAbandoned := a.abandoned[savedSid]
	pendingSlots := len(a.pendingSlots)
	unclosedCount := len(a.unclosed)
	a.mu.Unlock()
	if savedSid != "" {
		if savedInAbandoned {
			return len(activeOpen) == 0 && len(pendingNew) == 0
		}
	}
	reusingUnclosed := savedSid != "" && savedInUnclosed && !savedInAbandoned
	unclosedOtherCount := unclosedCount
	if reusingUnclosed {
		unclosedOtherCount--
	}
	unaccountedRemote := unclosedOtherCount + pendingSlots
	occupied := len(openScopes) + unaccountedRemote + len(pendingNew)
	if occupied < maxSessions {
		return true
	}
	if len(activeOpen) == 0 && len(pendingNew) == 0 {
		return true
	}
	a.mu.Lock()
	conn := a.connection
	a.mu.Unlock()
	if conn == nil {
		return false
	}
	if !a.supportsSessionClose() {
		return false
	}
	idleCount := len(openScopes) - len(activeOpen)
	nonEvictable := len(activeOpen) + len(pendingNew) + unaccountedRemote
	return idleCount > 0 && nonEvictable < maxSessions
}

// ScopeNeedsDrainBarrier 若较早排队的会话因活跃兄弟占槽/待回收连接而阻塞，
// 激活排空栅栏阻止后来消息插队造成饥饿。
func (a *AcpAgent) ScopeNeedsDrainBarrier(scopeKey string, busyScopes map[string]struct{}) bool {
	if !a.UsesPerChatSessions() || a.isRecycling() {
		return false
	}
	activeScopes := a.ActiveScopeKeys()
	allBusy := make(map[string]struct{}, len(busyScopes)+len(activeScopes))
	for scope := range busyScopes {
		allBusy[scope] = struct{}{}
	}
	for scope := range activeScopes {
		allBusy[scope] = struct{}{}
	}
	if _, ok := allBusy[scopeKey]; ok {
		return false
	}
	return len(allBusy) > 0 && !a.CanScheduleScope(scopeKey, busyScopes)
}

// SelectNextRunnableBatchExcluding 选择下一条可运行的 scope 批次（支持 excluded_scopes）。
func (a *AcpAgent) SelectNextRunnableBatchExcluding(
	busyScopes map[string]struct{},
	excludedScopes map[string]struct{},
) (string, []map[string]any, bool) {
	if busyScopes == nil {
		busyScopes = map[string]struct{}{}
	}
	if !a.UsesPerChatSessions() {
		combined := make(map[string]struct{}, len(busyScopes)+len(excludedScopes))
		for scope := range busyScopes {
			combined[scope] = struct{}{}
		}
		for scope := range excludedScopes {
			combined[scope] = struct{}{}
		}
		usesPerChat := false
		return SelectNextRunnableBatch(a.inboxSnapshot(), combined, a.ScopeKeyFor, &usesPerChat)
	}
	effectiveBusy := make(map[string]struct{}, len(busyScopes)+len(excludedScopes))
	for scope := range busyScopes {
		effectiveBusy[scope] = struct{}{}
	}
	for scope := range excludedScopes {
		effectiveBusy[scope] = struct{}{}
	}
	activeScopes := a.ActiveScopeKeys()
	inbox := a.inboxSnapshot()
	usesPerChat := true
	seen := map[string]struct{}{}
	for _, record := range inbox {
		candidateScope := ResolveRecordScope(record, a.ScopeKeyFor, &usesPerChat)
		if _, ok := seen[candidateScope]; ok {
			continue
		}
		seen[candidateScope] = struct{}{}
		_, busy := effectiveBusy[candidateScope]
		_, active := activeScopes[candidateScope]
		if busy || active {
			effectiveBusy[candidateScope] = struct{}{}
			continue
		}
		if !a.CanScheduleScope(candidateScope, busyScopes) {
			if a.ScopeNeedsDrainBarrier(candidateScope, busyScopes) {
				return "", nil, false
			}
			effectiveBusy[candidateScope] = struct{}{}
			continue
		}
		break
	}
	return SelectNextRunnableBatch(inbox, effectiveBusy, a.ScopeKeyFor, &usesPerChat)
}

// DrainUncertainPending 清理上次进程中断遗留的同会话在途标记，防止重发结果
// 不确定的历史任务；记录告警步骤并落盘。返回被清出的任务 ID 集合。
func (a *AcpAgent) DrainUncertainPending(scopeKey string) map[string]struct{} {
	drainedIDs := map[string]struct{}{}
	a.mu.Lock()
	keysToClear := []string{}
	if _, ok := a.pendingTurns[scopeKey]; ok {
		keysToClear = append(keysToClear, scopeKey)
	}
	if _, ok := a.pendingTurns[legacyPendingKey]; ok && legacyPendingKey != scopeKey {
		keysToClear = append(keysToClear, legacyPendingKey)
	}
	if len(keysToClear) == 0 {
		a.mu.Unlock()
		return drainedIDs
	}
	for _, key := range keysToClear {
		entry := a.pendingTurns[key]
		delete(a.pendingTurns, key)
		out := make([]string, 0, len(a.pendingOrder))
		for _, orderKey := range a.pendingOrder {
			if orderKey != key {
				out = append(out, orderKey)
			}
		}
		a.pendingOrder = out
		if entry == nil {
			continue
		}
		for _, rawID := range anySliceLoose(entry["input_ids"]) {
			if id, ok := rawID.(string); ok {
				drainedIDs[id] = struct{}{}
			}
		}
	}
	if len(drainedIDs) > 0 {
		remaining := make([]map[string]any, 0, len(a.inbox))
		for _, record := range a.inbox {
			if _, dropped := drainedIDs[stringValueOrEmpty(record["id"])]; !dropped {
				remaining = append(remaining, record)
			}
		}
		a.inbox = remaining
	}
	a.mu.Unlock()

	const warningText = "上次 ACP 回合在进程中断前未确认结束，执行结果未知，未重发原任务。请检查外部会话及原桌面操作 ID。"
	record, err := a.Record("step", []HistoryItem{{Parts: []HistoryPart{{Type: "text", Text: warningText}}}},
		scopeKey, a.ChatIDForScope(scopeKey))
	if err == nil {
		_ = a.appendHistoryRecord(record)
	}
	_ = a.Save()
	return drainedIDs
}

func anySliceLoose(v any) []any {
	switch s := v.(type) {
	case []any:
		return s
	case []string:
		out := make([]any, len(s))
		for i := range s {
			out[i] = s[i]
		}
		return out
	default:
		return nil
	}
}
