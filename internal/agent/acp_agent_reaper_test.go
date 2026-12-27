package agent

// 本文件覆盖 MaiBot v1.5.0 src/agent/acp_agent.py 的迟到 open session 回收
// （_schedule_aborted_open_cleanup / _reap_late_open）与 Desktop 独立 state_key /
// 共享单会话连接逻辑的回归测试。

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
)

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, message string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal(message)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func pendingSlotCount(agent *AcpAgent) int {
	agent.mu.Lock()
	defer agent.mu.Unlock()
	return len(agent.pendingSlots)
}

func TestAcpAgentLateOpenReaperClosesLateSession(t *testing.T) {
	var sessionNewCount atomic.Int32
	var counter atomic.Int32
	reply := func(req *RPCRequest) scriptedReply {
		if req.Method == MethodSessionNew {
			n := sessionNewCount.Add(1)
			if n == 2 {
				time.Sleep(350 * time.Millisecond)
				return scriptedReply{result: map[string]any{
					"sessionId": "sid-late",
					"configOptions": []any{
						map[string]any{"id": "thinking", "type": "boolean", "category": "thinking", "currentValue": false},
					},
				}}
			}
		}
		return standardAcpAgentReply(&counter)(req)
	}
	agent, _, getServers := newAcpAgentWithTransportFactory(t, func(c *config.AgentConfig) {
		c.MaxChatSessions = 2
		c.ACPTimeout = 0.15
	}, reply)
	require.NoError(t, agent.Load())

	sid1, err := agent.Connect(context.Background(), "chat-1")
	require.NoError(t, err)
	assert.Equal(t, "sid-1", sid1)
	// 保持另一个会话活跃，避免连接因 open 超时被整体回收（迟到回收路径在共享连接上生效）。
	session1 := agent.SessionByScope("chat-1")
	require.NotNil(t, session1)
	session1.Lock()
	session1.Active = true
	session1.Unlock()

	_, err = agent.Connect(context.Background(), "chat-2")
	require.Error(t, err)
	assert.True(t, errors.Is(err, context.DeadlineExceeded), "err=%v", err)
	assert.Contains(t, err.Error(), "等待 ACP 会话打开超时")
	assert.Equal(t, 1, pendingSlotCount(agent), "open 中止时应保留待回收名额")
	assert.Nil(t, agent.FindSessionByID("sid-late"), "迟到会话不得被绑定")

	waitUntil(t, 3*time.Second, func() bool {
		for _, req := range allRequests(getServers()) {
			if req.Method == "session/close" && requestWithParams([]receivedRequest{req}, "session/close", "sessionId", "sid-late") {
				return true
			}
		}
		return false
	}, "迟到 open 会话未按预期发送 session/close")
	waitUntil(t, time.Second, func() bool { return pendingSlotCount(agent) == 0 }, "回收完成后应释放待回收名额")

	assert.True(t, agent.IsSessionAbandoned("sid-late"), "非保存会话的迟到 SID 应加入废弃集合")
	assert.Equal(t, "", agent.OpenSessionID("chat-2"))
	assert.Equal(t, sid1, agent.OpenSessionID("chat-1"), "原有会话不受影响")
	// 迟到会话不写入后端持久化状态（空记录对象可存在但不得带 session_id）。
	if sessions, ok := agent.backendState["sessions"].(map[string]any); ok {
		if entry, ok := sessions["chat-2"].(map[string]any); ok {
			_, hasSID := entry["session_id"]
			assert.False(t, hasSID)
		}
	}
}

func TestAcpAgentLateOpenReaperRequestErrorReleasesSlot(t *testing.T) {
	var sessionNewCount atomic.Int32
	var counter atomic.Int32
	reply := func(req *RPCRequest) scriptedReply {
		if req.Method == MethodSessionNew {
			n := sessionNewCount.Add(1)
			if n == 2 {
				time.Sleep(300 * time.Millisecond)
				return scriptedReply{errCode: CodeMethodNotFound, errMessage: "late error"}
			}
		}
		return standardAcpAgentReply(&counter)(req)
	}
	agent, _, _ := newAcpAgentWithTransportFactory(t, func(c *config.AgentConfig) {
		c.MaxChatSessions = 2
		c.ACPTimeout = 0.12
	}, reply)
	require.NoError(t, agent.Load())
	_, err := agent.Connect(context.Background(), "chat-1")
	require.NoError(t, err)
	session1 := agent.SessionByScope("chat-1")
	require.NotNil(t, session1)
	session1.Lock()
	session1.Active = true
	session1.Unlock()

	_, err = agent.Connect(context.Background(), "chat-2")
	require.Error(t, err)
	assert.True(t, errors.Is(err, context.DeadlineExceeded))
	assert.Equal(t, 1, pendingSlotCount(agent))
	// 迟到响应为 ACPRequestError：不产生会话、不关闭、仅释放名额。
	waitUntil(t, 3*time.Second, func() bool { return pendingSlotCount(agent) == 0 }, "ACPRequestError 迟到结果应释放名额")
	agent.mu.Lock()
	abandonedCount := len(agent.abandoned)
	agent.mu.Unlock()
	assert.Equal(t, 0, abandonedCount, "明确错误响应不产生迟到 SID")
	if sessions, ok := agent.backendState["sessions"].(map[string]any); ok {
		if entry, ok := sessions["chat-2"].(map[string]any); ok {
			_, hasSID := entry["session_id"]
			assert.False(t, hasSID)
		}
	}
}

func TestAcpAgentConnectWaitsForSavedSidReaper(t *testing.T) {
	var counter atomic.Int32
	agent, _, getServers := newAcpAgentWithTransportFactory(t, nil, standardAcpAgentReply(&counter))
	agent.mu.Lock()
	agent.backendState["cwd"] = agent.config.ACPCwd
	agent.backendState["sessions"] = map[string]any{
		"chat-saved": map[string]any{"session_id": "sid-saved"},
	}
	reaperDone := make(chan struct{})
	agent.reapTasks["sid-saved"] = reaperDone
	agent.mu.Unlock()

	type result struct {
		sid string
		err error
	}
	done := make(chan result, 1)
	go func() {
		sid, err := agent.Connect(context.Background(), "chat-saved")
		done <- result{sid: sid, err: err}
	}()
	select {
	case res := <-done:
		t.Fatalf("存在 pending reaper 时 Connect 不应提前完成: %+v", res)
	case <-time.After(120 * time.Millisecond):
	}
	// 模拟回收任务收尾：先从 reapTasks 移除再关闭完成信号。
	agent.mu.Lock()
	delete(agent.reapTasks, "sid-saved")
	agent.mu.Unlock()
	close(reaperDone)
	select {
	case res := <-done:
		require.NoError(t, res.err)
		assert.Equal(t, "sid-saved", res.sid)
	case <-time.After(3 * time.Second):
		t.Fatal("reaper 完成后 Connect 未继续执行")
	}
	all := allRequests(getServers())
	assert.True(t, requestWithParams(all, MethodSessionResume, "sessionId", "sid-saved"))
	assert.Equal(t, "sid-saved", agent.OpenSessionID("chat-saved"))
}

func TestAcpAgentDesktopStateKeyAndSharedSessionPool(t *testing.T) {
	dir1 := t.TempDir()
	manifest1 := filepath.Join(dir1, "desktop-a.json")
	manifest2 := filepath.Join(dir1, "desktop-b.json")

	cfgA := config.DefaultAgentConfig()
	cfgA.Enabled = true
	cfgA.ACPCwd = dir1
	cfgA.Connection = "dsh_desktop"
	cfgA.SessionScope = "per_chat"
	cfgA.DesktopManifest = manifest1
	svcA := New(cfgA)
	t.Cleanup(func() { _ = svcA.Stop(context.Background()) })
	agentA := NewAcpAgent(svcA)
	assert.Equal(t, "acp_desktop:"+normalizeDesktopStatePath(manifest1), agentA.StateKey())
	assert.False(t, agentA.UsesPerChatSessions(), "Desktop 连接始终共享单会话")
	assert.Equal(t, "shared", agentA.EffectiveSessionScope())
	assert.Equal(t, 1, agentA.EffectiveMaxConcurrentTurns())
	assert.Equal(t, SharedScopeKey, agentA.ScopeKeyFor("chat-1"))

	cfgB := cfgA
	cfgB.DesktopManifest = manifest2
	svcB := New(cfgB)
	t.Cleanup(func() { _ = svcB.Stop(context.Background()) })
	agentB := NewAcpAgent(svcB)
	assert.Equal(t, "acp_desktop:"+normalizeDesktopStatePath(manifest2), agentB.StateKey())
	assert.NotEqual(t, agentA.StateKey(), agentB.StateKey(), "不同 Desktop 桥接文件应是独立 Host 状态键")

	// Desktop 连接通过注入传输完成共享单会话握手与落盘。
	var counter atomic.Int32
	mutate := func(c *config.AgentConfig) {
		c.Connection = "dsh_desktop"
		c.SessionScope = "per_chat"
		c.DesktopManifest = manifest3Path(t)
	}
	desktopAgent, _, getServers := newAcpAgentWithTransportFactory(t, mutate, standardAcpAgentReply(&counter))
	require.NoError(t, desktopAgent.Load())
	sid, err := desktopAgent.Connect(context.Background(), "")
	require.NoError(t, err)
	assert.Equal(t, "sid-1", sid)
	assert.Equal(t, sid, desktopAgent.OpenSessionID(SharedScopeKey))
	assert.Equal(t, SharedScopeKey, desktopAgent.OpenSessionItems()[0][0])
	// 共享模式持久化到顶层 backend_state.session_id（而非 sessions[chat]）。
	assert.Equal(t, sid, stringValueOrEmpty(desktopAgent.backendState["session_id"]))
	if sessions, ok := desktopAgent.backendState["sessions"].(map[string]any); ok {
		_, hasChatKey := sessions["chat-1"]
		assert.False(t, hasChatKey)
	}
	bound := desktopAgent.tracker.BoundSessionID(SharedScopeKey)
	require.NotNil(t, bound)
	assert.Equal(t, sid, *bound)
	stateMap, exists, err := readJSONMapIfExists(desktopAgent.StatePath())
	require.NoError(t, err)
	require.True(t, exists)
	backends := stateMap["backends"].(map[string]any)
	stateKey := desktopAgent.StateKey()
	current, ok := backends[stateKey].(map[string]any)
	require.True(t, ok, "Desktop 状态应写入独立 acp_desktop:* 键")
	bs := current["backend_state"].(map[string]any)
	assert.Equal(t, sid, stringValueOrEmpty(bs["session_id"]))
	_ = getServers
}

func manifest3Path(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "desktop-c.json")
}
