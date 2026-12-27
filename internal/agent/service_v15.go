package agent

// 本文件对应 MaiBot v1.5.0 src/agent/service.py 主链路增量：
//   - AcpAgent 队列调度循环、并发回合（max_concurrent_turns）、活跃回合登记与取消；
//   - 运行态 runtime.json 持久化与损坏隔离；
//   - control / cancel_task / reset_session / respond_permission / set_session_mode /
//     set_session_config / status（含按 chat 过滤与 chat_name 解析）；
//   - 失败通知回调与 resume_after_error。
//
// 旧版 Ask / 直接连接方法保留为兼容接口；队列、并发、取消/重置/状态等主链路已切到 AcpAgent。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	message "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/config"
)

type serviceActiveTurn struct {
	acp       *AcpActiveTurn
	cancel    context.CancelFunc
	token     string
	batchIDs  []string
	chats     map[string]struct{}
	cancelled bool
	taskDone  chan struct{}
}

// Agent 返回当前 AcpAgent 运行时（未启动返回 nil）。
func (s *Service) Agent() *AcpAgent {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.acp
}

// SetACPTransportFactory 注入 AcpAgent 传输工厂（不影响旧版兼容连接）。
func (s *Service) SetACPTransportFactory(
	factory func(ctx context.Context, cfg config.AgentConfig, cwd string, mcpPort *int) (Transport, error),
) {
	s.mu.Lock()
	s.acpTransportFactory = factory
	s.mu.Unlock()
}

// SetPolicyProvider 注入每轮系统策略文本提供器。
func (s *Service) SetPolicyProvider(fn func() string) {
	s.mu.Lock()
	s.policyProvider = fn
	s.mu.Unlock()
}

// SetContextProvider 注入每轮环境上下文文本提供器。
func (s *Service) SetContextProvider(fn func() string) {
	s.mu.Lock()
	s.contextProvider = fn
	s.mu.Unlock()
}

// SetFailureReporter 注入 AgentTurnError 失败通知回调（默认走 MessagingReportFailure）。
func (s *Service) SetFailureReporter(fn func(*AgentTurnError)) {
	s.mu.Lock()
	s.failureReporter = fn
	s.mu.Unlock()
}

// SetInternalTaskEnqueuer 注入内部任务投递通道（对应 heartflow runtime.enqueue_internal_task）。
func (s *Service) SetInternalTaskEnqueuer(fn InternalTaskEnqueuer) {
	s.mu.Lock()
	s.internalTaskEnqueuer = fn
	s.mu.Unlock()
}

func (s *Service) sessionDirectory() SessionDirectory {
	if s == nil || s.provider == nil {
		return nil
	}
	return s.provider.sessions
}

func (s *Service) enqueueInternalTask(
	target, sourceKind, text, reason string,
	images []*message.ImageComponent,
) (map[string]any, error) {
	s.mu.RLock()
	enqueuer := s.internalTaskEnqueuer
	s.mu.RUnlock()
	if enqueuer == nil {
		return nil, errors.New("未配置内部任务投递通道")
	}
	receipt, err := enqueuer(target, sourceKind, text, reason, images)
	if err != nil {
		return nil, err
	}
	if receipt == nil {
		receipt = map[string]any{}
	}
	return receipt, nil
}

func (s *Service) defaultFailureReporter(turnErr *AgentTurnError) {
	if turnErr == nil {
		return
	}
	for target, taskIDs := range turnErr.ReplyTargets {
		if err := MessagingReportFailure(s, target, taskIDs, turnErr.Error()); err != nil {
			s.log.Warnf("Agent 失败通知未送达：target=%s tasks=%v err=%v", target, taskIDs, err)
		}
	}
}

func (s *Service) policyText() string {
	s.mu.RLock()
	fn := s.policyProvider
	s.mu.RUnlock()
	if fn != nil {
		return fn()
	}
	return ""
}

func (s *Service) contextText() string {
	s.mu.RLock()
	fn := s.contextProvider
	s.mu.RUnlock()
	if fn != nil {
		return fn()
	}
	return ""
}

// Policy 返回当前策略文本。
func (s *Service) Policy() string { return s.policyText() }

// Context 返回当前环境上下文文本。
func (s *Service) Context() string { return s.contextText() }

// Workspace 返回 Agent 工作目录（对应 Python service.workspace）。
func (s *Service) Workspace() string {
	s.mu.RLock()
	cfgCwd := s.cfg.ACPCwd
	root := s.root
	s.mu.RUnlock()
	if strings.TrimSpace(cfgCwd) != "" {
		if expanded, err := expandUserHome(cfgCwd, ""); err == nil {
			if !filepath.IsAbs(expanded) {
				if abs, absErr := filepath.Abs(expanded); absErr == nil {
					return abs
				}
			}
			return expanded
		}
	}
	return filepath.Join(root, "workspace")
}

// RequireAgent 返回已启动的 AcpAgent，未启动时报错。
func (s *Service) RequireAgent() (*AcpAgent, error) {
	agent := s.Agent()
	if agent == nil {
		return nil, errors.New("Agent 未启动，请在设置的“Agent连接”中启用连接。")
	}
	return agent, nil
}

// RequireOwner 要求调用方是独立 Agent 自身身份（否则为跨聊天读取）。
func (s *Service) RequireOwner(agentID string) error {
	if _, err := s.RequireAgent(); err != nil {
		return err
	}
	if agentID != AgentID {
		return errors.New("跨聊天读取由独立 Agent 执行；普通聊天请使用 agent_talk。")
	}
	return nil
}

// ResolveChatName 通过已注入的聊天流目录解析聊天名（找不到返回空串）。
func (s *Service) ResolveChatName(chatID string) string {
	if chatID == "" || s == nil || s.provider == nil || s.provider.sessions == nil {
		return ""
	}
	for _, info := range s.provider.sessions.ListSessions() {
		if info.SessionID == chatID {
			return info.Name
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// 运行态持久化（runtime.json）
// ---------------------------------------------------------------------------

func (s *Service) runtimeStatePath() string {
	return filepath.Join(s.root, "runtime.json")
}

func (s *Service) quarantineRuntimeState(path string) error {
	backup := fmt.Sprintf("%s.corrupt.%d", path, time.Now().UnixNano())
	_ = os.Rename(path, backup)
	message := fmt.Sprintf("运行状态文件损坏，已保留原文件：%s", backup)
	state := map[string]any{"paused": true, "error": message, "manual_pause": true}
	if err := writeJSONMap(path, state); err != nil {
		return err
	}
	s.mu.Lock()
	s.paused = true
	s.err = message
	s.manualPause = true
	s.mu.Unlock()
	s.log.Warnf("Agent 运行状态损坏，已保留原文件：%s；Agent 暂停，等待手动恢复。", backup)
	return nil
}

// loadAndApplyRuntimeState 读取 runtime.json 并应用运行态（缺失保持默认）。
func (s *Service) loadAndApplyRuntimeState() error {
	path := s.runtimeStatePath()
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("读取 Agent 运行状态失败: %w", err)
	}
	var parsed any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&parsed); err != nil {
		return s.quarantineRuntimeState(path)
	}
	obj, ok := parsed.(map[string]any)
	if !ok {
		return s.quarantineRuntimeState(path)
	}
	paused, okPaused := obj["paused"].(bool)
	errText, okError := obj["error"].(string)
	if !okPaused || !okError {
		return s.quarantineRuntimeState(path)
	}
	manual := paused && errText == ""
	if rawManual, exists := obj["manual_pause"]; exists {
		parsedManual, ok := rawManual.(bool)
		if !ok {
			return s.quarantineRuntimeState(path)
		}
		manual = parsedManual
	}
	s.mu.Lock()
	s.paused = paused
	s.err = errText
	s.manualPause = manual
	s.mu.Unlock()
	if paused {
		if errText != "" {
			s.log.Warnf("Agent 恢复了上次的暂停状态：%s；故障暂停可由新请求或 WebUI 恢复，手动暂停须在 WebUI 恢复。", errText)
		} else {
			s.log.Warnf("Agent 保持上次的手动暂停状态；需要继续处理排队任务时，请在 WebUI 恢复。")
		}
	}
	return nil
}

func (s *Service) persistRuntime() error {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	state := map[string]any{
		"paused":       s.paused,
		"error":        s.err,
		"manual_pause": s.manualPause,
	}
	root := s.root
	s.mu.RUnlock()
	return writeJSONMap(filepath.Join(root, "runtime.json"), state)
}

// ---------------------------------------------------------------------------
// 调度循环与回合执行
// ---------------------------------------------------------------------------

func (s *Service) startV15Runtime() error {
	agent := NewAcpAgent(s)
	if err := agent.Load(); err != nil {
		return err
	}
	agent.SetClosingProvider(s.Closing)
	agent.SetPolicyProvider(s.policyText)
	agent.SetContextProvider(s.contextText)
	s.mu.RLock()
	acpFactory := s.acpTransportFactory
	legacyFactory := s.transport
	s.mu.RUnlock()
	if acpFactory != nil {
		agent.SetTransportFactory(acpFactory)
	} else if legacyFactory != nil {
		agent.SetTransportFactory(func(ctx context.Context, _ config.AgentConfig, _ string, _ *int) (Transport, error) {
			return legacyFactory(ctx)
		})
	}
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	s.mu.Lock()
	if s.failureReporter == nil {
		s.failureReporter = s.defaultFailureReporter
	}
	s.acp = agent
	s.runCancel = cancel
	s.runDone = done
	s.mu.Unlock()
	go s.runLoop(runCtx, done)
	s.Wake()
	return nil
}

func (s *Service) stopV15Runtime(ctx context.Context) error {
	s.mu.Lock()
	cancel := s.runCancel
	done := s.runDone
	agent := s.acp
	s.acp = nil
	s.runCancel = nil
	s.runDone = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if agent != nil {
		s.cancelAllTurns(agent)
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}
	var firstErr error
	if agent != nil {
		if err := agent.Close(); err != nil {
			firstErr = err
		}
	}
	if err := s.persistRuntime(); err != nil && firstErr == nil {
		firstErr = err
	}
	s.Wake()
	return firstErr
}

func (s *Service) activeTurnCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.activeTurns)
}

func (s *Service) activeScopeSetLocked() map[string]struct{} {
	out := make(map[string]struct{}, len(s.activeTurns))
	for scope := range s.activeTurns {
		out[scope] = struct{}{}
	}
	return out
}

func (s *Service) resettingScopeSetLocked() map[string]struct{} {
	out := make(map[string]struct{}, len(s.resettingScopes))
	for scope := range s.resettingScopes {
		out[scope] = struct{}{}
	}
	return out
}

func (s *Service) runLoop(ctx context.Context, done chan struct{}) {
	defer close(done)
	for {
		// 清掉上一轮的唤醒信号（对应 Python _wake.clear()）。
		select {
		case <-s.wake:
		default:
		}
		if ctx.Err() != nil || s.Closing() {
			return
		}
		agent := s.Agent()
		if agent == nil {
			return
		}
		if s.Paused() {
			select {
			case <-s.wake:
				continue
			case <-ctx.Done():
				return
			}
		}
		maxConcurrent := agent.EffectiveMaxConcurrentTurns()
		for !s.Paused() && !s.Closing() && ctx.Err() == nil {
			s.mu.RLock()
			count := len(s.activeTurns)
			busy := s.activeScopeSetLocked()
			excluded := s.resettingScopeSetLocked()
			s.mu.RUnlock()
			if count >= maxConcurrent {
				break
			}
			scopeKey, batch, ok := agent.SelectNextRunnableBatchExcluding(busy, excluded)
			if !ok {
				break
			}
			s.startScopeTurn(agent, scopeKey, batch)
		}
		select {
		case <-s.wake:
		case <-ctx.Done():
			return
		}
	}
}

func (s *Service) startScopeTurn(agent *AcpAgent, scopeKey string, batch []map[string]any) {
	turnToken := newUUID()
	agent.RegisterScopeTurn(scopeKey, turnToken)
	turnCtx, cancel := context.WithCancel(context.Background())
	acpTurn := &AcpActiveTurn{CancelTask: cancel}
	turn := &serviceActiveTurn{
		acp:      acpTurn,
		cancel:   cancel,
		token:    turnToken,
		batchIDs: make([]string, 0, len(batch)),
		chats:    map[string]struct{}{},
		taskDone: make(chan struct{}),
	}
	chatList := make([]string, 0, len(batch))
	for _, record := range batch {
		if id := stringValueOrEmpty(record["id"]); id != "" {
			turn.batchIDs = append(turn.batchIDs, id)
		}
		chat := stringValueOrEmpty(record["reply_to"])
		if _, seen := turn.chats[chat]; !seen {
			turn.chats[chat] = struct{}{}
			chatList = append(chatList, chat)
		}
	}
	agent.mu.Lock()
	agent.activeTurns[scopeKey] = acpTurn
	agent.turnChats[scopeKey] = chatList
	agent.mu.Unlock()
	s.mu.Lock()
	if s.activeTurns == nil {
		s.activeTurns = map[string]*serviceActiveTurn{}
	}
	s.activeTurns[scopeKey] = turn
	s.mu.Unlock()
	go s.executeScopeTurn(turnCtx, agent, scopeKey, batch, turn)
}

func (s *Service) executeScopeTurn(ctx context.Context, agent *AcpAgent, scopeKey string, batch []map[string]any, turn *serviceActiveTurn) {
	defer func() {
		s.cleanupFinishedTurn(agent, scopeKey, turn, turn.token)
		close(turn.taskDone)
	}()
	err := agent.RunBatch(ctx, scopeKey, batch)
	if err == nil {
		if !s.Paused() {
			s.mu.Lock()
			s.err = ""
			s.mu.Unlock()
		}
		_ = s.persistRuntime()
		return
	}
	var deferred *AgentCapacityDeferredError
	var turnErr *AgentTurnError
	switch {
	case errors.As(err, &deferred):
		s.log.Debugf("ACP 会话容量暂满，任务保留在队列等待空闲名额: scope=%s", scopeKey)
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		s.mu.RLock()
		paused := s.paused
		closing := s.closed
		s.mu.RUnlock()
		if turn.cancelled || paused || closing {
			_ = s.persistRuntime()
		} else {
			s.log.Warnf("ACP 回合被意外取消: scope=%s err=%v", scopeKey, err)
		}
	case errors.As(err, &turnErr):
		turnError := err.Error()
		s.mu.Lock()
		if !s.paused {
			s.err = turnError
		}
		reporter := s.failureReporter
		s.mu.Unlock()
		s.log.Errorf("Agent 本轮执行失败，等待后续请求，不重发原任务: %s", turnError)
		_ = s.persistRuntime()
		if reporter != nil {
			func() {
				defer func() { _ = recover() }()
				reporter(turnErr)
			}()
		}
	default:
		s.mu.Lock()
		s.err = err.Error()
		s.paused = true
		s.mu.Unlock()
		s.log.Errorf("Agent 执行失败，已暂停: %v", err)
		_ = s.persistRuntime()
	}
}

func (s *Service) cleanupFinishedTurn(agent *AcpAgent, scopeKey string, turn *serviceActiveTurn, token string) {
	s.mu.Lock()
	active := s.activeTurns[scopeKey]
	released := false
	if active == turn {
		delete(s.activeTurns, scopeKey)
		released = true
	}
	s.mu.Unlock()
	if agent != nil {
		agent.ClearScopeTurn(scopeKey, token)
		agent.mu.Lock()
		if turn != nil && agent.activeTurns[scopeKey] == turn.acp {
			delete(agent.activeTurns, scopeKey)
			delete(agent.turnChats, scopeKey)
		}
		agent.mu.Unlock()
	}
	if released {
		s.Wake()
	}
}

func (s *Service) cancelTurn(turn *serviceActiveTurn) {
	if turn == nil {
		return
	}
	s.mu.Lock()
	already := turn.cancelled
	turn.cancelled = true
	if turn.acp != nil {
		turn.acp.Cancelled = true
	}
	s.mu.Unlock()
	if !already && turn.cancel != nil {
		turn.cancel()
	}
}

func (s *Service) cancelAllTurns(agent *AcpAgent) {
	s.mu.RLock()
	type item struct {
		scope string
		turn  *serviceActiveTurn
	}
	items := make([]item, 0, len(s.activeTurns))
	for scope, turn := range s.activeTurns {
		items = append(items, item{scope: scope, turn: turn})
	}
	s.mu.RUnlock()
	for _, entry := range items {
		if agent != nil {
			agent.MarkScopeCancelling(entry.scope)
		}
		s.cancelTurn(entry.turn)
	}
	for _, entry := range items {
		select {
		case <-entry.turn.taskDone:
		case <-time.After(5 * time.Second):
		}
	}
	for _, entry := range items {
		s.cleanupFinishedTurn(agent, entry.scope, entry.turn, entry.turn.token)
	}
}

// ResumeAfterError 新用户输入可重新尝试故障连接，系统输入不能解除暂停。
func (s *Service) ResumeAfterError() error {
	s.mu.Lock()
	if !(s.paused && s.err != "" && !s.manualPause) {
		s.mu.Unlock()
		return nil
	}
	prevPaused := s.paused
	s.paused = false
	s.mu.Unlock()
	if err := s.persistRuntime(); err != nil {
		s.mu.Lock()
		s.paused = prevPaused
		s.mu.Unlock()
		return err
	}
	s.Wake()
	return nil
}

// Control 对应 Python service.control：仅接受 pause / resume。
func (s *Service) Control(operation string) (map[string]any, error) {
	agent, err := s.RequireAgent()
	if err != nil {
		return nil, err
	}
	switch operation {
	case "pause":
		s.mu.Lock()
		s.paused = true
		s.manualPause = true
		s.mu.Unlock()
		s.cancelAllTurns(agent)
		s.Wake()
		if err := s.persistRuntime(); err != nil {
			return nil, err
		}
	case "resume":
		s.mu.Lock()
		s.paused = false
		s.err = ""
		s.manualPause = false
		s.mu.Unlock()
		s.Wake()
		if err := s.persistRuntime(); err != nil {
			return nil, err
		}
	default:
		return nil, errors.New("Agent control 只接受 pause/resume，电脑控制请使用独立电脑接口。")
	}
	return s.Status(), nil
}

// ---------------------------------------------------------------------------
// 取消任务 / 重置会话 / 权限应答 / 会话控制
// ---------------------------------------------------------------------------

func (s *Service) activeTurnSnapshot() map[string]*serviceActiveTurn {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]*serviceActiveTurn, len(s.activeTurns))
	for scope, turn := range s.activeTurns {
		out[scope] = turn
	}
	return out
}

// CancelTask 取消单个排队任务或正在执行中的指定会话回合，不暂停全局队列。
func (s *Service) CancelTask(taskID, scopeKey string, callerChatID *string) (map[string]any, error) {
	agent, err := s.RequireAgent()
	if err != nil {
		return nil, err
	}
	cleanedTaskID := strings.TrimSpace(taskID)
	cleanedScope := strings.TrimSpace(scopeKey)
	targetScope := ""

	if cleanedTaskID != "" {
		queuedResult, err := agent.PopQueuedTask(cleanedTaskID, callerChatID)
		if err != nil {
			return nil, err
		}
		if queuedResult != nil {
			s.mu.Lock()
			for _, active := range s.activeTurns {
				filtered := make([]string, 0, len(active.batchIDs))
				for _, id := range active.batchIDs {
					if id != cleanedTaskID {
						filtered = append(filtered, id)
					}
				}
				active.batchIDs = filtered
			}
			s.mu.Unlock()
			if err := agent.Save(); err != nil {
				return nil, err
			}
			s.Wake()
			queuedResult["chat_name"] = s.ResolveChatName(stringValueOrEmpty(queuedResult["chat_id"]))
			return queuedResult, nil
		}

		activeScopeForTask := ""
		var activeTurnForTask *serviceActiveTurn
		for scope, active := range s.activeTurnSnapshot() {
			found := false
			s.mu.RLock()
			for _, id := range active.batchIDs {
				if id == cleanedTaskID {
					found = true
					break
				}
			}
			s.mu.RUnlock()
			if !found {
				continue
			}
			activeTok := active.token
			if activeTok == "" {
				activeTok = agent.CurrentTurnToken(scope)
			}
			claimed := agent.TurnClaimedTaskIDs(activeTok)
			if _, ok := claimed[cleanedTaskID]; ok {
				activeScopeForTask = scope
				activeTurnForTask = active
				break
			}
		}
		tracked := agent.tracker.FindTask(cleanedTaskID)
		if activeScopeForTask != "" && activeTurnForTask != nil &&
			((tracked != nil && tracked.Status == TaskStatusRunning) || activeTurnForTask.cancelled) {
			if callerChatID != nil {
				_, chatInTurn := activeTurnForTask.chats[*callerChatID]
				if (tracked != nil && tracked.ChatID != *callerChatID) || (tracked == nil && !chatInTurn) {
					return nil, errors.New("普通聊天只能取消当前聊天发起的任务。")
				}
			}
			targetScope = activeScopeForTask
		} else {
			if tracked == nil {
				return nil, fmt.Errorf("找不到任务：%s", cleanedTaskID)
			}
			if callerChatID != nil && tracked.ChatID != *callerChatID {
				return nil, errors.New("普通聊天只能取消当前聊天发起的任务。")
			}
			if tracked.Status != TaskStatusRunning {
				return nil, fmt.Errorf("任务 %s 当前状态为 %s，无法取消。", cleanedTaskID, tracked.Status)
			}
			targetScope = tracked.ScopeKey
		}
	} else {
		if callerChatID != nil {
			targetScope = agent.ScopeKeyFor(*callerChatID)
			if cleanedScope != "" && cleanedScope != targetScope {
				return nil, errors.New("普通聊天只能取消当前聊天正在执行的任务。")
			}
		} else if cleanedScope != "" {
			targetScope = cleanedScope
		} else {
			turns := s.activeTurnSnapshot()
			switch len(turns) {
			case 0:
				return nil, errors.New("当前没有正在执行的 ACP 任务。")
			case 1:
				for scope := range turns {
					targetScope = scope
				}
			default:
				return nil, errors.New("当前有多个并发会话运行中，请指定 task_id 或 scope_key。")
			}
		}
	}

	snapshot := s.activeTurnSnapshot()
	activeTurn := snapshot[targetScope]
	if activeTurn == nil {
		return nil, errors.New("目标会话当前没有运行中的任务。")
	}

	if callerChatID != nil && !agent.UsesPerChatSessions() {
		agent.mu.Lock()
		pendingEntry, hasPending := agent.pendingTurns[targetScope]
		agent.mu.Unlock()
		if hasPending {
			if strings.TrimSpace(stringValueOrEmpty(pendingEntry["chat_id"])) != *callerChatID {
				return nil, errors.New("共享会话当前执行的不是本聊天的任务，无法取消。")
			}
		} else if _, ok := activeTurn.chats[*callerChatID]; !ok {
			return nil, errors.New("共享会话当前执行的不是本聊天的任务，无法取消。")
		}
	}

	turnToken := activeTurn.token
	if turnToken == "" {
		turnToken = agent.CurrentTurnToken(targetScope)
	}
	if turnToken == "" {
		turnToken = agent.LastTurnToken(targetScope)
	}
	s.mu.RLock()
	turnBatchIDs := append([]string(nil), activeTurn.batchIDs...)
	s.mu.RUnlock()

	agent.MarkScopeCancelling(targetScope)
	removedUnclaimed := []string{}
	if len(turnBatchIDs) > 0 {
		removedUnclaimed = agent.RemoveUnclaimedBatch(turnBatchIDs)
	}
	s.cancelTurn(activeTurn)
	<-activeTurn.taskDone
	s.cleanupFinishedTurn(agent, targetScope, activeTurn, turnToken)
	if len(removedUnclaimed) > 0 {
		if err := agent.Save(); err != nil {
			return nil, err
		}
	}
	acknowledged, detached := agent.ReadTurnCancelOutcome(turnToken)
	chatID := agent.ChatIDForScope(targetScope)
	return map[string]any{
		"cancelled":        true,
		"acknowledged":     acknowledged,
		"session_detached": detached,
		"stage":            "running",
		"task_id":          cleanedTaskID,
		"scope_key":        targetScope,
		"chat_id":          chatID,
		"chat_name":        s.ResolveChatName(chatID),
	}, nil
}

// ResetSession 重置指定聊天流的外部 ACP 会话（若正在运行则先中止本轮）。
func (s *Service) ResetSession(scopeKey string, callerChatID *string) (map[string]any, error) {
	agent, err := s.RequireAgent()
	if err != nil {
		return nil, err
	}
	cleanedScope := strings.TrimSpace(scopeKey)
	resolvedScope := ""
	if callerChatID != nil {
		if !agent.UsesPerChatSessions() {
			return nil, errors.New("当前为全局共享会话模式，普通聊天不能重置共享会话。")
		}
		resolvedScope = agent.ScopeKeyFor(*callerChatID)
		if cleanedScope != "" && cleanedScope != resolvedScope {
			return nil, errors.New("普通聊天只能重置当前聊天自己的 ACP 会话。")
		}
	} else if cleanedScope != "" {
		resolvedScope = cleanedScope
	} else if agent.UsesPerChatSessions() {
		resolvedScope = DirectScopeKey
	} else {
		resolvedScope = SharedScopeKey
	}

	s.mu.Lock()
	if s.resettingScopes == nil {
		s.resettingScopes = map[string]int{}
	}
	s.resettingScopes[resolvedScope]++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		remaining := s.resettingScopes[resolvedScope] - 1
		if remaining <= 0 {
			delete(s.resettingScopes, resolvedScope)
		} else {
			s.resettingScopes[resolvedScope] = remaining
		}
		s.mu.Unlock()
		s.Wake()
	}()

	if activeTurn := s.activeTurnSnapshot()[resolvedScope]; activeTurn != nil {
		turnToken := activeTurn.token
		if turnToken == "" {
			turnToken = agent.CurrentTurnToken(resolvedScope)
		}
		agent.MarkScopeCancelling(resolvedScope)
		s.cancelTurn(activeTurn)
		<-activeTurn.taskDone
		s.cleanupFinishedTurn(agent, resolvedScope, activeTurn, turnToken)
	}
	result, err := agent.ResetScope(resolvedScope)
	if err != nil {
		return nil, err
	}
	result["chat_name"] = s.ResolveChatName(stringValueOrEmpty(result["chat_id"]))
	return result, nil
}

// RespondPermission 响应一条挂起的 ACP 工具权限审批请求。
func (s *Service) RespondPermission(requestID string, decision PermissionDecision, optionID string) (map[string]any, error) {
	agent, err := s.RequireAgent()
	if err != nil {
		return nil, err
	}
	result, err := agent.ResolvePermission(requestID, decision, optionID)
	if err != nil {
		return nil, err
	}
	result["chat_name"] = s.ResolveChatName(stringValueOrEmpty(result["chat_id"]))
	return result, nil
}

// SetSessionMode 动态切换指定会话的外部 ACP 模式（session/set_mode）。
func (s *Service) SetSessionMode(scopeKey, modeID string) (map[string]any, error) {
	agent, err := s.RequireAgent()
	if err != nil {
		return nil, err
	}
	resolved := strings.TrimSpace(scopeKey)
	if resolved == "" {
		if agent.UsesPerChatSessions() {
			resolved = DirectScopeKey
		} else {
			resolved = SharedScopeKey
		}
	}
	result, err := agent.SetSessionMode(context.Background(), resolved, modeID)
	if err != nil {
		return nil, err
	}
	result["chat_name"] = s.ResolveChatName(stringValueOrEmpty(result["chat_id"]))
	return result, nil
}

// SetSessionConfig 动态修改指定会话的外部 ACP 配置选项（session/set_config_option）。
func (s *Service) SetSessionConfig(scopeKey, configID string, value any) (map[string]any, error) {
	agent, err := s.RequireAgent()
	if err != nil {
		return nil, err
	}
	resolved := strings.TrimSpace(scopeKey)
	if resolved == "" {
		if agent.UsesPerChatSessions() {
			resolved = DirectScopeKey
		} else {
			resolved = SharedScopeKey
		}
	}
	result, err := agent.SetSessionConfig(context.Background(), resolved, configID, value)
	if err != nil {
		return nil, err
	}
	result["chat_name"] = s.ResolveChatName(stringValueOrEmpty(result["chat_id"]))
	return result, nil
}

// ---------------------------------------------------------------------------
// 状态查询
// ---------------------------------------------------------------------------

// StatusForChat 返回全局（chatID=nil）或按聊天过滤（chatID 非 nil）的状态快照。
func (s *Service) StatusForChat(chatID *string) map[string]any {
	s.mu.RLock()
	enabled := s.cfg.Enabled
	cfgCopy := s.cfg
	paused := s.paused
	errText := s.err
	agent := s.acp
	activeCount := len(s.activeTurns)
	s.mu.RUnlock()

	isScoped := chatID != nil
	var external any
	if !isScoped && agent != nil {
		if sid := agent.ExternalSessionID(); sid != "" {
			external = sid
		}
	}
	agentState := "stopped"
	if agent != nil {
		agentState = string(agent.State())
	}
	sessionScope := cfgCopy.SessionScope
	if cfgCopy.Connection == AgentConnectionDSHDesktop {
		sessionScope = "shared"
	}
	maxConcurrent := cfgCopy.MaxConcurrentTurns
	if agent != nil {
		maxConcurrent = agent.EffectiveMaxConcurrentTurns()
	}
	base := map[string]any{
		"enabled":             enabled,
		"name":                AgentName,
		"agent_id":            AgentID,
		"backend":             "acp",
		"external_session_id": external,
		"paused":              paused,
		"error": func() string {
			if isScoped {
				return ""
			}
			return errText
		}(),
		"agent_state":          agentState,
		"session_scope":        sessionScope,
		"permission_policy":    cfgCopy.ACPPermissionPolicy,
		"max_concurrent_turns": maxConcurrent,
		"acp_turn_timeout":     cfgCopy.ACPTurnTimeout,
		"acp_approval_timeout": cfgCopy.ACPApprovalTimeout,
		"active_turns_count": func() int {
			if isScoped {
				return 0
			}
			return activeCount
		}(),
		"total_queued_count":            0,
		"legacy_shared_session_present": false,
	}
	if agent == nil {
		base["active_tasks"] = []map[string]any{}
		base["queued_tasks"] = []map[string]any{}
		base["recent_tasks"] = []map[string]any{}
		base["sessions"] = []map[string]any{}
		base["pending_permissions"] = []map[string]any{}
		return base
	}
	if !isScoped {
		base["total_queued_count"] = len(agent.inboxSnapshot())
		base["legacy_shared_session_present"] = agent.HasLegacySharedSession()
	}
	usesPerChat := agent.UsesPerChatSessions()
	tracked := agent.tracker.Snapshot(SnapshotOptions{
		Inbox:            agent.inboxSnapshot(),
		ScopeResolver:    agent.ScopeKeyFor,
		ChatNameResolver: s.ResolveChatName,
		ChatID:           chatID,
		UsesPerChat:      &usesPerChat,
	})
	for key, value := range tracked {
		base[key] = value
	}
	if isScoped {
		sessions := toMapSlice(tracked["sessions"])
		var ownSession map[string]any
		if len(sessions) > 0 {
			ownSession = sessions[0]
		}
		if ownSession != nil {
			base["external_session_id"] = ownSession["external_session_id"]
			base["error"] = stringValueOrEmpty(ownSession["last_error"])
		} else {
			base["external_session_id"] = nil
			base["error"] = ""
		}
		activeTasks := toMapSlice(tracked["active_tasks"])
		if len(activeTasks) > 0 {
			base["active_turns_count"] = 1
		} else {
			base["active_turns_count"] = 0
		}
		if ownSession != nil {
			if state, ok := ownSession["state"].(string); ok {
				base["agent_state"] = state
			}
		} else if len(activeTasks) > 0 {
			hasTool := false
			for _, task := range activeTasks {
				if tool, ok := task["active_tool"].(string); ok && tool != "" {
					hasTool = true
					break
				}
			}
			if hasTool {
				base["agent_state"] = "tool"
			} else {
				base["agent_state"] = "thinking"
			}
		} else {
			base["agent_state"] = "idle"
		}
	}
	return base
}
