package agent

// 本文件对应 MaiBot v1.5.0 src/agent/acp_agent.py 的取消 prompt、run_turn 与 run_batch：
//   - _run_cancel_prompt / _cancel_prompt：发送 session/cancel、等待 prompt 结果确认
//     （stopReason == "cancelled"）、超时/断线时摘除会话并回收连接；
//   - select_next_runnable_batch / run_turn / run_batch：批次上下文组装、
//     inbox 认领与前缀重排、watchdog 超时/审批/取消/错误收尾、tracker 标记与落盘。
//
// Go 版以 context.Context 表达 Python 的 task 取消：ctx 取消即进入取消收尾路径。

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// cancelPromptState 是同一回合多个取消方共享的单次清理结果。
type cancelPromptState struct {
	done  chan struct{}
	owner bool
	ack   bool
}

func boolPtr(v bool) *bool { return &v }

func secondsDuration(seconds float64) time.Duration {
	if seconds <= 0 {
		return 0
	}
	return time.Duration(seconds * float64(time.Second))
}

func (a *AcpAgent) inboxIDsSnapshot() map[string]struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make(map[string]struct{}, len(a.inbox))
	for _, record := range a.inbox {
		if id := stringValueOrEmpty(record["id"]); id != "" {
			out[id] = struct{}{}
		}
	}
	return out
}

func (a *AcpAgent) filterBatchByIDs(batch []map[string]any, ids map[string]struct{}) []map[string]any {
	out := make([]map[string]any, 0, len(batch))
	for _, record := range batch {
		if _, ok := ids[stringValueOrEmpty(record["id"])]; ok {
			out = append(out, record)
		}
	}
	return out
}

func (a *AcpAgent) unpackBatchItems(batch []map[string]any) ([]HistoryItem, error) {
	all := make([]HistoryItem, 0)
	for _, record := range batch {
		itemsRaw, exists := record["items"]
		if !exists || itemsRaw == nil {
			continue
		}
		data, err := json.Marshal(itemsRaw)
		if err != nil {
			return nil, fmt.Errorf("序列化 ACP 输入历史失败: %w", err)
		}
		var items []HistoryItem
		if err := json.Unmarshal(data, &items); err != nil {
			return nil, fmt.Errorf("解析 ACP 输入历史失败: %w", err)
		}
		all = append(all, items...)
	}
	return a.history.UnpackImages(all)
}

func buildPromptParts(
	items []HistoryItem,
	entryPolicyKey string,
	policy string,
	policyKey string,
	contextText string,
	caps map[string]any,
) ([]PromptPart, error) {
	parts := make([]PromptPart, 0, len(items)+4)
	if entryPolicyKey != policyKey {
		parts = append(parts, TextPromptPart(policy))
	}
	parts = append(parts, TextPromptPart(contextText))
	imageSupported := false
	if promptCaps, ok := caps["promptCapabilities"].(map[string]any); ok {
		if flag, ok := promptCaps["image"].(bool); ok && flag {
			imageSupported = true
		}
	}
	for _, item := range items {
		for _, part := range item.Parts {
			switch part.Type {
			case "image":
				if !imageSupported {
					return nil, errors.New("ACP 当前模型路由未声明图片输入能力，任务保留在队列中")
				}
				mimeType := part.MIMEType
				if mimeType == "" {
					if decoded, err := base64.StdEncoding.DecodeString(part.Text); err == nil {
						mimeType = DetectImageMIME(decoded)
					}
				}
				if mimeType == "" {
					mimeType = "application/octet-stream"
				}
				parts = append(parts, ImagePromptPart(mimeType, part.Text))
			case "text":
				parts = append(parts, TextPromptPart(part.Text))
			}
		}
	}
	return parts, nil
}

// RunTurn 选择并执行下一条可运行批次的任务。
func (a *AcpAgent) RunTurn(ctx context.Context) error {
	scopeKey, batch, ok := a.SelectNextRunnableBatch(a.ActiveScopeKeys())
	if !ok {
		return nil
	}
	return a.RunBatch(ctx, scopeKey, batch)
}

// CancelPrompt 发送 session/cancel 并等待 prompt 结果确认。
//
// turnToken 非空时同一回合的多个取消方共享单次清理与同一份确认结果。
func (a *AcpAgent) CancelPrompt(scopeKey, sessionID, turnToken string, promptCh <-chan PromptTaskResult) bool {
	if turnToken == "" {
		return a.runCancelPromptNow(scopeKey, sessionID, promptCh, "")
	}
	session := a.GetSession(scopeKey)
	session.Lock()
	state, ok := session.CancelTask.(*cancelPromptState)
	if !ok || state == nil {
		state = &cancelPromptState{done: make(chan struct{}), owner: true}
		session.CancelTask = state
	}
	session.Unlock()
	if state.owner {
		go func() {
			state.ack = a.runCancelPromptNow(scopeKey, sessionID, promptCh, turnToken)
			close(state.done)
		}()
	}
	<-state.done
	return state.ack
}

func (a *AcpAgent) cancelUncertain(
	conn *Connection,
	scopeKey, sessionID, turnToken string,
	grace time.Duration,
) bool {
	a.RecordTurnCancelResult(scopeKey, turnToken, false, true)
	a.DetachAbandonedSession(scopeKey, sessionID)
	a.connectMu.Lock()
	otherActive := false
	for scope := range a.ActiveScopeKeys() {
		if scope != scopeKey {
			otherActive = true
			break
		}
	}
	currentConn := a.Connection()
	if currentConn == conn && (!otherActive || a.serviceClosing()) {
		resumable := ResolveResumeMethod(a.Capabilities()) != ""
		a.unbindIdleOpenSessionsForRecycle(resumable)
		_ = a.recycleTransportLocked()
	}
	a.connectMu.Unlock()
	_ = a.Save()
	a.log.Warnf("ACP 会话未在 %.1fs 内确认取消，已摘除会话绑定且保持全局队列可用: scope=%s session=%s",
		grace.Seconds(), scopeKey, sessionID)
	return false
}

func (a *AcpAgent) runCancelPromptNow(
	scopeKey, sessionID string,
	promptCh <-chan PromptTaskResult,
	turnToken string,
) bool {
	if turnToken != "" {
		if session := a.SessionByScope(scopeKey); session != nil {
			session.Lock()
			if session.TurnToken == turnToken {
				session.Cancelling = true
			}
			session.Unlock()
		}
	}
	a.permissions.CancelScope(scopeKey)
	conn := a.Connection()
	if conn == nil {
		a.DetachAbandonedSession(scopeKey, sessionID)
		a.RecordTurnCancelResult(scopeKey, turnToken, false, true)
		_ = a.Save()
		return false
	}
	grace := ACPConfigTimeout(a.config)
	if a.serviceClosing() {
		grace = minDuration(grace, 2*time.Second)
	}
	if grace <= 0 {
		grace = 60 * time.Second
	}
	cancelSendTimeout := minDuration(maxDuration(grace, 200*time.Millisecond), 2*time.Second)
	if err := conn.NotifyWithTimeout(context.Background(), MethodSessionCancel,
		map[string]any{"sessionId": sessionID}, cancelSendTimeout); err != nil {
		return a.cancelUncertain(conn, scopeKey, sessionID, turnToken, grace)
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case res := <-promptCh:
		if res.Err != nil {
			var reqErr *ACPRequestError
			if errors.As(res.Err, &reqErr) {
				a.RecordTurnCancelResult(scopeKey, turnToken, false, false)
				return false
			}
			return a.cancelUncertain(conn, scopeKey, sessionID, turnToken, grace)
		}
		stopReason := ""
		if result, ok := res.Value.(map[string]any); ok {
			stopReason = stringValueOrEmpty(result["stopReason"])
		}
		acknowledged := stopReason == "cancelled"
		a.RecordTurnCancelResult(scopeKey, turnToken, acknowledged, false)
		return acknowledged
	case <-timer.C:
		return a.cancelUncertain(conn, scopeKey, sessionID, turnToken, grace)
	}
}

// RunBatch 执行指定作用域的批次任务并完成状态收尾。
func (a *AcpAgent) RunBatch(ctx context.Context, scopeKey string, batch []map[string]any) (retErr error) {
	if ctx == nil {
		ctx = context.Background()
	}
	resolvedToken := a.CurrentTurnToken(scopeKey)
	if resolvedToken == "" {
		resolvedToken = newUUID()
		a.RegisterScopeTurn(scopeKey, resolvedToken)
	}
	scopeSession := a.GetSession(scopeKey)
	scopeSession.Lock()
	scopeSession.Active = true
	scopeSession.Unlock()

	taskIDs := []string{}
	finishedRecorded := false
	var promptCancel context.CancelFunc

	defer func() {
		if retErr != nil && len(taskIDs) > 0 && !finishedRecorded {
			a.tracker.MarkFinished(scopeKey, taskIDs, TaskStatusFailed, nil, retErr.Error())
		}
		scopeSession.Lock()
		scopeSession.Active = false
		cancelTask := scopeSession.CancelTask
		scopeSession.CancelTask = nil
		if scopeSession.PromptActiveToken == resolvedToken {
			scopeSession.PromptActiveToken = ""
		}
		scopeSession.ActivityEvent = nil
		scopeSession.Unlock()
		if state, ok := cancelTask.(*cancelPromptState); ok && state != nil {
			select {
			case <-state.done:
			case <-time.After(time.Second):
			}
		}
		if promptCancel != nil {
			promptCancel()
		}
		a.ClearScopeTurn(scopeKey, resolvedToken)
	}()

	drained := a.DrainUncertainPending(scopeKey)
	if len(drained) > 0 {
		filtered := make([]map[string]any, 0, len(batch))
		for _, record := range batch {
			if _, dropped := drained[stringValueOrEmpty(record["id"])]; !dropped {
				filtered = append(filtered, record)
			}
		}
		batch = filtered
	}
	if len(batch) == 0 {
		return nil
	}
	origin := stringValueOrEmpty(batch[0]["reply_to"])
	sessionID, err := a.Connect(ctx, scopeKey)
	if err != nil {
		return err
	}
	a.mu.Lock()
	entry := a.sessionRecordLocked(scopeKey)
	entryPolicy := stringValueOrEmpty(entry["policy"])
	a.mu.Unlock()

	policy := a.policyText()
	policySum := sha256.Sum256([]byte(policy))
	policyKey := fmt.Sprintf("%x", policySum)
	caps := a.Capabilities()

	var prompt []PromptPart
	for {
		liveIDs := a.inboxIDsSnapshot()
		batch = a.filterBatchByIDs(batch, liveIDs)
		if len(batch) == 0 {
			return nil
		}
		origin = stringValueOrEmpty(batch[0]["reply_to"])
		items, err := a.unpackBatchItems(batch)
		if err != nil {
			return err
		}
		contextText := a.contextText()
		currentIDs := a.inboxIDsSnapshot()
		remaining := a.filterBatchByIDs(batch, currentIDs)
		if len(remaining) != len(batch) {
			batch = remaining
			if len(batch) == 0 {
				return nil
			}
			continue
		}
		a.mu.Lock()
		entryPolicy = stringValueOrEmpty(entry["policy"])
		a.mu.Unlock()
		prompt, err = buildPromptParts(items, entryPolicy, policy, policyKey, contextText, caps)
		if err != nil {
			return err
		}

		taskIDs = taskIDs[:0]
		claimedSet := map[string]struct{}{}
		claimedAny := make([]any, 0, len(batch))
		for _, record := range batch {
			id := stringValueOrEmpty(record["id"])
			taskIDs = append(taskIDs, id)
			claimedSet[id] = struct{}{}
			claimedAny = append(claimedAny, id)
		}
		a.mu.Lock()
		remainingInbox := make([]map[string]any, 0, len(a.inbox))
		for _, record := range a.inbox {
			if _, claimed := claimedSet[stringValueOrEmpty(record["id"])]; !claimed {
				remainingInbox = append(remainingInbox, record)
			}
		}
		a.inbox = remainingInbox
		if _, exists := a.pendingTurns[scopeKey]; !exists {
			a.pendingOrder = append(a.pendingOrder, scopeKey)
		}
		a.pendingTurns[scopeKey] = map[string]any{
			"input_ids": append([]any{}, claimedAny...),
			"chat_id":   origin,
		}
		scopeSession.Lock()
		scopeSession.ActiveTaskIDs = claimedSet
		scopeSession.Unlock()
		a.tracker.MarkRunning(scopeKey, origin, taskIDs, &sessionID)
		a.mu.Unlock()
		break
	}

	// 先提交认领状态再追加历史（对应 Python await self.save() 后 append）。
	if err := a.Save(); err != nil {
		return err
	}
	for _, record := range batch {
		if _, exists := record["scope_key"]; !exists {
			record["scope_key"] = scopeKey
		}
		if origin != "" {
			if _, exists := record["chat_id"]; !exists {
				record["chat_id"] = origin
			}
		}
		if err := a.appendHistoryRecord(record); err != nil {
			return err
		}
	}

	conn := a.Connection()
	if conn == nil {
		return errors.New("ACP 连接未就绪")
	}
	turnTimeout := secondsDuration(a.config.ACPTurnTimeout)
	idleTimeout := secondsDuration(a.config.ACPIdleTimeout)
	approvalTimeout := secondsDuration(a.config.ACPApprovalTimeout)
	activity := NewActivityEvent()
	scopeSession.Lock()
	scopeSession.ActivityEvent = activity
	scopeSession.PromptActiveToken = resolvedToken
	scopeSession.Unlock()

	promptCtx, cancelFn := context.WithCancel(context.Background())
	promptCancel = cancelFn
	promptCh := make(chan PromptTaskResult, 1)
	go func() {
		raw, reqErr := conn.request(promptCtx, MethodSessionPrompt, map[string]any{
			"sessionId": sessionID,
			"prompt":    prompt,
		})
		if reqErr != nil {
			promptCh <- PromptTaskResult{Err: reqErr}
			return
		}
		var result map[string]any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if decodeErr := dec.Decode(&result); decodeErr != nil {
			promptCh <- PromptTaskResult{Err: fmt.Errorf("解析 ACP prompt 结果失败: %w", decodeErr)}
			return
		}
		promptCh <- PromptTaskResult{Value: result}
	}()

	value, timeoutReason, waitErr := AwaitPromptWithWatchdogs(promptCh, activity, PromptWatchdogOptions{
		Ctx:             ctx,
		TurnTimeout:     turnTimeout,
		IdleTimeout:     idleTimeout,
		IdlePaused:      func() bool { return a.tracker.HasPendingPermissions(scopeKey) },
		ApprovalTimeout: approvalTimeout,
	})

	if waitErr != nil {
		// 调用方取消（ctx 取消/超时）⇒ 与手动取消共用 session/cancel 收尾。
		if ctx.Err() != nil {
			a.CancelPrompt(scopeKey, sessionID, resolvedToken, promptCh)
			_, detached := a.ReadTurnCancelOutcome(resolvedToken)
			a.mu.Lock()
			if !detached {
				entry["policy"] = policyKey
			}
			a.backendState["stop_reason"] = "cancelled"
			a.mu.Unlock()
			a.popPendingTurn(scopeKey)
			a.tracker.MarkFinished(scopeKey, taskIDs, TaskStatusCancelled, stringPtr("cancelled"), "任务已取消")
			finishedRecorded = true
			_ = a.Save()
			return ctx.Err()
		}
		var reqErr *ACPRequestError
		if errors.As(waitErr, &reqErr) {
			a.mu.Lock()
			a.backendState["stop_reason"] = "error"
			a.mu.Unlock()
			a.popPendingTurn(scopeKey)
			a.tracker.MarkFinished(scopeKey, taskIDs, TaskStatusFailed, stringPtr("error"), waitErr.Error())
			finishedRecorded = true
			_ = a.Save()
			return NewAgentTurnError(waitErr.Error(), batch, scopeKey)
		}
		return waitErr
	}

	if timeoutReason != "" {
		a.CancelPrompt(scopeKey, sessionID, resolvedToken, promptCh)
		_, detached := a.ReadTurnCancelOutcome(resolvedToken)
		a.mu.Lock()
		if !detached {
			entry["policy"] = policyKey
		}
		a.backendState["stop_reason"] = "timeout"
		a.mu.Unlock()
		a.popPendingTurn(scopeKey)
		var timeoutError string
		switch timeoutReason {
		case "approval":
			timeoutError = fmt.Sprintf("等待 WebUI 权限审批超过 %gs 超时，已发送 session/cancel 中止本轮任务并释放队列槽位", a.config.ACPApprovalTimeout)
		case "idle":
			timeoutError = fmt.Sprintf("外接 Agent 连续无真实进展超过 %gs，已发送 session/cancel 中止本轮任务", a.config.ACPIdleTimeout)
		default:
			timeoutError = fmt.Sprintf("外接 Agent 单轮执行超过 %gs 超时，已发送 session/cancel 中止本轮任务", a.config.ACPTurnTimeout)
		}
		a.tracker.MarkFinished(scopeKey, taskIDs, TaskStatusTimedOut, stringPtr("timeout"), timeoutError)
		finishedRecorded = true
		_ = a.Save()
		return NewAgentTurnError(timeoutError, batch, scopeKey)
	}

	result, _ := value.(map[string]any)
	stopReason := ""
	if result != nil {
		stopReason = stringValueOrEmpty(result["stopReason"])
	}
	a.mu.Lock()
	entry["policy"] = policyKey
	entry["updated_at"] = float64(time.Now().Unix())
	a.backendState["stop_reason"] = stopReason
	a.mu.Unlock()
	a.popPendingTurn(scopeKey)
	if err := a.Save(); err != nil {
		return err
	}
	if stopReason != "end_turn" {
		stopError := fmt.Sprintf("外接 Agent 未正常完成：%s，已有输出已保留，原任务不会自动重发", stopReason)
		a.tracker.MarkFinished(scopeKey, taskIDs, TaskStatusFailed, stringPtr(stopReason), stopError)
		finishedRecorded = true
		return NewAgentTurnError(stopError, batch, scopeKey)
	}
	a.tracker.MarkFinished(scopeKey, taskIDs, TaskStatusCompleted, stringPtr("end_turn"), "")
	finishedRecorded = true
	return nil
}

func stringPtr(v string) *string { return &v }
