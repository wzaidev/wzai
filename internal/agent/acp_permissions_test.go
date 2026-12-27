package agent

// 本文件对应 Python 版 src/agent/acp_permissions.py 的移植回归测试：
//   1. HandleRequest 三档策略快速放行 / 审批等待 / Resolve 校验 / CancelScope / ctx 取消；
//   2. RecordToolCall + EnrichToolCall 补全、MakeWriteGuard 回合有效性复核、
//      MakeDeliveryFailureHandler 连接/回合/审批/摘除分支与 IM 待审批通知。

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type notifiedApproval struct {
	chatID, title, requestID, scopeKey, turnToken string
}

type fakePermissionHost struct {
	mu              sync.Mutex
	sessions        map[string]*ScopeSession
	abandoned       map[string]bool
	pendingChat     map[string]string
	activeChats     map[string][]string
	remoteCwd       string
	workspaceCwd    string
	policy          string
	remoteWorkspace bool
	tracker         *AgentTaskTracker
	pulses          map[string]int
	notified        []notifiedApproval
	chatIDs         map[string]string

	connection       any
	activeTurns      map[string]*AcpActiveTurn
	cancellingScopes []string
	detached         [][2]string
	rollbackCalls    int
	rollbackResult   bool
	wakeCount        int
}

func newFakePermissionHost() *fakePermissionHost {
	return &fakePermissionHost{
		sessions:       map[string]*ScopeSession{},
		abandoned:      map[string]bool{},
		pendingChat:    map[string]string{},
		activeChats:    map[string][]string{},
		policy:         string(PermissionPolicyApprovalRequired),
		tracker:        NewAgentTaskTracker(10),
		pulses:         map[string]int{},
		chatIDs:        map[string]string{},
		activeTurns:    map[string]*AcpActiveTurn{},
		rollbackResult: true,
	}
}

func (f *fakePermissionHost) addSession(s *ScopeSession) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessions[s.ScopeKey] = s
}

func (f *fakePermissionHost) FindSessionByID(sessionID string) *ScopeSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sessions {
		s.Lock()
		match := s.SessionID == sessionID && sessionID != ""
		s.Unlock()
		if match {
			return s
		}
	}
	return nil
}

func (f *fakePermissionHost) SessionByScope(scopeKey string) *ScopeSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sessions[scopeKey]
}

func (f *fakePermissionHost) IsSessionAbandoned(sessionID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.abandoned[sessionID]
}

func (f *fakePermissionHost) PendingTurnChatID(scopeKey string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pendingChat[scopeKey]
}

func (f *fakePermissionHost) ActiveTurnChats(scopeKey string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.activeChats[scopeKey]...)
}

func (f *fakePermissionHost) RemoteCwd() string          { return f.remoteCwd }
func (f *fakePermissionHost) WorkspaceCwd() string       { return f.workspaceCwd }
func (f *fakePermissionHost) PermissionPolicy() string   { return f.policy }
func (f *fakePermissionHost) RemoteWorkspace() bool      { return f.remoteWorkspace }
func (f *fakePermissionHost) Tracker() *AgentTaskTracker { return f.tracker }

func (f *fakePermissionHost) PulsePromptActivity(scopeKey string) {
	f.mu.Lock()
	f.pulses[scopeKey]++
	f.mu.Unlock()
}

func (f *fakePermissionHost) NotifyApprovalPending(chatID, title, requestID, scopeKey, turnToken string) {
	f.mu.Lock()
	f.notified = append(f.notified, notifiedApproval{chatID, title, requestID, scopeKey, turnToken})
	f.mu.Unlock()
}

func (f *fakePermissionHost) ChatIDForScope(scopeKey string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.chatIDs[scopeKey]
}

func (f *fakePermissionHost) CurrentConnection() any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connection
}

func (f *fakePermissionHost) ConnectionMatches(expected any) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connection == expected
}

func (f *fakePermissionHost) ActiveTurn(scopeKey string) *AcpActiveTurn {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.activeTurns[scopeKey]
}

func (f *fakePermissionHost) MarkScopeCancelling(scopeKey string) {
	f.mu.Lock()
	f.cancellingScopes = append(f.cancellingScopes, scopeKey)
	f.mu.Unlock()
}

func (f *fakePermissionHost) DetachAbandonedSession(scopeKey, sessionID string) {
	f.mu.Lock()
	f.detached = append(f.detached, [2]string{scopeKey, sessionID})
	f.mu.Unlock()
}

func (f *fakePermissionHost) SaveRollbackBestEffort(retries int) bool {
	f.mu.Lock()
	f.rollbackCalls++
	f.mu.Unlock()
	return f.rollbackResult
}

func (f *fakePermissionHost) WakeService() {
	f.mu.Lock()
	f.wakeCount++
	f.mu.Unlock()
}

func permissionOptions() []map[string]any {
	return []map[string]any{
		{"kind": "allow_always", "optionId": "opt-always", "name": "总是允许"},
		{"kind": "allow_once", "optionId": "opt-allow", "name": "允许一次"},
		{"kind": "reject_once", "optionId": "opt-reject", "name": "拒绝一次"},
	}
}

func newPermissionSession(scopeKey, sessionID, token string) *ScopeSession {
	return &ScopeSession{
		ScopeKey: scopeKey, SessionID: sessionID, TurnToken: token, TurnSeq: 1,
		PendingPermissionIDs: map[string]struct{}{},
		TrackedToolCalls:     map[string]map[string]any{},
	}
}

func waitForPendingPermission(t *testing.T, tr *AgentTaskTracker, scopeKey string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if tr.HasPendingPermissions(scopeKey) {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("等待作用域 %s 的待审批权限超时", scopeKey)
}

func outcomeKindOption(resp map[string]any) (string, string) {
	outcome, _ := resp["outcome"].(map[string]any)
	kind, _ := outcome["outcome"].(string)
	optionID, _ := outcome["optionId"].(string)
	return kind, optionID
}

func waitAsyncResult(t *testing.T, ch <-chan map[string]any) map[string]any {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(2 * time.Second):
		t.Fatal("等待 HandleRequest 结果超时")
		return nil
	}
}

// TestACPPermissionRequestFlow 验证快速放行、审批等待/Resolve 校验、取消与 ctx 取消。
func TestACPPermissionRequestFlow(t *testing.T) {
	host := newFakePermissionHost()
	host.policy = string(PermissionPolicyApprovalRequired)
	host.workspaceCwd = t.TempDir()
	host.chatIDs["chatA"] = "chatA"
	host.activeChats["chatA"] = []string{"chatA"}
	sessionA := newPermissionSession("chatA", "sid-A", "tok-A")
	host.addSession(sessionA)
	ctrl := NewAcpPermissionController(host)

	// ① 干净的只读请求 ⇒ 自动放行，且必须选 allow_once（绝不选排在前面的 allow_always）。
	readParams := map[string]any{
		"sessionId": "sid-A",
		"options":   permissionOptions(),
		"toolCall": map[string]any{
			"toolCallId": "read-1", "kind": "read", "title": "读文件",
			"rawInput": map[string]any{"path": "a.txt"},
		},
	}
	resp := ctrl.HandleRequest(context.Background(), readParams)
	kind, optionID := outcomeKindOption(resp)
	assert.Equal(t, "selected", kind)
	assert.Equal(t, "opt-allow", optionID, "自动放行只能使用 allow_once")
	assert.Empty(t, ctrl.waiters)
	assert.False(t, host.tracker.HasPendingPermissions("chatA"))

	// ② auto_accept_edits：工作区内的编辑自动 allow_once。
	host.policy = string(PermissionPolicyAutoAcceptEdits)
	insideParams := map[string]any{
		"sessionId": "sid-A",
		"options":   permissionOptions(),
		"toolCall": map[string]any{
			"toolCallId": "edit-1", "kind": "edit", "title": "改文件",
			"rawInput": map[string]any{"path": "inside.txt"},
		},
	}
	resp = ctrl.HandleRequest(context.Background(), insideParams)
	kind, optionID = outcomeKindOption(resp)
	assert.Equal(t, "selected", kind)
	assert.Equal(t, "opt-allow", optionID)

	// ③ 工作区外编辑 ⇒ 进入待审批；等待期间校验 Resolve 的 optionId/kind 校验，
	// 成功应答后返回 selected，且清理 tracker/会话待审批状态。
	outsideParams := map[string]any{
		"sessionId": "sid-A",
		"options":   permissionOptions(),
		"toolCall": map[string]any{
			"toolCallId": "edit-2", "kind": "edit", "title": "越界改文件",
			"rawInput": map[string]any{"path": "../outside.txt"},
		},
	}
	resultCh := make(chan map[string]any, 1)
	go func() { resultCh <- ctrl.HandleRequest(context.Background(), outsideParams) }()
	waitForPendingPermission(t, host.tracker, "chatA")

	// 找到唯一挂起的 request_id。
	ctrl.mu.Lock()
	require.Len(t, ctrl.waiters, 1)
	var reqID string
	for id := range ctrl.waiters {
		reqID = id
	}
	ctrl.mu.Unlock()
	require.Len(t, reqID, 32, "request_id 应为 uuid4().hex 等长的 32 位 hex")
	assert.Equal(t, "越界改文件", host.tracker.PendingPermissionTitle(reqID))
	sessionA.Lock()
	_, hasPending := sessionA.PendingPermissionIDs[reqID]
	approvalNotified := sessionA.ApprovalNotified
	sessionA.Unlock()
	assert.True(t, hasPending, "会话应记录 pending_permission_ids")
	assert.True(t, approvalNotified, "首次待审批应置 approval_notified")

	// 无效 optionId / kind 不一致的决策必须被拒绝。
	_, err := ctrl.Resolve(reqID, PermissionAllowOnce, "opt-not-exist")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "不存在于当前请求")
	_, err = ctrl.Resolve(reqID, PermissionAllowOnce, "opt-always")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "不一致")
	// 未提交 optionId ⇒ 按 decision 选择：allow_once 选 opt-allow。
	resolved, err := ctrl.Resolve(reqID, PermissionAllowOnce, "opt-allow")
	require.NoError(t, err)
	assert.Equal(t, true, resolved["resolved"])
	assert.Equal(t, reqID, resolved["request_id"])
	assert.Equal(t, "allow_once", resolved["decision"])
	assert.Equal(t, "opt-allow", resolved["option_id"])
	assert.Equal(t, "chatA", resolved["scope_key"])
	assert.Equal(t, "chatA", resolved["chat_id"])

	resp = waitAsyncResult(t, resultCh)
	kind, optionID = outcomeKindOption(resp)
	assert.Equal(t, "selected", kind)
	assert.Equal(t, "opt-allow", optionID)
	assert.False(t, host.tracker.HasPendingPermissions("chatA"))
	sessionA.Lock()
	assert.Empty(t, sessionA.PendingPermissionIDs)
	assert.False(t, sessionA.ApprovalNotified, "所有待审批清空后 approval_notified 复位")
	sessionA.Unlock()
	ctrl.mu.Lock()
	assert.Empty(t, ctrl.waiters)
	ctrl.mu.Unlock()
	_, err = ctrl.Resolve("missing", PermissionAllowOnce, "")
	assert.ErrorContains(t, err, "不存在或已处理")

	// ④ 提交 reject_once（不传 optionId）⇒ 按 decision 选 reject_once。
	denyCh := make(chan map[string]any, 1)
	go func() { denyCh <- ctrl.HandleRequest(context.Background(), outsideParams) }()
	waitForPendingPermission(t, host.tracker, "chatA")
	ctrl.mu.Lock()
	for id := range ctrl.waiters {
		reqID = id
	}
	ctrl.mu.Unlock()
	_, err = ctrl.Resolve(reqID, PermissionRejectOnce, "")
	require.NoError(t, err)
	resp = waitAsyncResult(t, denyCh)
	kind, optionID = outcomeKindOption(resp)
	assert.Equal(t, "selected", kind)
	assert.Equal(t, "opt-reject", optionID)

	// ⑤ CancelScope 唤醒等待并返回 cancelled，同时清理 tracker 与 pending 状态。
	cancelCh := make(chan map[string]any, 1)
	go func() { cancelCh <- ctrl.HandleRequest(context.Background(), outsideParams) }()
	waitForPendingPermission(t, host.tracker, "chatA")
	ctrl.CancelScope("chatA")
	resp = waitAsyncResult(t, cancelCh)
	kind, _ = outcomeKindOption(resp)
	assert.Equal(t, "cancelled", kind)
	assert.False(t, host.tracker.HasPendingPermissions("chatA"))
	sessionA.Lock()
	assert.Empty(t, sessionA.PendingPermissionIDs)
	sessionA.Unlock()
	assert.NotZero(t, host.pulses["chatA"])

	// ⑥ ctx 取消 ⇒ 同样返回 cancelled 并清理。
	ctx, cancel := context.WithCancel(context.Background())
	ctxCh := make(chan map[string]any, 1)
	go func() { ctxCh <- ctrl.HandleRequest(ctx, outsideParams) }()
	waitForPendingPermission(t, host.tracker, "chatA")
	cancel()
	resp = waitAsyncResult(t, ctxCh)
	kind, _ = outcomeKindOption(resp)
	assert.Equal(t, "cancelled", kind)
	assert.False(t, host.tracker.HasPendingPermissions("chatA"))
	// 已放弃的会话 / 无 turn_token / 不存在的 session 一律 cancelled。
	host.abandoned["sid-A"] = true
	resp = ctrl.HandleRequest(context.Background(), outsideParams)
	kind, _ = outcomeKindOption(resp)
	assert.Equal(t, "cancelled", kind)
	host.abandoned["sid-A"] = false
	noToken := newPermissionSession("chatNoTok", "sid-no-token", "")
	host.addSession(noToken)
	resp = ctrl.HandleRequest(context.Background(), map[string]any{"sessionId": "sid-no-token"})
	kind, _ = outcomeKindOption(resp)
	assert.Equal(t, "cancelled", kind)
	resp = ctrl.HandleRequest(context.Background(), map[string]any{"sessionId": "missing"})
	kind, _ = outcomeKindOption(resp)
	assert.Equal(t, "cancelled", kind)
}

// TestACPPermissionTrackingGuardNotifyDelivery 验证工具调用补全、写锁守卫、
// IM 待审批通知去重与审批回执投递失败处理。
func TestACPPermissionTrackingGuardNotifyDelivery(t *testing.T) {
	host := newFakePermissionHost()
	host.workspaceCwd = t.TempDir()
	host.policy = string(PermissionPolicyApprovalRequired)
	host.pendingChat["chatA"] = "im-chat-A"
	host.chatIDs["chatA"] = "im-chat-A"
	sessionA := newPermissionSession("chatA", "sid-A", "tok-A")
	sessionA.TurnSeq = 5
	host.addSession(sessionA)
	ctrl := NewAcpPermissionController(host)

	// ---- ① RecordToolCall + EnrichToolCall 补全/证据累计 ----
	merged := ctrl.RecordToolCall("sid-A", map[string]any{
		"toolCallId": "c1", "kind": "read", "title": "读文件",
		"rawInput": map[string]any{"path": "a.txt"},
	})
	assert.Equal(t, "读文件", merged["title"])
	enriched, paths, priorWrite, priorExec := ctrl.enrichToolCall("sid-A", map[string]any{
		"toolCallId": "c1",
		"rawInput":   map[string]any{"path": "a.txt"},
	})
	assert.Equal(t, "read", enriched["kind"], "缺失字段应从同 callID 的在途记录补全")
	assert.Equal(t, "读文件", enriched["title"])
	require.False(t, paths.Unknown)
	assert.Equal(t, []string{"a.txt"}, paths.Paths)
	assert.False(t, priorWrite)
	assert.False(t, priorExec)

	// 同一 callID 更新为 edit ⇒ _has_write_or_exec 被累计；路径合并。
	merged = ctrl.RecordToolCall("sid-A", map[string]any{
		"toolCallId": "c1", "kind": "edit",
		"rawInput": map[string]any{"path": "b.txt"},
	})
	assert.Equal(t, true, merged["_has_write_or_exec"])
	assert.Equal(t, false, merged["_has_exec"], "edit 是变更类而不是执行类")
	_, paths, priorWrite, priorExec = ctrl.enrichToolCall("sid-A", map[string]any{"toolCallId": "c1"})
	assert.Equal(t, []string{"a.txt", "b.txt"}, paths.Paths)
	assert.True(t, priorWrite)
	assert.False(t, priorExec)

	// 非读/非变更的显式 kind（execute）⇒ _has_exec 累计。
	merged = ctrl.RecordToolCall("sid-A", map[string]any{
		"toolCallId": "c2", "kind": "execute", "title": "跑命令",
	})
	assert.Equal(t, true, merged["_has_write_or_exec"])
	assert.Equal(t, true, merged["_has_exec"])
	// 未知 callID/空 session ⇒ 不补全，原样返回副本。
	enriched, paths, _, _ = ctrl.enrichToolCall("sid-A", map[string]any{"toolCallId": "unknown"})
	require.False(t, paths.Unknown)
	assert.Empty(t, paths.Paths)
	got := ctrl.RecordToolCall("sid-A", map[string]any{"toolCallId": "", "x": 1})
	assert.Equal(t, 1, got["x"])
	// 后续权限请求会继承 prior flags ⇒ 即使是 read 也会要求审批（不能只看本次 kind）。
	// 把 c1 更新回 read（累积的 _has_write_or_exec 仍为 true）。
	ctrl.RecordToolCall("sid-A", map[string]any{"toolCallId": "c1", "kind": "read"})
	host.policy = string(PermissionPolicyAutoAcceptEdits)
	resCh := make(chan map[string]any, 1)
	go func() {
		resCh <- ctrl.HandleRequest(context.Background(), map[string]any{
			"sessionId": "sid-A", "options": permissionOptions(),
			"toolCall": map[string]any{"toolCallId": "c1"},
		})
	}()
	waitForPendingPermission(t, host.tracker, "chatA")
	ctrl.CancelScope("chatA")
	resp := waitAsyncResult(t, resCh)
	kind, _ := outcomeKindOption(resp)
	assert.Equal(t, "cancelled", kind, "有 prior_write_exec 的 read 不会在 auto_accept_edits 下自动放行")
}

// TestACPPermissionWriteGuardAndDeliveryFailure 验证写锁守卫与回执投递失败处理，
// 并覆盖异步 HandleRequest 的 IM 通知。
func TestACPPermissionWriteGuardAndDeliveryFailure(t *testing.T) {
	host := newFakePermissionHost()
	host.workspaceCwd = t.TempDir()
	host.policy = string(PermissionPolicyApprovalRequired)
	host.pendingChat["chatA"] = "im-chat-A"
	host.chatIDs["chatA"] = "im-chat-A"
	sessionA := newPermissionSession("chatA", "sid-A", "tok-A")
	sessionA.TurnSeq = 5
	host.addSession(sessionA)
	ctrl := NewAcpPermissionController(host)

	// ---- 写锁守卫 ----
	guard := ctrl.MakeWriteGuard(map[string]any{"sessionId": "sid-A"})
	assert.True(t, guard(map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}),
		"非 selected 应答不拦截")
	assert.True(t, guard(map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "x"}}))
	// 会话进入新回合（token 变化）⇒ 旧守卫失效。
	sessionA.Lock()
	sessionA.TurnToken = "tok-B"
	sessionA.Unlock()
	assert.False(t, guard(map[string]any{"outcome": map[string]any{"outcome": "selected"}}),
		"回合 token 已变化，旧应答不得放行")
	assert.True(t, guard(map[string]any{"outcome": map[string]any{"outcome": "rejected"}}))
	// 取消中 ⇒ 失效。
	sessionA.Lock()
	sessionA.TurnToken = "tok-A"
	sessionA.Cancelling = true
	sessionA.Unlock()
	assert.False(t, guard(map[string]any{"outcome": map[string]any{"outcome": "selected"}}))
	sessionA.Lock()
	sessionA.Cancelling = false
	sessionA.Unlock()
	// 没有捕获到回合的守卫（未知 session）对 selected 一律拒绝。
	emptyGuard := ctrl.MakeWriteGuard(map[string]any{"sessionId": "unknown"})
	assert.False(t, emptyGuard(map[string]any{"outcome": map[string]any{"outcome": "selected"}}))

	// ---- IM 待审批通知：同一回合只发一次；取消后 approval_notified 复位可再次通知 ----
	notifyParams := map[string]any{
		"sessionId": "sid-A", "options": permissionOptions(),
		"toolCall": map[string]any{
			"toolCallId": "edit-9", "kind": "edit", "title": "改配置",
			"rawInput": map[string]any{"path": "../outside"},
		},
	}
	ch1 := make(chan map[string]any, 1)
	go func() { ch1 <- ctrl.HandleRequest(context.Background(), notifyParams) }()
	waitForPendingPermission(t, host.tracker, "chatA")
	// 等待异步通知落地。
	deadline := time.Now().Add(2 * time.Second)
	for {
		host.mu.Lock()
		n := len(host.notified)
		host.mu.Unlock()
		if n >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("等待 IM 待审批通知超时")
		}
		time.Sleep(2 * time.Millisecond)
	}
	host.mu.Lock()
	firstNotify := host.notified[0]
	host.mu.Unlock()
	assert.Equal(t, "im-chat-A", firstNotify.chatID)
	assert.Equal(t, "改配置", firstNotify.title)
	assert.Equal(t, "chatA", firstNotify.scopeKey)
	assert.Equal(t, "tok-A", firstNotify.turnToken)
	// 第二条并发待审批：approval_notified 已为 true ⇒ 不再发通知。
	ch2 := make(chan map[string]any, 1)
	go func() { ch2 <- ctrl.HandleRequest(context.Background(), notifyParams) }()
	deadline = time.Now().Add(2 * time.Second)
	for {
		ctrl.mu.Lock()
		nWaiters := len(ctrl.waiters)
		ctrl.mu.Unlock()
		if nWaiters >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("等待第二个待审批登记超时")
		}
		time.Sleep(2 * time.Millisecond)
	}
	// 短暂让通知 goroutine 跑完再断言数量未增加（不依赖固定 sleep 的结论：approval_notified 已置位）。
	ctrl.CancelScope("chatA")
	for _, ch := range []chan map[string]any{ch1, ch2} {
		r := waitAsyncResult(t, ch)
		kind, _ := outcomeKindOption(r)
		assert.Equal(t, "cancelled", kind)
	}
	host.mu.Lock()
	assert.Len(t, host.notified, 1, "同一回合的连续待审批只发一次 IM 通知")
	host.mu.Unlock()
	sessionA.Lock()
	assert.True(t, sessionA.ApprovalNotified,
		"CancelScope 不重置 approval_notified（与 Python 版一致；由新回合/AcpAgent 复位）")
	sessionA.Unlock()

	// ---- 审批回执投递失败处理 ----
	conn1 := &struct{ name string }{"conn1"}
	conn2 := &struct{ name string }{"conn2"}
	host.connection = conn1
	cancelCalled := false
	activeTurn := &AcpActiveTurn{TaskDone: false, CancelTask: func() { cancelCalled = true }}
	host.activeTurns["chatA"] = activeTurn
	sessionA.Lock()
	sessionA.TurnToken = "tok-A"
	sessionA.TurnSeq = 5
	sessionA.PromptActiveToken = "tok-A"
	sessionA.Unlock()
	handler := ctrl.MakeDeliveryFailureHandler(conn1, map[string]any{"sessionId": "sid-A"})

	// 连接已切换 ⇒ 忽略。
	host.connection = conn2
	handler("send failed")
	assert.Empty(t, host.cancellingScopes)
	host.connection = conn1

	// 回合序号变化（已进入新回合）⇒ 忽略。
	sessionA.Lock()
	sessionA.TurnSeq = 6
	sessionA.Unlock()
	handler("send failed")
	assert.Empty(t, host.cancellingScopes)
	sessionA.Lock()
	sessionA.TurnSeq = 5
	sessionA.Unlock()

	// prompt 仍在执行中 ⇒ 标记取消并 CancelTask，不摘除会话。
	handler("send failed")
	assert.Equal(t, []string{"chatA"}, host.cancellingScopes)
	assert.True(t, activeTurn.Cancelled)
	assert.True(t, cancelCalled)
	assert.Empty(t, host.detached)

	// 已在取消收尾中（不重复 cancel）⇒ 只补标记 cancelling。
	activeTurn2 := &AcpActiveTurn{Cancelled: true, TaskDone: false, CancelTask: func() { cancelCalled = true }}
	host.activeTurns["chatA"] = activeTurn2
	cancelCalled = false
	host.cancellingScopes = nil
	handler("send failed")
	assert.Equal(t, []string{"chatA"}, host.cancellingScopes)
	assert.False(t, cancelCalled, "已在取消收尾中不得重复调用 CancelTask")
	assert.Empty(t, host.detached)

	// prompt 不在执行（已完成落盘阶段）⇒ 摘除会话 + 回滚落盘 + 唤醒队列。
	activeTurn2.TaskDone = true
	sessionA.Lock()
	sessionA.PromptActiveToken = ""
	sessionA.Unlock()
	handler("send failed")
	assert.Equal(t, [][2]string{{"chatA", "sid-A"}}, host.detached)
	assert.Equal(t, 1, host.rollbackCalls)
	assert.Equal(t, 1, host.wakeCount)

	// 未实现扩展接口的宿主：返回 no-op handler 不 panic。
	plain := &plainPermissionHost{base: host}
	nop := NewAcpPermissionController(plain).MakeDeliveryFailureHandler(conn1, nil)
	assert.NotPanics(t, func() { nop("x") })
}

// plainPermissionHost 只实现 AcpPermissionHost（不实现 AcpPermissionDeliveryHost）。
type plainPermissionHost struct{ base *fakePermissionHost }

func (p *plainPermissionHost) FindSessionByID(id string) *ScopeSession {
	return p.base.FindSessionByID(id)
}
func (p *plainPermissionHost) SessionByScope(k string) *ScopeSession { return p.base.SessionByScope(k) }
func (p *plainPermissionHost) IsSessionAbandoned(id string) bool {
	return p.base.IsSessionAbandoned(id)
}
func (p *plainPermissionHost) PendingTurnChatID(k string) string { return p.base.PendingTurnChatID(k) }
func (p *plainPermissionHost) ActiveTurnChats(k string) []string { return p.base.ActiveTurnChats(k) }
func (p *plainPermissionHost) RemoteCwd() string                 { return p.base.RemoteCwd() }
func (p *plainPermissionHost) WorkspaceCwd() string              { return p.base.WorkspaceCwd() }
func (p *plainPermissionHost) PermissionPolicy() string          { return p.base.PermissionPolicy() }
func (p *plainPermissionHost) RemoteWorkspace() bool             { return p.base.RemoteWorkspace() }
func (p *plainPermissionHost) Tracker() *AgentTaskTracker        { return p.base.Tracker() }
func (p *plainPermissionHost) PulsePromptActivity(k string)      { p.base.PulsePromptActivity(k) }
func (p *plainPermissionHost) NotifyApprovalPending(a, b, c, d, e string) {
	p.base.NotifyApprovalPending(a, b, c, d, e)
}
func (p *plainPermissionHost) ChatIDForScope(k string) string { return p.base.ChatIDForScope(k) }
