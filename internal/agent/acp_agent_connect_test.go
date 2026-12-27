package agent

// 本文件对应 MaiBot v1.5.0 src/agent/acp_agent.py 连接池/connect/reset/close 增量的回归测试：
//   - ensure_transport（MCP 挂载 + initialize + 能力保存）/ recycle_transport；
//   - connect：session/new、session/resume、session/resume(-32601)→session/load、不支持恢复报错、
//     cwd 变更报错、空载体驱逐、session/close 驱逐、无 close 能力整连接回收、活跃会话容量延期；
//   - reset_scope（per_chat 共享/单聊）、close 与幂等。

import (
	"context"
	"errors"
	"fmt"
	"io"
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

func standardAcpAgentReply(counter *atomic.Int32) func(req *RPCRequest) scriptedReply {
	return func(req *RPCRequest) scriptedReply {
		switch req.Method {
		case MethodInitialize:
			return scriptedReply{result: map[string]any{
				"protocolVersion": 1,
				"agentCapabilities": map[string]any{
					"mcpCapabilities":     map[string]any{"http": true},
					"sessionCapabilities": map[string]any{"resume": map[string]any{}, "close": map[string]any{}},
					"promptCapabilities":  map[string]any{"image": true},
				},
			}}
		case MethodSessionNew:
			n := counter.Add(1)
			return scriptedReply{result: map[string]any{
				"sessionId": fmt.Sprintf("sid-%d", n),
				"configOptions": []any{
					map[string]any{"id": "thinking", "type": "boolean", "category": "thinking", "currentValue": false},
				},
				"modes": map[string]any{
					"currentModeId":  "act",
					"availableModes": []any{map[string]any{"id": "act", "name": "Act"}, map[string]any{"id": "plan", "name": "Plan"}},
				},
			}}
		case MethodSessionResume, "session/load":
			params := decodeParamsMap(req.Params)
			return scriptedReply{result: map[string]any{
				"sessionId": params["sessionId"],
			}}
		case "session/set_mode":
			return scriptedReply{result: map[string]any{"currentModeId": "act"}}
		case MethodSetConfigOption:
			params := decodeParamsMap(req.Params)
			return scriptedReply{result: map[string]any{"currentValue": params["value"]}}
		case "session/close":
			return scriptedReply{result: map[string]any{}}
		default:
			return scriptedReply{errCode: CodeMethodNotFound, errMessage: "未实现"}
		}
	}
}

func newAcpAgentWithTransportFactory(
	t *testing.T,
	mutate func(*config.AgentConfig),
	reply func(*RPCRequest) scriptedReply,
) (*AcpAgent, *Service, func() []*scriptedACPServer) {
	t.Helper()
	cfg := config.DefaultAgentConfig()
	cfg.Enabled = true
	cfg.ACPCwd = t.TempDir()
	cfg.ACPTimeout = 2
	if mutate != nil {
		mutate(&cfg)
	}
	svc := New(cfg)
	agent := NewAcpAgent(svc)
	var mu sync.Mutex
	servers := []*scriptedACPServer{}
	agent.SetTransportFactory(func(ctx context.Context, cfg config.AgentConfig, cwd string, mcpPort *int) (Transport, error) {
		clientRead, serverWrite := io.Pipe()
		serverRead, clientWrite := io.Pipe()
		server := &scriptedACPServer{t: t, reply: reply}
		go server.serve(serverRead, serverWrite)
		mu.Lock()
		servers = append(servers, server)
		mu.Unlock()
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
	agent.SetMountFactory(func() (map[string]any, error) {
		return map[string]any{
			"type": "http", "name": "tools", "url": "http://127.0.0.1:1234/mcp",
			"headers": []any{map[string]any{"name": "Authorization", "value": "Bearer tok"}},
		}, nil
	}, nil)
	t.Cleanup(func() {
		_ = agent.Close()
		_ = svc.Stop(context.Background())
	})
	return agent, svc, func() []*scriptedACPServer {
		mu.Lock()
		defer mu.Unlock()
		out := make([]*scriptedACPServer, len(servers))
		copy(out, servers)
		return out
	}
}

func requestWithParams(requests []receivedRequest, method, key, value string) bool {
	for _, req := range requests {
		if req.Method != method {
			continue
		}
		params := decodeParamsMap(req.Params)
		if stringValueOrEmpty(params[key]) == value {
			return true
		}
	}
	return false
}

func countRequests(requests []receivedRequest, method string) int {
	count := 0
	for _, req := range requests {
		if req.Method == method {
			count++
		}
	}
	return count
}

func allRequests(servers []*scriptedACPServer) []receivedRequest {
	var all []receivedRequest
	for _, server := range servers {
		server.mu.Lock()
		all = append(all, server.requests...)
		server.mu.Unlock()
	}
	return all
}

func TestAcpAgentConnectResumeEvictResetClose(t *testing.T) {
	var counter atomic.Int32
	agent, _, getServers := newAcpAgentWithTransportFactory(t, func(c *config.AgentConfig) {
		c.MaxChatSessions = 2
		c.MaxConcurrentTurns = 2
	}, standardAcpAgentReply(&counter))
	require.NoError(t, agent.Load())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// ---- ① 首次 Connect：握手、MCP 挂载、会话绑定、控制状态与落盘 ----
	sid1, err := agent.Connect(ctx, "chat-1")
	require.NoError(t, err)
	assert.Equal(t, "sid-1", sid1)
	assert.Equal(t, sid1, agent.OpenSessionID("chat-1"))
	assert.Equal(t, sid1, agent.ExternalSessionID())
	assert.Equal(t, sid1, agent.ConnectedSessionIDForTest())
	bound := agent.tracker.BoundSessionID("chat-1")
	require.NotNil(t, bound)
	assert.Equal(t, sid1, *bound)
	assert.Equal(t, agent.config.ACPCwd, agent.RemoteCwd())
	entry := agent.SessionRecord("chat-1")
	assert.Equal(t, sid1, entry["session_id"])
	assert.Equal(t, "act", agent.tracker.GetSessionModes("chat-1")["current_mode_id"])
	opts := agent.tracker.GetSessionConfigOptions("chat-1")
	require.Len(t, opts, 1)
	assert.Equal(t, "thinking", opts[0]["id"])

	servers := getServers()
	require.Len(t, servers, 1)
	requests := allRequests(servers)
	initReqs := 0
	for _, req := range requests {
		if req.Method == MethodInitialize {
			initReqs++
			params := decodeParamsMap(req.Params)
			caps, _ := params["clientCapabilities"].(map[string]any)
			_, hasPlan := caps["plan"]
			assert.True(t, hasPlan)
		}
	}
	assert.Equal(t, 1, initReqs)
	newParams := servers[0].lastParams(t, MethodSessionNew)
	assert.Equal(t, agent.config.ACPCwd, newParams["cwd"])
	mcpServers, _ := newParams["mcpServers"].([]any)
	require.Len(t, mcpServers, 1)
	mount, _ := mcpServers[0].(map[string]any)
	assert.Equal(t, "http", mount["type"], "对端声明 http 能力时应直接复用 HTTP 挂载")

	// state.json 已提交。
	stateMap, exists, err := readJSONMapIfExists(agent.StatePath())
	require.NoError(t, err)
	require.True(t, exists)
	backends := stateMap["backends"].(map[string]any)
	current := backends["acp"].(map[string]any)
	bs := current["backend_state"].(map[string]any)
	assert.Equal(t, agent.config.ACPCwd, bs["cwd"])
	sessionsMap := bs["sessions"].(map[string]any)
	sessionEntry := sessionsMap["chat-1"].(map[string]any)
	assert.Equal(t, sid1, sessionEntry["session_id"])

	// 重复 Connect 复用已打开会话，不再次发 session/new。
	sid1Again, err := agent.Connect(ctx, "chat-1")
	require.NoError(t, err)
	assert.Equal(t, sid1, sid1Again)
	assert.Equal(t, 1, countRequests(allRequests(getServers()), MethodSessionNew))

	// ---- ② 第二个会话 ----
	sid2, err := agent.Connect(ctx, "chat-2")
	require.NoError(t, err)
	assert.Equal(t, "sid-2", sid2)
	items := agent.OpenSessionItems()
	require.Len(t, items, 2)
	assert.Equal(t, [2]string{"chat-1", sid1}, items[0])
	assert.Equal(t, [2]string{"chat-2", sid2}, items[1])

	// ---- ③ max_chat_sessions=2 驱逐最旧空闲会话 chat-1（发 session/close）----
	sid3, err := agent.Connect(ctx, "chat-3")
	require.NoError(t, err)
	assert.Equal(t, "sid-3", sid3)
	all := allRequests(getServers())
	assert.True(t, requestWithParams(all, "session/close", "sessionId", sid1), "应关闭最旧空闲会话 sid-1")
	assert.Equal(t, "", agent.OpenSessionID("chat-1"))
	assert.Nil(t, agent.tracker.BoundSessionID("chat-1"))
	// resumable=true ⇒ 持久化 entry 保留 session_id 以便恢复。
	assert.Equal(t, sid1, agent.SessionRecord("chat-1")["session_id"])
	items = agent.OpenSessionItems()
	require.Len(t, items, 2)
	assert.Equal(t, [2]string{"chat-2", sid2}, items[0])
	assert.Equal(t, [2]string{"chat-3", sid3}, items[1])

	// ---- ④ 恢复 chat-1：驱逐 chat-2 后调用 session/resume ----
	resumed, err := agent.Connect(ctx, "chat-1")
	require.NoError(t, err)
	assert.Equal(t, sid1, resumed)
	all = allRequests(getServers())
	assert.True(t, requestWithParams(all, "session/close", "sessionId", sid2))
	assert.True(t, requestWithParams(all, MethodSessionResume, "sessionId", sid1))
	assert.Equal(t, sid1, agent.OpenSessionID("chat-1"))
	assert.Equal(t, sid1, *agent.tracker.BoundSessionID("chat-1"))

	// ---- ⑤ ResetScope chat-1 ----
	resetResult, err := agent.ResetScope("chat-1")
	require.NoError(t, err)
	assert.Equal(t, true, resetResult["reset"])
	assert.Equal(t, "chat-1", resetResult["scope_key"])
	assert.Equal(t, "chat-1", resetResult["chat_id"])
	assert.Equal(t, sid1, resetResult["previous_session_id"])
	assert.Equal(t, "", agent.OpenSessionID("chat-1"))
	assert.Nil(t, agent.SessionByScope("chat-1"))
	assert.True(t, agent.IsSessionAbandoned(sid1))
	_, existsInSessions := agent.backendState["sessions"].(map[string]any)["chat-1"]
	assert.False(t, existsInSessions, "reset 应移除持久化 sessions[scope]")
	assert.True(t, requestWithParams(allRequests(getServers()), "session/close", "sessionId", sid1))
	// reset 后重新连接开启全新会话。
	sid4, err := agent.Connect(ctx, "chat-1")
	require.NoError(t, err)
	assert.Equal(t, "sid-4", sid4)
	assert.NotEqual(t, sid1, sid4)
	assert.Equal(t, sid4, agent.OpenSessionID("chat-1"))

	// ---- ⑥ Close：关闭远端会话、断开连接、清空运行态、保存并幂等 ----
	openBefore := agent.OpenSessionItems()
	openSids := []string{}
	for _, item := range openBefore {
		openSids = append(openSids, item[1])
	}
	require.NotEmpty(t, openSids)
	require.NoError(t, agent.Close())
	assert.Nil(t, agent.Connection())
	assert.Empty(t, agent.OpenSessionItems())
	assert.Equal(t, "", agent.ConnectedSessionIDForTest())
	all = allRequests(getServers())
	for _, sid := range openSids {
		assert.True(t, requestWithParams(all, "session/close", "sessionId", sid), "Close 应关闭远端会话 %s", sid)
	}
	// 幂等第二次 Close。
	require.NoError(t, agent.Close())
}

func TestAcpAgentConnectLoadFallbackAndErrors(t *testing.T) {
	// ---- ① resume 返回 -32601 且声明 loadSession ⇒ 回退 session/load ----
	var loadCounter atomic.Int32
	loadReply := func(req *RPCRequest) scriptedReply {
		switch req.Method {
		case MethodInitialize:
			return scriptedReply{result: map[string]any{
				"protocolVersion": 1,
				"agentCapabilities": map[string]any{
					"mcpCapabilities":     map[string]any{"http": true},
					"sessionCapabilities": map[string]any{"resume": map[string]any{}, "close": map[string]any{}},
					"loadSession":         true,
				},
			}}
		case MethodSessionResume:
			return scriptedReply{errCode: CodeMethodNotFound, errMessage: "session/resume 未实现"}
		case "session/load":
			loadCounter.Add(1)
			params := decodeParamsMap(req.Params)
			return scriptedReply{result: map[string]any{"sessionId": params["sessionId"]}}
		default:
			return standardAcpAgentReply(new(atomic.Int32))(req)
		}
	}
	agent, _, getServers := newAcpAgentWithTransportFactory(t, nil, loadReply)
	root := agent.history.Root()
	cwd := agent.config.ACPCwd
	// 预置持久化状态：已保存 sid-old 与 cwd。
	seed := map[string]any{
		"inbox": []any{},
		"backends": map[string]any{
			"acp": map[string]any{
				"pending_turns": map[string]any{},
				"backend_state": map[string]any{
					"cwd": cwd,
					"sessions": map[string]any{
						"chat-old": map[string]any{"session_id": "sid-old"},
					},
				},
			},
		},
	}
	require.NoError(t, writeJSONMap(filepath.Join(root, "state.json"), seed))
	require.NoError(t, agent.Load())
	sid, err := agent.Connect(context.Background(), "chat-old")
	require.NoError(t, err)
	assert.Equal(t, "sid-old", sid)
	assert.GreaterOrEqual(t, loadCounter.Load(), int32(1), "应回退调用 session/load")
	all := allRequests(getServers())
	assert.Equal(t, 1, countRequests(all, MethodSessionResume))
	assert.Equal(t, 1, countRequests(all, "session/load"))
	assert.True(t, requestWithParams(all, "session/load", "sessionId", "sid-old"))
	assert.Equal(t, "sid-old", agent.OpenSessionID("chat-old"))
	assert.Equal(t, "", agent.SessionByScope("chat-old").ReplayingSessionID, "load 结束后 replaying 标记需清理")

	// ---- ② 直接使用 loadSession（无 resume 能力）----
	loadOnlyReply := func(req *RPCRequest) scriptedReply {
		if req.Method == MethodInitialize {
			return scriptedReply{result: map[string]any{
				"protocolVersion": 1,
				"agentCapabilities": map[string]any{
					"mcpCapabilities": map[string]any{"http": true},
					"loadSession":     true,
				},
			}}
		}
		if req.Method == "session/load" {
			params := decodeParamsMap(req.Params)
			return scriptedReply{result: map[string]any{"sessionId": params["sessionId"]}}
		}
		return standardAcpAgentReply(new(atomic.Int32))(req)
	}
	loadOnlyAgent, _, getLoadOnlyServers := newAcpAgentWithTransportFactory(t, nil, loadOnlyReply)
	seed2 := map[string]any{
		"inbox": []any{},
		"backends": map[string]any{
			"acp": map[string]any{
				"pending_turns": map[string]any{},
				"backend_state": map[string]any{
					"cwd": loadOnlyAgent.config.ACPCwd,
					"sessions": map[string]any{
						"chat-load": map[string]any{"session_id": "sid-load"},
					},
				},
			},
		},
	}
	require.NoError(t, writeJSONMap(loadOnlyAgent.StatePath(), seed2))
	require.NoError(t, loadOnlyAgent.Load())
	sidLoad, err := loadOnlyAgent.Connect(context.Background(), "chat-load")
	require.NoError(t, err)
	assert.Equal(t, "sid-load", sidLoad)
	assert.Equal(t, 1, countRequests(allRequests(getLoadOnlyServers()), "session/load"))
	assert.Equal(t, 0, countRequests(allRequests(getLoadOnlyServers()), MethodSessionResume))

	// ---- ③ 未声明恢复能力 but 有 saved sid ⇒ 报错 ----
	noResumeReply := func(req *RPCRequest) scriptedReply {
		if req.Method == MethodInitialize {
			return scriptedReply{result: map[string]any{
				"protocolVersion": 1,
				"agentCapabilities": map[string]any{
					"mcpCapabilities": map[string]any{"http": true},
				},
			}}
		}
		return standardAcpAgentReply(new(atomic.Int32))(req)
	}
	noResume, _, _ := newAcpAgentWithTransportFactory(t, nil, noResumeReply)
	seed3 := map[string]any{
		"inbox": []any{},
		"backends": map[string]any{
			"acp": map[string]any{
				"pending_turns": map[string]any{},
				"backend_state": map[string]any{
					"cwd": noResume.config.ACPCwd,
					"sessions": map[string]any{
						"chat-x": map[string]any{"session_id": "sid-x"},
					},
				},
			},
		},
	}
	require.NoError(t, writeJSONMap(noResume.StatePath(), seed3))
	require.NoError(t, noResume.Load())
	_, err = noResume.Connect(context.Background(), "chat-x")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "未声明 session/resume 或 session/load 能力")

	// ---- ④ cwd 变更 ⇒ 报错 ----
	cwdAgent, _, cwdServers := newAcpAgentWithTransportFactory(t, nil, standardAcpAgentReply(new(atomic.Int32)))
	seed4 := map[string]any{
		"inbox": []any{},
		"backends": map[string]any{
			"acp": map[string]any{
				"pending_turns": map[string]any{},
				"backend_state": map[string]any{
					"cwd":      filepath.Join(cwdAgent.config.ACPCwd, "other"),
					"sessions": map[string]any{},
				},
			},
		},
	}
	require.NoError(t, writeJSONMap(cwdAgent.StatePath(), seed4))
	require.NoError(t, cwdAgent.Load())
	_, err = cwdAgent.Connect(context.Background(), "chat-1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "主机工作目录已改变")
	assert.Empty(t, cwdServers(), "cwd 校验失败不应创建传输")
}

func TestAcpAgentConnectEvictionRecycleAndCapacity(t *testing.T) {
	// ---- ① 未声明 session/close：无活跃兄弟时回收整条连接后重建 ----
	noCloseReply := func(req *RPCRequest) scriptedReply {
		if req.Method == MethodInitialize {
			return scriptedReply{result: map[string]any{
				"protocolVersion": 1,
				"agentCapabilities": map[string]any{
					"mcpCapabilities": map[string]any{"http": true},
				},
			}}
		}
		return standardAcpAgentReply(new(atomic.Int32))(req)
	}
	var counter atomic.Int32
	recreateReply := func(req *RPCRequest) scriptedReply {
		if req.Method == MethodInitialize {
			return scriptedReply{result: map[string]any{
				"protocolVersion": 1,
				"agentCapabilities": map[string]any{
					"mcpCapabilities": map[string]any{"http": true},
				},
			}}
		}
		_ = noCloseReply
		return standardAcpAgentReply(&counter)(req)
	}
	agent, _, getServers := newAcpAgentWithTransportFactory(t, func(c *config.AgentConfig) {
		c.MaxChatSessions = 1
	}, recreateReply)
	require.NoError(t, agent.Load())
	sid1, err := agent.Connect(context.Background(), "chat-1")
	require.NoError(t, err)
	assert.Equal(t, "sid-1", sid1)
	// 第二个会话：无 close 能力且无活跃兄弟 ⇒ 解除空闲绑定 + 回收连接 + 重建传输。
	sid2, err := agent.Connect(context.Background(), "chat-2")
	require.NoError(t, err)
	assert.Equal(t, "sid-2", sid2)
	servers := getServers()
	assert.GreaterOrEqual(t, len(servers), 2, "回收后应创建新的传输")
	all := allRequests(servers)
	assert.Equal(t, 0, countRequests(all, "session/close"), "未声明 close 能力不应发送 session/close")
	assert.GreaterOrEqual(t, countRequests(all, MethodInitialize), 2)
	assert.Equal(t, "", agent.OpenSessionID("chat-1"))
	if evicted := agent.SessionByScope("chat-1"); evicted != nil {
		assert.Equal(t, "", evicted.SessionID, "驱逐后会话对象可保留但绑定已清空")
	}
	assert.Equal(t, sid2, agent.OpenSessionID("chat-2"))
	// resumable=false ⇒ 旧作用域持久化记录被移除。
	_, exists := agent.backendState["sessions"].(map[string]any)["chat-1"]
	assert.False(t, exists)

	// ---- ② 活跃会话占满唯一名额 ⇒ AgentCapacityDeferredError ----
	capAgent, _, _ := newAcpAgentWithTransportFactory(t, func(c *config.AgentConfig) {
		c.MaxChatSessions = 1
	}, standardAcpAgentReply(new(atomic.Int32)))
	require.NoError(t, capAgent.Load())
	sidCap, err := capAgent.Connect(context.Background(), "chat-a")
	require.NoError(t, err)
	sessionA := capAgent.SessionByScope("chat-a")
	require.NotNil(t, sessionA)
	sessionA.Lock()
	sessionA.Active = true
	sessionA.Unlock()
	_, err = capAgent.Connect(context.Background(), "chat-b")
	require.Error(t, err)
	var deferred *AgentCapacityDeferredError
	require.True(t, errors.As(err, &deferred), "err=%v", err)
	assert.Contains(t, err.Error(), "max_chat_sessions")
	assert.Equal(t, sidCap, capAgent.OpenSessionID("chat-a"), "容量延期不应破坏已有会话")
	assert.Equal(t, "", capAgent.OpenSessionID("chat-b"))

	// ---- ③ 关闭连接后下次 Connect 自动回收旧连接并新建 ----
	var c3 atomic.Int32
	reconnectAgent, _, getReconnectServers := newAcpAgentWithTransportFactory(t, func(c *config.AgentConfig) {
		c.MaxChatSessions = 2
	}, standardAcpAgentReply(&c3))
	require.NoError(t, reconnectAgent.Load())
	sidR1, err := reconnectAgent.Connect(context.Background(), "chat-r1")
	require.NoError(t, err)
	assert.Equal(t, "sid-1", sidR1)
	_ = reconnectAgent.Connection().Close() // 模拟对端断线
	state := reconnectAgent.connectedSID
	_ = state
	require.Error(t, reconnectAgent.Connection().Failure())
	sidR2, err := reconnectAgent.Connect(context.Background(), "chat-r2")
	require.NoError(t, err)
	assert.Equal(t, "sid-2", sidR2)
	reconnectServers := getReconnectServers()
	assert.GreaterOrEqual(t, len(reconnectServers), 2)
	assert.Equal(t, "", reconnectAgent.OpenSessionID("chat-r1"), "旧连接上的会话绑定应被清空")
	assert.Equal(t, sidR2, reconnectAgent.OpenSessionID("chat-r2"))
	all = allRequests(reconnectServers)
	if !strings.Contains(fmt.Sprint(countRequests(all, MethodInitialize)), "2") {
		t.Fatalf("重连应重新 initialize: %v", countRequests(all, MethodInitialize))
	}

	// ---- ④ 共享单会话 reset 清除顶层 session_id/policy ----
	shared, _, _ := newAcpAgentWithTransportFactory(t, func(c *config.AgentConfig) {
		c.SessionScope = "shared"
	}, standardAcpAgentReply(new(atomic.Int32)))
	require.NoError(t, shared.Load())
	sharedSid, err := shared.Connect(context.Background(), "")
	require.NoError(t, err)
	assert.Equal(t, "sid-1", sharedSid)
	assert.Equal(t, SharedScopeKey, shared.OpenSessionItems()[0][0])
	shared.mu.Lock()
	shared.backendState["policy"] = "policy-hash"
	shared.mu.Unlock()
	reset, err := shared.ResetScope(SharedScopeKey)
	require.NoError(t, err)
	assert.Equal(t, sharedSid, reset["previous_session_id"])
	assert.Equal(t, "", reset["chat_id"])
	_, hasSID := shared.backendState["session_id"]
	_, hasPolicy := shared.backendState["policy"]
	assert.False(t, hasSID)
	assert.False(t, hasPolicy)
	assert.True(t, shared.IsSessionAbandoned(sharedSid))
}
