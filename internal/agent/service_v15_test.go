package agent

// 本文件对应 MaiBot v1.5.0 src/agent/service.py 主链路切换的回归测试：
//   - AcpAgent 调度循环、max_concurrent_turns 并发、队列与 status（全局/按 chat）；
//   - control pause/resume、运行态 runtime.json 持久化与损坏隔离、ResumeAfterError；
//   - cancel_task（运行中/排队/权限校验）、reset_session、respond_permission、
//     set_session_mode / set_session_config 包装。

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
)

type asyncServiceFixture struct {
	mu       sync.Mutex
	requests []receivedRequest
}

func (f *asyncServiceFixture) snapshot() []receivedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]receivedRequest, len(f.requests))
	copy(out, f.requests)
	return out
}

func (f *asyncServiceFixture) countMethod(method string) int {
	return countRequests(f.snapshot(), method)
}

func respondStopReason(writer *FrameWriter, req *RPCRequest, stopReason string) {
	msg, err := NewRPCResponse(req.ID, map[string]any{"stopReason": stopReason})
	if err != nil {
		return
	}
	_ = writer.WriteMessage(msg)
}

func newAsyncServiceFixture(
	t *testing.T,
	mutate func(*config.AgentConfig),
	onPrompt func(req *RPCRequest, writer *FrameWriter),
	onNotify func(method string, params map[string]any),
) (*Service, *asyncServiceFixture) {
	t.Helper()
	cfg := config.DefaultAgentConfig()
	cfg.Enabled = true
	cfg.ACPCwd = t.TempDir()
	cfg.ACPTimeout = 2
	if mutate != nil {
		mutate(&cfg)
	}
	svc := New(cfg)
	fixture := &asyncServiceFixture{}
	var counter atomic.Int32
	svc.SetACPTransportFactory(func(ctx context.Context, cfg config.AgentConfig, cwd string, mcpPort *int) (Transport, error) {
		clientRead, serverWrite := io.Pipe()
		serverRead, clientWrite := io.Pipe()
		reader := NewFrameReader(serverRead)
		writer := NewFrameWriter(serverWrite)
		go func() {
			for {
				data, err := reader.ReadMessage()
				if err != nil {
					return
				}
				req, resp, err := ParseRPCMessage(data)
				if err != nil || resp != nil || req == nil {
					continue
				}
				fixture.mu.Lock()
				fixture.requests = append(fixture.requests, receivedRequest{Method: req.Method, Params: req.Params})
				fixture.mu.Unlock()
				if req.IsNotification() {
					if onNotify != nil {
						onNotify(req.Method, decodeParamsMap(req.Params))
					}
					continue
				}
				if req.Method == MethodSessionPrompt && onPrompt != nil {
					go onPrompt(req, writer)
					continue
				}
				reply := standardAcpAgentReply(&counter)(req)
				if reply.errCode != 0 {
					payload := map[string]any{
						"jsonrpc": JSONRPCVersion,
						"id":      rpcIDValue(req.ID),
						"error": map[string]any{
							"code":    reply.errCode,
							"message": reply.errMessage,
						},
					}
					_ = writer.WriteMessage(payload)
					continue
				}
				msg, err := NewRPCResponse(req.ID, reply.result)
				if err != nil {
					return
				}
				if err := writer.WriteMessage(msg); err != nil {
					return
				}
			}
		}()
		return NewPipeTransport(struct {
			io.Reader
			io.Writer
			io.Closer
		}{Reader: clientRead, Writer: clientWrite, Closer: CloserFunc(func() error {
			_ = clientRead.Close()
			_ = clientWrite.Close()
			return nil
		})}), nil
	})
	t.Cleanup(func() { _ = svc.Stop(context.Background()) })
	return svc, fixture
}

func TestServiceV15SchedulerStatusAndControls(t *testing.T) {
	svc, fixture := newAsyncServiceFixture(t, func(c *config.AgentConfig) {
		c.MaxConcurrentTurns = 2
	}, func(req *RPCRequest, writer *FrameWriter) {
		respondStopReason(writer, req, "end_turn")
	}, nil)
	svc.SetPolicyProvider(func() string { return "SERVICE-POLICY" })
	svc.SetContextProvider(func() string { return "SERVICE-CONTEXT" })
	require.NoError(t, svc.Start(context.Background()))
	agent, err := svc.RequireAgent()
	require.NoError(t, err)
	require.NotNil(t, agent)

	id1, err := agent.Enqueue("t1", nil, "user", "chat-1", "")
	require.NoError(t, err)
	id2, err := agent.Enqueue("t2", nil, "user", "chat-1", "")
	require.NoError(t, err)
	waitUntil(t, 3*time.Second, func() bool {
		t1 := agent.tracker.FindTask(id1)
		t2 := agent.tracker.FindTask(id2)
		return t1 != nil && t1.Status == TaskStatusCompleted &&
			t2 != nil && t2.Status == TaskStatusCompleted &&
			len(agent.inboxSnapshot()) == 0 && svc.activeTurnCount() == 0
	}, "调度器未完成任务批次")
	assert.GreaterOrEqual(t, fixture.countMethod(MethodSessionPrompt), 1)

	// 全局 status。
	status := svc.Status()
	assert.Equal(t, true, status["enabled"])
	assert.Equal(t, "acp", status["backend"])
	assert.Equal(t, AgentName, status["name"])
	assert.Equal(t, AgentID, status["agent_id"])
	assert.Equal(t, false, status["paused"])
	assert.Equal(t, "", status["error"])
	assert.Equal(t, "per_chat", status["session_scope"])
	assert.Equal(t, "full_access", status["permission_policy"])
	assert.Equal(t, 2, status["max_concurrent_turns"])
	assert.Equal(t, float64(600), status["acp_turn_timeout"])
	assert.Equal(t, float64(1800), status["acp_approval_timeout"])
	assert.Equal(t, 0, status["active_turns_count"])
	assert.Equal(t, 0, status["total_queued_count"])
	assert.Equal(t, false, status["legacy_shared_session_present"])
	assert.Equal(t, "sid-1", status["external_session_id"])
	sessions := toMapSlice(status["sessions"])
	require.Len(t, sessions, 1)
	assert.Equal(t, "chat-1", sessions[0]["chat_id"])
	assert.Equal(t, "sid-1", sessions[0]["external_session_id"])

	// 按聊天过滤的 status。
	chat1 := "chat-1"
	status1 := svc.StatusForChat(&chat1)
	assert.Equal(t, "sid-1", status1["external_session_id"])
	assert.Equal(t, "", status1["error"])
	assert.Equal(t, 0, status1["active_turns_count"])
	assert.Equal(t, "idle", status1["agent_state"])
	assert.Equal(t, true, status1["enabled"])
	chat2 := "chat-2"
	status2 := svc.StatusForChat(&chat2)
	assert.Nil(t, status2["external_session_id"])
	assert.Equal(t, "", status2["error"])
	assert.Equal(t, "idle", status2["agent_state"])
	assert.Empty(t, toMapSlice(status2["sessions"]))

	// 会话模式/配置控制包装。
	modeResult, err := svc.SetSessionMode("chat-1", "plan")
	require.NoError(t, err)
	assert.Equal(t, true, modeResult["updated"])
	assert.Equal(t, "chat-1", modeResult["chat_id"])
	assert.Equal(t, "", modeResult["chat_name"])
	assert.Equal(t, "sid-1", modeResult["session_id"])
	assert.Equal(t, "act", modeResult["mode_id"])
	cfgResult, err := svc.SetSessionConfig("chat-1", "thinking", true)
	require.NoError(t, err)
	assert.Equal(t, true, cfgResult["updated"])
	assert.Equal(t, "thinking", cfgResult["config_id"])
	assert.Equal(t, true, cfgResult["value"])
	assert.Equal(t, "sid-1", cfgResult["session_id"])
	// 权限应答未知请求报错。
	_, err = svc.RespondPermission("missing-request", PermissionRejectOnce, "")
	require.Error(t, err)
	// RequireOwner 校验。
	require.NoError(t, svc.RequireOwner(AgentID))
	err = svc.RequireOwner("other-id")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "跨聊天读取由独立 Agent 执行")

	// ---- 控制：pause 取消/阻止调度并落盘，resume 恢复 ----
	pausedStatus, err := svc.Control("pause")
	require.NoError(t, err)
	assert.Equal(t, true, pausedStatus["paused"])
	require.Equal(t, true, svc.Paused())
	runtimeMap, exists, err := readJSONMapIfExists(filepath.Join(svc.Root(), "runtime.json"))
	require.NoError(t, err)
	require.True(t, exists)
	assert.Equal(t, true, runtimeMap["paused"])
	assert.Equal(t, true, runtimeMap["manual_pause"])
	assert.Equal(t, "", runtimeMap["error"])

	// 暂停期间入队不调度；同时入队两条同聊天任务，恢复后合批为一个 prompt。
	promptBaseline := fixture.countMethod(MethodSessionPrompt)
	id3, err := agent.Enqueue("queued-while-paused", nil, "user", "chat-1", "")
	require.NoError(t, err)
	id3b, err := agent.Enqueue("queued-while-paused-2", nil, "user", "chat-1", "")
	require.NoError(t, err)
	time.Sleep(120 * time.Millisecond)
	assert.Equal(t, promptBaseline, fixture.countMethod(MethodSessionPrompt), "暂停期间不得调度新任务")
	assert.Equal(t, 2, svc.Status()["total_queued_count"])
	assert.Equal(t, 0, svc.Status()["active_turns_count"])

	resumedStatus, err := svc.Control("resume")
	require.NoError(t, err)
	assert.Equal(t, false, resumedStatus["paused"])
	waitUntil(t, 3*time.Second, func() bool {
		t1 := agent.tracker.FindTask(id3)
		t2 := agent.tracker.FindTask(id3b)
		return t1 != nil && t1.Status == TaskStatusCompleted &&
			t2 != nil && t2.Status == TaskStatusCompleted && len(agent.inboxSnapshot()) == 0
	}, "恢复后队列任务未执行")
	assert.Equal(t, promptBaseline+1, fixture.countMethod(MethodSessionPrompt), "同聊天两条排队任务应合批为一个 prompt")

	// 非法 control 操作。
	_, err = svc.Control("reboot")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Agent control 只接受 pause/resume")

	// ResumeAfterError：故障暂停可恢复，手动暂停不可由新请求恢复。
	svc.mu.Lock()
	svc.paused = true
	svc.err = "fault"
	svc.manualPause = false
	svc.mu.Unlock()
	require.NoError(t, svc.ResumeAfterError())
	assert.False(t, svc.Paused())
	svc.mu.Lock()
	assert.Equal(t, "fault", svc.err)
	svc.paused = true
	svc.err = "fault"
	svc.manualPause = true
	svc.mu.Unlock()
	require.NoError(t, svc.ResumeAfterError())
	assert.True(t, svc.Paused(), "手动暂停不得被 ResumeAfterError 解除")
	_, _ = svc.Control("resume")

	// 未启动服务调用 RequireAgent 报错。
	stopped := New(config.DefaultAgentConfig())
	_, err = stopped.RequireAgent()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Agent 未启动")
}

func TestServiceV15ConcurrentTurnsCancelAndReset(t *testing.T) {
	// ---- ① max_concurrent_turns=2：两个聊天并发执行 ----
	var activePrompts atomic.Int32
	var releaseOnce sync.Once
	bothStarted := make(chan struct{})
	promptGate := make(chan struct{})
	svc, fixture := newAsyncServiceFixture(t, func(c *config.AgentConfig) {
		c.MaxConcurrentTurns = 2
		c.MaxChatSessions = 2
	}, func(req *RPCRequest, writer *FrameWriter) {
		cur := activePrompts.Add(1)
		if cur >= 2 {
			releaseOnce.Do(func() { close(bothStarted) })
		}
		<-promptGate
		respondStopReason(writer, req, "end_turn")
		activePrompts.Add(-1)
	}, nil)
	require.NoError(t, svc.Start(context.Background()))
	agent, err := svc.RequireAgent()
	require.NoError(t, err)
	idA, err := agent.Enqueue("A", nil, "user", "chat-A", "")
	require.NoError(t, err)
	idB, err := agent.Enqueue("B", nil, "user", "chat-B", "")
	require.NoError(t, err)
	select {
	case <-bothStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("两个聊天未并发进入 session/prompt")
	}
	status := svc.Status()
	assert.Equal(t, 2, status["active_turns_count"])
	assert.Equal(t, 2, len(toMapSlice(status["active_tasks"])))
	close(promptGate)
	waitUntil(t, 3*time.Second, func() bool {
		a := agent.tracker.FindTask(idA)
		b := agent.tracker.FindTask(idB)
		return a != nil && a.Status == TaskStatusCompleted && b != nil && b.Status == TaskStatusCompleted &&
			svc.activeTurnCount() == 0
	}, "并发回合未全部完成")
	assert.Equal(t, 2, fixture.countMethod(MethodSessionNew))
	_ = svc.Stop(context.Background())

	// ---- ② 运行中取消：共享取消确认、task 状态与队列收尾 ----
	promptStarted := make(chan struct{}, 1)
	cancelSeen := make(chan struct{}, 1)
	cancelSvc, cancelFixture := newAsyncServiceFixture(t, nil,
		func(req *RPCRequest, writer *FrameWriter) {
			select {
			case promptStarted <- struct{}{}:
			default:
			}
			select {
			case <-cancelSeen:
			case <-time.After(2 * time.Second):
			}
			respondStopReason(writer, req, "cancelled")
		},
		func(method string, params map[string]any) {
			if method == MethodSessionCancel {
				select {
				case cancelSeen <- struct{}{}:
				default:
				}
			}
		})
	require.NoError(t, cancelSvc.Start(context.Background()))
	cancelAgent, err := cancelSvc.RequireAgent()
	require.NoError(t, err)
	runningID, err := cancelAgent.Enqueue("run", nil, "user", "chat-1", "")
	require.NoError(t, err)
	select {
	case <-promptStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("未进入 session/prompt")
	}
	waitUntil(t, 2*time.Second, func() bool {
		task := cancelAgent.tracker.FindTask(runningID)
		return task != nil && task.Status == TaskStatusRunning && cancelSvc.Status()["active_turns_count"] == 1
	}, "任务未进入 running 状态")

	// 取消运行中回合（不指定 task/scope，当前唯一活跃回合）。
	cancelResult, err := cancelSvc.CancelTask("", "", nil)
	require.NoError(t, err)
	assert.Equal(t, true, cancelResult["cancelled"])
	assert.Equal(t, true, cancelResult["acknowledged"])
	assert.Equal(t, false, cancelResult["session_detached"])
	assert.Equal(t, "running", cancelResult["stage"])
	assert.Equal(t, "chat-1", cancelResult["scope_key"])
	assert.Equal(t, "chat-1", cancelResult["chat_id"])
	task := cancelAgent.tracker.FindTask(runningID)
	require.NotNil(t, task)
	assert.Equal(t, TaskStatusCancelled, task.Status)
	assert.Equal(t, 0, cancelSvc.Status()["active_turns_count"])
	assert.Equal(t, "cancelled", scopeStopReasonOf(cancelAgent, "chat-1"))
	assert.Equal(t, 1, cancelFixture.countMethod(MethodSessionCancel))
	assert.Equal(t, "sid-1", cancelAgent.OpenSessionID("chat-1"), "取消确认后会话仍保留")

	// 无活跃回合时取消报错。
	_, err = cancelSvc.CancelTask("", "", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "当前没有正在执行的 ACP 任务")

	// 取消排队任务 + 权限校验。
	_, err = cancelSvc.Control("pause")
	require.NoError(t, err)
	queuedID, err := cancelAgent.Enqueue("queued", nil, "user", "chat-2", "")
	require.NoError(t, err)
	wrongChat := "other-chat"
	_, err = cancelSvc.CancelTask(queuedID, "", &wrongChat)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "普通聊天只能取消当前聊天发起的任务")
	queuedResult, err := cancelSvc.CancelTask(queuedID, "", nil)
	require.NoError(t, err)
	require.NotNil(t, queuedResult)
	assert.Equal(t, "queued", queuedResult["stage"])
	assert.Equal(t, queuedID, queuedResult["task_id"])
	assert.Equal(t, TaskStatusCancelled, cancelAgent.tracker.FindTask(queuedID).Status)
	_, err = cancelSvc.CancelTask("missing-task", "", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "找不到任务")
	_, _ = cancelSvc.Control("resume")

	// ResetSession：移除绑定、发送 session/close、清理持久化。
	other := "other"
	_, err = cancelSvc.ResetSession("chat-1", &other)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "普通聊天只能重置当前聊天自己的 ACP 会话")
	resetResult, err := cancelSvc.ResetSession("chat-1", nil)
	require.NoError(t, err)
	assert.Equal(t, true, resetResult["reset"])
	assert.Equal(t, "chat-1", resetResult["scope_key"])
	assert.Equal(t, "sid-1", resetResult["previous_session_id"])
	assert.Equal(t, "", resetResult["chat_name"])
	waitUntil(t, 2*time.Second, func() bool {
		return requestWithParams(cancelFixture.snapshot(), "session/close", "sessionId", "sid-1")
	}, "ResetSession 应关闭远端会话")
	assert.Equal(t, "", cancelAgent.OpenSessionID("chat-1"))
	_, exists := cancelAgent.backendState["sessions"].(map[string]any)["chat-1"]
	assert.False(t, exists)

	// ---- ③ shared 模式普通聊天不能重置共享会话 ----
	sharedSvc, _ := newAsyncServiceFixture(t, func(c *config.AgentConfig) {
		c.SessionScope = "shared"
	}, func(req *RPCRequest, writer *FrameWriter) {
		respondStopReason(writer, req, "end_turn")
	}, nil)
	require.NoError(t, sharedSvc.Start(context.Background()))
	caller := "chat-owner"
	_, err = sharedSvc.ResetSession("", &caller)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "当前为全局共享会话模式")
}

func TestServiceV15RuntimeStatePersistenceAndCorruption(t *testing.T) {
	cfg := config.DefaultAgentConfig()
	cfg.Enabled = true
	cfg.ACPCwd = t.TempDir()
	root := cfg.ACPCwd
	runtimePath := filepath.Join(root, "runtime.json")

	// ---- ① 损坏的 runtime.json 被隔离并暂停等待手动恢复 ----
	require.NoError(t, os.WriteFile(runtimePath, []byte("{not-json"), 0o644))
	svc := New(cfg)
	t.Cleanup(func() { _ = svc.Stop(context.Background()) })
	require.NoError(t, svc.Start(context.Background()))
	assert.True(t, svc.Paused())
	status := svc.Status()
	assert.Equal(t, true, status["paused"])
	assert.Contains(t, status["error"], "运行状态文件损坏")
	assert.Contains(t, status["error"], ".corrupt.")
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	hasBackup := false
	for _, entry := range entries {
		if strings.Contains(entry.Name(), "runtime.json.corrupt.") {
			hasBackup = true
		}
	}
	assert.True(t, hasBackup, "损坏文件应保留备份")
	// 手动暂停可经 Control resume 恢复。
	_, err = svc.Control("resume")
	require.NoError(t, err)
	assert.False(t, svc.Paused())
	require.NoError(t, svc.Stop(context.Background()))

	// ---- ② 手动暂停跨重启恢复，并可经 Control resume 解除 ----
	svc2 := New(cfg)
	t.Cleanup(func() { _ = svc2.Stop(context.Background()) })
	require.NoError(t, svc2.Start(context.Background()))
	_, err = svc2.Control("pause")
	require.NoError(t, err)
	require.NoError(t, svc2.Stop(context.Background()))

	svc3 := New(cfg)
	t.Cleanup(func() { _ = svc3.Stop(context.Background()) })
	require.NoError(t, svc3.Start(context.Background()))
	assert.True(t, svc3.Paused())
	assert.Equal(t, true, svc3.Status()["paused"])
	// ResumeAfterError 不解除手动暂停。
	require.NoError(t, svc3.ResumeAfterError())
	assert.True(t, svc3.Paused())
	_, err = svc3.Control("resume")
	require.NoError(t, err)
	assert.False(t, svc3.Paused())
	// runtime.json 已写回 paused=false/manual_pause=false。
	rm, exists, err := readJSONMapIfExists(runtimePath)
	require.NoError(t, err)
	require.True(t, exists)
	assert.Equal(t, false, rm["paused"])
	assert.Equal(t, false, rm["manual_pause"])

	// ---- ③ 旧格式 paused/error 无 manual_pause 时默认 = paused && !error ----
	require.NoError(t, writeJSONMap(runtimePath, map[string]any{"paused": true, "error": ""}))
	svc4 := New(cfg)
	t.Cleanup(func() { _ = svc4.Stop(context.Background()) })
	require.NoError(t, svc4.Start(context.Background()))
	assert.True(t, svc4.Paused())
	svc4.mu.RLock()
	manual := svc4.manualPause
	svc4.mu.RUnlock()
	assert.True(t, manual)
	assert.False(t, errors.Is(nil, os.ErrNotExist))
}
