package agent

// 本文件覆盖 MaiBot v1.5.0 src/agent/planner.py 完整生成流程：
//   - 自动建连（initialize client_name=maibot-planner）、HTTP MCP 挂载与工具决策；
//   - identity 归属校验、持久会话创建/恢复（session/resume → load 回退、回放忽略）；
//   - 增量上下文、策略变化提示、pending 恢复提示、空增量继续提示；
//   - 成功/失败/取消/超时看门狗下的 pending 与 seen 提交语义；
//   - 决策提交刷新活动事件、未交付决策不返回、取消未确认关闭传输不发送 session/close。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/llm"
)

// ---- 支持服务端主动通知与会话阻塞的 scripted ACP server ----

type plannerTestReply struct {
	result     any
	errCode    int
	errMessage string
}

type plannerTestServer struct {
	t             *testing.T
	mu            sync.Mutex
	requests      []receivedRequest
	notifications []receivedRequest
	writer        *FrameWriter
	reply         func(req *RPCRequest, send func(string, any) error) plannerTestReply
	onNotify      func(req *RPCRequest)
	closed        chan struct{}
	closeOnce     sync.Once
}

func startPlannerTestServer(
	t *testing.T,
	reply func(req *RPCRequest, send func(string, any) error) plannerTestReply,
) (*plannerTestServer, func(context.Context, config.AgentConfig, string, *int) (Transport, error)) {
	t.Helper()
	clientRead, serverWrite := io.Pipe()
	serverRead, clientWrite := io.Pipe()
	server := &plannerTestServer{
		t:      t,
		reply:  reply,
		closed: make(chan struct{}),
	}
	go server.serve(serverRead, serverWrite)
	factory := func(_ context.Context, _ config.AgentConfig, _ string, _ *int) (Transport, error) {
		return NewPipeTransport(struct {
			io.Reader
			io.Writer
			io.Closer
		}{Reader: clientRead, Writer: clientWrite, Closer: CloserFunc(func() error {
			_ = clientRead.Close()
			_ = clientWrite.Close()
			return nil
		})}), nil
	}
	return server, factory
}

func (s *plannerTestServer) serve(r io.Reader, w io.Writer) {
	defer s.closeOnce.Do(func() { close(s.closed) })
	reader := NewFrameReader(r)
	writer := NewFrameWriter(w)
	s.mu.Lock()
	s.writer = writer
	s.mu.Unlock()
	for {
		data, err := reader.ReadMessage()
		if err != nil {
			return
		}
		req, resp, err := ParseRPCMessage(data)
		if err != nil || resp != nil || req == nil {
			continue
		}
		s.mu.Lock()
		cb := s.onNotify
		if req.IsNotification() {
			s.notifications = append(s.notifications, receivedRequest{Method: req.Method, Params: req.Params})
		} else {
			s.requests = append(s.requests, receivedRequest{Method: req.Method, Params: req.Params})
		}
		s.mu.Unlock()
		if req.IsNotification() {
			if cb != nil {
				cb(req)
			}
			continue
		}
		go func(req *RPCRequest) {
			var reply plannerTestReply
			if s.reply != nil {
				reply = s.reply(req, s.send)
			}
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
				return
			}
			msg, err := NewRPCResponse(req.ID, reply.result)
			if err != nil {
				return
			}
			_ = writer.WriteMessage(msg)
		}(req)
	}
}

func (s *plannerTestServer) send(method string, params any) error {
	notif, err := NewRPCNotification(method, params)
	if err != nil {
		return err
	}
	s.mu.Lock()
	writer := s.writer
	s.notifications = append(s.notifications, receivedRequest{
		Method: method, Params: notif.Params,
	})
	s.mu.Unlock()
	if writer == nil {
		return errors.New("server writer 尚未就绪")
	}
	return writer.WriteMessage(notif)
}

func (s *plannerTestServer) methods() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.requests))
	for _, req := range s.requests {
		out = append(out, req.Method)
	}
	return out
}

func (s *plannerTestServer) requestsFor(method string) []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]map[string]any, 0)
	for _, req := range s.requests {
		if req.Method == method {
			out = append(out, decodeParamsMap(req.Params))
		}
	}
	return out
}

func (s *plannerTestServer) notificationMethods() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.notifications))
	for _, req := range s.notifications {
		out = append(out, req.Method)
	}
	return out
}

func (s *plannerTestServer) setOnNotify(cb func(req *RPCRequest)) {
	s.mu.Lock()
	s.onNotify = cb
	s.mu.Unlock()
}

func plannerTestBaseReply(
	req *RPCRequest,
	send func(string, any) error,
	sessionID string,
	capabilities map[string]any,
	onPrompt func(req *RPCRequest, params map[string]any, send func(string, any) error) plannerTestReply,
) plannerTestReply {
	switch req.Method {
	case MethodInitialize:
		return plannerTestReply{result: map[string]any{
			"protocolVersion":   1,
			"agentCapabilities": capabilities,
		}}
	case MethodSessionNew:
		return plannerTestReply{result: map[string]any{
			"sessionId": sessionID,
			"configOptions": []any{
				map[string]any{"id": "model", "category": "model", "currentValue": ""},
			},
		}}
	case MethodSessionResume:
		params := decodeParamsMap(req.Params)
		return plannerTestReply{result: map[string]any{
			"sessionId": params["sessionId"],
			"configOptions": []any{
				map[string]any{"id": "model", "category": "model", "currentValue": ""},
			},
		}}
	case "session/load":
		params := decodeParamsMap(req.Params)
		return plannerTestReply{result: map[string]any{
			"sessionId": params["sessionId"],
			"configOptions": []any{
				map[string]any{"id": "model", "category": "model", "currentValue": ""},
			},
		}}
	case MethodSetConfigOption:
		params := decodeParamsMap(req.Params)
		return plannerTestReply{result: map[string]any{"currentValue": params["value"]}}
	case MethodSessionPrompt:
		if onPrompt != nil {
			return onPrompt(req, decodeParamsMap(req.Params), send)
		}
		return plannerTestReply{result: map[string]any{"stopReason": "end_turn"}}
	case "session/close":
		return plannerTestReply{result: map[string]any{}}
	default:
		return plannerTestReply{errCode: CodeMethodNotFound, errMessage: "未实现"}
	}
}

func standardPlannerCapabilities() map[string]any {
	return map[string]any{
		"mcpCapabilities":     map[string]any{"http": true},
		"sessionCapabilities": map[string]any{"resume": map[string]any{}, "close": map[string]any{}},
		"promptCapabilities":  map[string]any{"image": true},
	}
}

// ---- MCP HTTP 客户端辅助 ----

func plannerMountFromSessionParams(t *testing.T, params map[string]any) map[string]any {
	t.Helper()
	servers, ok := params["mcpServers"].([]any)
	require.True(t, ok, "session 参数缺少 mcpServers")
	require.NotEmpty(t, servers)
	mount, ok := servers[0].(map[string]any)
	require.True(t, ok)
	return mount
}

func plannerMCPPost(t *testing.T, mount map[string]any, method string, params map[string]any) map[string]any {
	t.Helper()
	url := stringValueOrEmpty(mount["url"])
	require.NotEmpty(t, url)
	auth := ""
	if headers, ok := mount["headers"].([]any); ok {
		for _, item := range headers {
			header, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if stringValueOrEmpty(header["name"]) == "Authorization" {
				auth = stringValueOrEmpty(header["value"])
			}
		}
	}
	payload := map[string]any{"jsonrpc": "2.0", "id": 1, "method": method}
	if params != nil {
		payload["params"] = params
	}
	body, err := json.Marshal(payload)
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var out map[string]any
	dec := json.NewDecoder(resp.Body)
	dec.UseNumber()
	require.NoError(t, dec.Decode(&out))
	return out
}

func plannerPromptTexts(params map[string]any) []string {
	raw, _ := params["prompt"].([]any)
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		part, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if stringValueOrEmpty(part["type"]) == "text" {
			out = append(out, stringValueOrEmpty(part["text"]))
		}
	}
	return out
}

func plannerTestConfig(t *testing.T) config.AgentConfig {
	t.Helper()
	cfg := config.DefaultAgentConfig()
	cfg.Enabled = true
	cfg.Connection = AgentConnectionDSH
	cfg.ACPCommand = "fake-dsh"
	cfg.ACPCwd = t.TempDir()
	cfg.ACPTimeout = 1
	cfg.ACPTurnTimeout = 10
	cfg.ACPIdleTimeout = 0
	cfg.ACPModel = "model-a"
	cfg.ACPEnv = map[string]string{"B": "two", "A": "one"}
	return cfg
}

func plannerTestTools() []llm.ToolOption {
	return []llm.ToolOption{{
		Name:        "chat_reply",
		Description: "发送聊天回复",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"text": map[string]any{"type": "string"},
			},
			"required": []any{"text"},
		},
	}}
}

func loadPlannerStateForTest(t *testing.T, root, sessionID string) *PlannerState {
	t.Helper()
	state := NewPlannerStateAt(root, sessionID)
	require.NoError(t, state.Load())
	return state
}

func generatePlannerWithStateForTest(
	ctx context.Context,
	cfg config.AgentConfig,
	sessionID string,
	items []PlannerItem,
	tools []llm.ToolOption,
	historyIDs []string,
	state *PlannerState,
	factory func(context.Context, config.AgentConfig, string, *int) (Transport, error),
) (*llm.ChatResponse, error) {
	state.Lock()
	defer state.Unlock()
	return generatePlannerResponseWithState(ctx, cfg, sessionID, items, tools, historyIDs, state, factory)
}

// ---- 测试 ----

func TestGeneratePlannerResponseFullFlowAndPersistence(t *testing.T) {
	cfg := plannerTestConfig(t)
	sessionID := "chat-planner-full"
	stateRoot := t.TempDir()
	tools := plannerTestTools()
	policy := loadPlannerPrompt("agent_planner", plannerPolicyPrompt)

	items := []PlannerItem{
		{ItemID: "sys-1", Role: llm.RoleSystem, Parts: []llm.Part{llm.TextPart("系统规则A")}},
		{ItemID: "hist-1", Role: llm.RoleUser, Parts: []llm.Part{llm.TextPart("历史问候")}},
		{ItemID: "tmp-1", Role: llm.RoleUser, Parts: []llm.Part{llm.TextPart("在吗")}},
	}
	historyIDs := []string{"hist-1"}

	var mcpPortSeen atomic.Int32
	var stage atomic.Int32
	servers := []*plannerTestServer{}
	var serversMu sync.Mutex
	factory := func(ctx context.Context, gotCfg config.AgentConfig, cwd string, mcpPort *int) (Transport, error) {
		if mcpPort != nil {
			mcpPortSeen.Store(int32(*mcpPort))
		}
		assert.Equal(t, cfg.ACPCommand, gotCfg.ACPCommand)
		stageID := stage.Add(1)
		var server *plannerTestServer
		server, transportFactory := startPlannerTestServer(t, func(req *RPCRequest, send func(string, any) error) plannerTestReply {
			return plannerTestBaseReply(req, send, "planner-sid-1", standardPlannerCapabilities(),
				func(req *RPCRequest, params map[string]any, send func(string, any) error) plannerTestReply {
					promptTexts := plannerPromptTexts(params)
					promptAll := strings.Join(promptTexts, "\n")
					switch stageID {
					case 1:
						require.Contains(t, promptAll, "在吗")
						require.Contains(t, promptAll, "历史问候")
						require.Contains(t, promptAll, "系统规则A")
						// 思考/正文/plan 通知，以及重复 plan 去重。
						require.NoError(t, send(MethodSessionUpdate, map[string]any{
							"sessionId": "planner-sid-1",
							"update": map[string]any{
								"sessionUpdate": "agent_thought_chunk",
								"content":       map[string]any{"type": "text", "text": "先想"},
							},
						}))
						require.NoError(t, send(MethodSessionUpdate, map[string]any{
							"sessionId": "planner-sid-1",
							"update": map[string]any{
								"sessionUpdate": "agent_message_chunk",
								"content":       map[string]any{"type": "text", "text": "你"},
							},
						}))
						require.NoError(t, send(MethodSessionUpdate, map[string]any{
							"sessionId": "planner-sid-1",
							"update": map[string]any{
								"sessionUpdate": "agent_message_chunk",
								"content":       map[string]any{"type": "text", "text": "好"},
							},
						}))
						plan := map[string]any{
							"sessionUpdate": "plan",
							"planId":        "p1",
							"entries":       []any{map[string]any{"content": "步骤", "status": "pending"}},
						}
						require.NoError(t, send(MethodSessionUpdate, map[string]any{
							"sessionId": "planner-sid-1", "update": plan,
						}))
						require.NoError(t, send(MethodSessionUpdate, map[string]any{
							"sessionId": "planner-sid-1", "update": plan,
						}))
						require.NoError(t, send(MethodSessionUpdate, map[string]any{
							"sessionId": "planner-sid-1",
							"update":    map[string]any{"sessionUpdate": "plan_removed", "planId": "p1"},
						}))
						// 通过 HTTP MCP 查询工具并提交一个决策。
						sessionNew := server.requestsFor(MethodSessionNew)
						require.NotEmpty(t, sessionNew)
						realMount := plannerMountFromSessionParams(t, sessionNew[0])
						listResp := plannerMCPPost(t, realMount, "tools/list", map[string]any{})
						result, ok := listResp["result"].(map[string]any)
						require.True(t, ok, "tools/list 缺少 result: %v", listResp)
						listed := toMapSlice(result["tools"])
						require.Len(t, listed, 1)
						assert.Equal(t, "chat_reply", stringValueOrEmpty(listed[0]["name"]))
						assert.Equal(t, "发送聊天回复", stringValueOrEmpty(listed[0]["description"]))
						// 未知工具/缺参数返回 isError，不登记决策。
						unknown := plannerMCPPost(t, realMount, "tools/call", map[string]any{
							"name": "no_such_tool", "arguments": map[string]any{},
						})
						unknownResult, _ := unknown["result"].(map[string]any)
						assert.Equal(t, true, unknownResult["isError"])
						invalid := plannerMCPPost(t, realMount, "tools/call", map[string]any{
							"name": "chat_reply", "arguments": map[string]any{},
						})
						invalidResult, _ := invalid["result"].(map[string]any)
						assert.Equal(t, true, invalidResult["isError"])
						// 合法决策：仅确认接收，不代表已执行。
						callResp := plannerMCPPost(t, realMount, "tools/call", map[string]any{
							"name": "chat_reply", "arguments": map[string]any{"text": "回应"},
						})
						callResult, ok := callResp["result"].(map[string]any)
						require.True(t, ok, "tools/call 缺少 result: %v", callResp)
						assert.Equal(t, false, callResult["isError"])
						content := toMapSlice(callResult["content"])
						require.Len(t, content, 1)
						text := stringValueOrEmpty(content[0]["text"])
						assert.Contains(t, text, "accepted, NOT executed")
						assert.Contains(t, text, "Request ")
						return plannerTestReply{result: map[string]any{"stopReason": "end_turn"}}
					case 2:
						// 第二次调用：上下文无增量、策略未变、pending=false ⇒ 仅继续提示。
						require.Equal(t, []string{loadPlannerPrompt("agent_planner_continue", plannerContinuePrompt)}, promptTexts)
						return plannerTestReply{result: map[string]any{"stopReason": "end_turn"}}
					default:
						require.Contains(t, promptAll, "后续消息")
						require.NoError(t, send(MethodSessionUpdate, map[string]any{
							"sessionId": "planner-sid-1",
							"update": map[string]any{
								"sessionUpdate": "agent_message_chunk",
								"content":       map[string]any{"type": "text", "text": "后续回复"},
							},
						}))
						return plannerTestReply{result: map[string]any{"stopReason": "end_turn"}}
					}
				})
		})
		serversMu.Lock()
		servers = append(servers, server)
		serversMu.Unlock()
		return transportFactory(ctx, gotCfg, cwd, mcpPort)
	}

	// ---- 第一次调用：新建会话、MCP 工具决策、成功提交 ----
	state1 := loadPlannerStateForTest(t, stateRoot, sessionID)
	response, err := generatePlannerWithStateForTest(
		context.Background(), cfg, sessionID, items, tools, historyIDs, state1, factory)
	require.NoError(t, err)
	require.NotNil(t, response)
	assert.Equal(t, "你好", response.Content)
	assert.Equal(t, "先想", response.Reasoning)
	assert.Equal(t, "acp:model-a", response.Model)
	require.Len(t, response.ToolCalls, 1)
	assert.Equal(t, "chat_reply", response.ToolCalls[0].Name)
	assert.NotEmpty(t, response.ToolCalls[0].ID)
	assert.Contains(t, string(response.ToolCalls[0].Arguments), "回应")
	assert.Greater(t, mcpPortSeen.Load(), int32(0), "MCP 服务应已绑定端口")

	serversMu.Lock()
	require.Len(t, servers, 1)
	server1 := servers[0]
	serversMu.Unlock()
	methods := server1.methods()
	assert.Contains(t, methods, MethodInitialize)
	assert.Contains(t, methods, MethodSessionNew)
	assert.Contains(t, methods, MethodSetConfigOption)
	assert.Contains(t, methods, MethodSessionPrompt)
	assert.Contains(t, methods, "session/close")
	assert.NotContains(t, methods, MethodSessionResume)

	initParams := server1.requestsFor(MethodInitialize)
	require.Len(t, initParams, 1)
	clientInfo, _ := initParams[0]["clientInfo"].(map[string]any)
	assert.Equal(t, "maibot-planner", stringValueOrEmpty(clientInfo["name"]))

	newParams := server1.requestsFor(MethodSessionNew)
	require.Len(t, newParams, 1)
	assert.Equal(t, cfg.ACPCwd, stringValueOrEmpty(newParams[0]["cwd"]))
	mount := plannerMountFromSessionParams(t, newParams[0])
	assert.Equal(t, "http", stringValueOrEmpty(mount["type"]))
	assert.True(t, strings.HasPrefix(stringValueOrEmpty(mount["url"]), "http://127.0.0.1:"))
	assert.Equal(t, int32(serverPortFromURL(t, stringValueOrEmpty(mount["url"]))), mcpPortSeen.Load())

	setModel := server1.requestsFor(MethodSetConfigOption)
	require.Len(t, setModel, 1)
	assert.Equal(t, "planner-sid-1", stringValueOrEmpty(setModel[0]["sessionId"]))
	assert.Equal(t, "model", stringValueOrEmpty(setModel[0]["configId"]))
	assert.Equal(t, "model-a", stringValueOrEmpty(setModel[0]["value"]))

	promptParams := server1.requestsFor(MethodSessionPrompt)
	require.Len(t, promptParams, 1)
	promptTexts := plannerPromptTexts(promptParams[0])
	require.Len(t, promptTexts, 4, "策略 + 3 条增量上下文")
	assert.Equal(t, policy, promptTexts[0])
	assert.Contains(t, promptTexts[1], "系统规则A")
	assert.Contains(t, promptTexts[2], "历史问候")
	assert.Contains(t, promptTexts[3], "在吗")
	// session/update 通知确实下发。
	assert.Contains(t, server1.notificationMethods(), MethodSessionUpdate)

	// 状态持久化校验。
	reloaded := NewPlannerStateAt(stateRoot, sessionID)
	require.NoError(t, reloaded.Load())
	assert.Equal(t, "planner-sid-1", reloaded.Data.SessionID)
	assert.Equal(t, hashString(policy), reloaded.Data.Policy)
	assert.False(t, reloaded.Data.Pending)
	require.NotEmpty(t, reloaded.Data.Identity)
	assert.Equal(t, cfg.ACPCommand, stringValueOrEmpty(reloaded.Data.Identity["command"]))
	args, _ := reloaded.Data.Identity["args"].([]any)
	require.Len(t, args, 2)
	assert.Equal(t, "--profile", args[0])
	assert.Equal(t, "acp", args[1])
	assert.Equal(t, hashString(pythonJSONDumpsStringMap(cfg.ACPEnv)), stringValueOrEmpty(reloaded.Data.Identity["env_hash"]))
	// 本轮系统/临时项按内容键持久化；历史项按稳定 ID 键去重。
	systemKey := ContentKeyForPlannerItem(items[0], false)
	assert.Equal(t, []string{systemKey}, reloaded.Data.System)
	histKey := ContentKeyForPlannerItem(items[1], true)
	tmpKey := ContentKeyForPlannerItem(items[2], false)
	assert.Equal(t, 1, reloaded.Data.Seen[histKey])
	assert.Equal(t, 1, reloaded.Data.Seen[tmpKey])
	assert.Equal(t, 1, reloaded.Data.Seen[systemKey])
	assert.Equal(t, map[string]int{systemKey: 1, tmpKey: 1}, reloaded.Data.Transient)
	// 本轮输出内容键计入 seen（避免历史回流重复追加）。
	outputTextKey := ContentKeyForPlannerItem(PlannerItem{
		Parts: []llm.Part{llm.TextPart("你好")},
	}, false)
	outputReasoningKey := ContentKeyForPlannerItem(PlannerItem{
		Parts: []llm.Part{{Kind: llm.PartReasoning, Text: "先想"}},
	}, false)
	outputCallKey := ContentKeyForPlannerItem(PlannerItem{
		Parts: []llm.Part{{
			Kind: llm.PartToolCall, ToolCallID: response.ToolCalls[0].ID,
			ToolName: response.ToolCalls[0].Name, Arguments: response.ToolCalls[0].Arguments,
		}},
	}, false)
	assert.Equal(t, 1, reloaded.Data.Seen[outputTextKey])
	assert.Equal(t, 1, reloaded.Data.Seen[outputReasoningKey])
	assert.Equal(t, 1, reloaded.Data.Seen[outputCallKey])

	// ---- 第二次调用：持久会话恢复、空增量继续提示 ----
	state2 := loadPlannerStateForTest(t, stateRoot, sessionID)
	response2, err := generatePlannerWithStateForTest(
		context.Background(), cfg, sessionID, items, tools, historyIDs, state2, factory)
	require.NoError(t, err)
	require.NotNil(t, response2)
	assert.Empty(t, response2.Content)
	assert.Empty(t, response2.ToolCalls)
	assert.Equal(t, "acp:model-a", response2.Model)

	serversMu.Lock()
	require.Len(t, servers, 2)
	server2 := servers[1]
	serversMu.Unlock()
	methods2 := server2.methods()
	assert.Contains(t, methods2, MethodSessionResume)
	assert.NotContains(t, methods2, MethodSessionNew)
	resumeParams := server2.requestsFor(MethodSessionResume)
	require.Len(t, resumeParams, 1)
	assert.Equal(t, "planner-sid-1", stringValueOrEmpty(resumeParams[0]["sessionId"]))
	assert.Equal(t, cfg.ACPCwd, stringValueOrEmpty(resumeParams[0]["cwd"]))
	prompt2 := server2.requestsFor(MethodSessionPrompt)
	require.Len(t, prompt2, 1)
	assert.Equal(t, []string{loadPlannerPrompt("agent_planner_continue", plannerContinuePrompt)}, plannerPromptTexts(prompt2[0]))

	// ---- 第三次调用：新增上下文、identity 改变前正常增量 ----
	items3 := append(append([]PlannerItem(nil), items...), PlannerItem{
		ItemID: "tmp-2", Role: llm.RoleUser, Parts: []llm.Part{llm.TextPart("后续消息")},
	})
	state3 := loadPlannerStateForTest(t, stateRoot, sessionID)
	response3, err := generatePlannerWithStateForTest(
		context.Background(), cfg, sessionID, items3, tools, historyIDs, state3, factory)
	require.NoError(t, err)
	require.NotNil(t, response3)
	assert.Equal(t, "后续回复", response3.Content)
	serversMu.Lock()
	require.Len(t, servers, 3)
	server3 := servers[2]
	serversMu.Unlock()
	prompt3 := server3.requestsFor(MethodSessionPrompt)
	require.Len(t, prompt3, 1)
	texts3 := plannerPromptTexts(prompt3[0])
	require.Len(t, texts3, 1, "策略已同步时仅发送新增上下文")
	// 策略已同步，已同步项不重复发送，只发送新消息。
	assert.Contains(t, texts3[0], "后续消息")
	assert.NotContains(t, texts3[0], "在吗")
	assert.NotContains(t, texts3[0], "历史问候")

	// ---- 第四次调用：连接归属改变直接报错且不建立传输 ----
	state4 := loadPlannerStateForTest(t, stateRoot, sessionID)
	cfgChanged := cfg
	cfgChanged.ACPCommand = "other-dsh"
	called := false
	_, err = generatePlannerWithStateForTest(
		context.Background(), cfgChanged, sessionID, items3, tools, historyIDs, state4,
		func(context.Context, config.AgentConfig, string, *int) (Transport, error) {
			called = true
			return nil, errors.New("不应建立传输")
		})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "连接归属已改变")
	assert.False(t, called, "identity 校验应在建立传输前完成")
	assert.Equal(t, "planner-sid-1", state4.Snapshot().SessionID)
}

func serverPortFromURL(t *testing.T, raw string) int {
	t.Helper()
	idx := strings.LastIndex(raw, ":")
	require.Greater(t, idx, 0)
	// http://127.0.0.1:<port>/mcp
	rest := raw[idx+1:]
	if slash := strings.Index(rest, "/"); slash >= 0 {
		rest = rest[:slash]
	}
	var port int
	_, err := fmt.Sscanf(rest, "%d", &port)
	require.NoError(t, err)
	return port
}

func TestGeneratePlannerResponseResumeFallbackLoadAndPendingPolicyNotice(t *testing.T) {
	cfg := plannerTestConfig(t)
	sessionID := "chat-planner-fallback"
	stateRoot := t.TempDir()
	tools := plannerTestTools()
	items := []PlannerItem{
		{ItemID: "tmp-1", Role: llm.RoleUser, Parts: []llm.Part{llm.TextPart("初始消息")}},
	}
	historyIDs := []string{}

	// 第一轮成功建立会话与 identity。
	firstServer, firstFactory := startPlannerTestServer(t, func(req *RPCRequest, send func(string, any) error) plannerTestReply {
		return plannerTestBaseReply(req, send, "planner-sid-x", standardPlannerCapabilities(),
			func(req *RPCRequest, params map[string]any, send func(string, any) error) plannerTestReply {
				require.NoError(t, send(MethodSessionUpdate, map[string]any{
					"sessionId": "planner-sid-x",
					"update": map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content":       map[string]any{"type": "text", "text": "第一轮"},
					},
				}))
				return plannerTestReply{result: map[string]any{"stopReason": "end_turn"}}
			})
	})
	defer func() { _ = firstServer.closed }()
	state1 := loadPlannerStateForTest(t, stateRoot, sessionID)
	resp1, err := generatePlannerWithStateForTest(
		context.Background(), cfg, sessionID, items, tools, historyIDs, state1, firstFactory)
	require.NoError(t, err)
	assert.Equal(t, "第一轮", resp1.Content)

	// 修改持久状态：策略变化 + pending 在途。
	persisted := NewPlannerStateAt(stateRoot, sessionID)
	require.NoError(t, persisted.Load())
	require.NoError(t, persisted.ApplyAndSave(func(data *PlannerStateData) {
		data.Policy = "old-policy"
		data.Pending = true
	}))

	// 第二轮：resume 能力但 session/resume 返回 -32601，回退 session/load；
	// load 期间回放通知必须忽略。
	items2 := append(append([]PlannerItem(nil), items...), PlannerItem{
		ItemID: "tmp-2", Role: llm.RoleUser, Parts: []llm.Part{llm.TextPart("新消息")},
	})
	loadCapabilities := map[string]any{
		"mcpCapabilities":     map[string]any{"http": true},
		"sessionCapabilities": map[string]any{"resume": map[string]any{}},
		"loadSession":         true,
		"promptCapabilities":  map[string]any{"image": true},
	}
	var replayCount atomic.Int32
	secondServer, secondFactory := startPlannerTestServer(t, func(req *RPCRequest, send func(string, any) error) plannerTestReply {
		switch req.Method {
		case "session/load":
			// replaying=true 时收到的通知不进入输出；即使带 isReplay 也忽略。
			require.NoError(t, send(MethodSessionUpdate, map[string]any{
				"sessionId": "planner-sid-x",
				"update": map[string]any{
					"sessionUpdate": "agent_message_chunk",
					"content":       map[string]any{"type": "text", "text": "旧回放"},
				},
			}))
			require.NoError(t, send(MethodSessionUpdate, map[string]any{
				"_meta":     map[string]any{"isReplay": true},
				"sessionId": "planner-sid-x",
				"update": map[string]any{
					"sessionUpdate": "agent_message_chunk",
					"content":       map[string]any{"type": "text", "text": "回放2"},
				},
			}))
			replayCount.Add(1)
			params := decodeParamsMap(req.Params)
			return plannerTestReply{result: map[string]any{
				"sessionId": params["sessionId"],
				"configOptions": []any{
					map[string]any{"id": "model", "category": "model", "currentValue": ""},
				},
			}}
		case MethodSessionResume:
			return plannerTestReply{errCode: CodeMethodNotFound, errMessage: "resume 未实现"}
		}
		return plannerTestBaseReply(req, send, "planner-sid-x", loadCapabilities,
			func(req *RPCRequest, params map[string]any, send func(string, any) error) plannerTestReply {
				require.NoError(t, send(MethodSessionUpdate, map[string]any{
					"sessionId": "planner-sid-x",
					"update": map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content":       map[string]any{"type": "text", "text": "新回复"},
					},
				}))
				return plannerTestReply{result: map[string]any{"stopReason": "end_turn"}}
			})
	})
	state2 := loadPlannerStateForTest(t, stateRoot, sessionID)
	resp2, err := generatePlannerWithStateForTest(
		context.Background(), cfg, sessionID, items2, tools, historyIDs, state2, secondFactory)
	require.NoError(t, err)
	require.NotNil(t, resp2)
	assert.Equal(t, "新回复", resp2.Content, "load 回放通知不应进入响应")
	assert.NotContains(t, resp2.Content, "旧回放")
	assert.Equal(t, int32(1), replayCount.Load())

	methods := secondServer.methods()
	assert.Contains(t, methods, MethodSessionResume)
	assert.Contains(t, methods, "session/load")
	assert.NotContains(t, methods, MethodSessionNew)
	assert.NotContains(t, methods, "session/close", "未声明 close 能力时不应发送 session/close")
	// 验证 resume 在 load 之前。
	resumeIdx, loadIdx := -1, -1
	for i, method := range methods {
		if method == MethodSessionResume {
			resumeIdx = i
		}
		if method == "session/load" {
			loadIdx = i
		}
	}
	assert.Greater(t, loadIdx, resumeIdx)
	loadParams := secondServer.requestsFor("session/load")
	require.Len(t, loadParams, 1)
	assert.Equal(t, "planner-sid-x", stringValueOrEmpty(loadParams[0]["sessionId"]))
	assert.Equal(t, cfg.ACPCwd, stringValueOrEmpty(loadParams[0]["cwd"]))

	// 提示顺序：[pending 恢复提示, 策略变化提示, 新消息]。
	prompt := secondServer.requestsFor(MethodSessionPrompt)
	require.Len(t, prompt, 1)
	texts := plannerPromptTexts(prompt[0])
	require.Len(t, texts, 3)
	assert.Equal(t, loadPlannerPrompt("agent_planner_resume", plannerResumePrompt), texts[0])
	assert.Equal(t, loadPlannerPrompt("agent_planner", plannerPolicyPrompt), texts[1])
	assert.Contains(t, texts[2], "新消息")
	assert.NotContains(t, texts[2], "初始消息")

	finalState := NewPlannerStateAt(stateRoot, sessionID)
	require.NoError(t, finalState.Load())
	assert.False(t, finalState.Data.Pending)
	assert.Equal(t, hashString(loadPlannerPrompt("agent_planner", plannerPolicyPrompt)), finalState.Data.Policy)
	// 新消息已计入 seen 且确认提交。
	newKey := ContentKeyForPlannerItem(items2[1], false)
	assert.Equal(t, 1, finalState.Data.Seen[newKey])
}

func TestGeneratePlannerResponseFailureKeepsPendingAndRejectsDecisions(t *testing.T) {
	cfg := plannerTestConfig(t)
	sessionID := "chat-planner-failure"
	stateRoot := t.TempDir()
	tools := plannerTestTools()
	items := []PlannerItem{
		{ItemID: "tmp-fail", Role: llm.RoleUser, Parts: []llm.Part{llm.TextPart("失败测试")}},
	}
	state := loadPlannerStateForTest(t, stateRoot, sessionID)

	var decisionAccepted atomic.Bool
	var server *plannerTestServer
	server, factory := startPlannerTestServer(t, func(req *RPCRequest, send func(string, any) error) plannerTestReply {
		if req.Method == MethodSessionPrompt {
			if params := server.requestsFor(MethodSessionNew); len(params) == 1 {
				mount := plannerMountFromSessionParams(t, params[0])
				callResp := plannerMCPPost(t, mount, "tools/call", map[string]any{
					"name": "chat_reply", "arguments": map[string]any{"text": "不应返回"},
				})
				result, _ := callResp["result"].(map[string]any)
				if result != nil && result["isError"] == false {
					decisionAccepted.Store(true)
				}
			}
			return plannerTestReply{result: map[string]any{"stopReason": "refused"}}
		}
		return plannerTestBaseReply(req, send, "planner-sid-fail", standardPlannerCapabilities(), nil)
	})

	response, err := generatePlannerWithStateForTest(
		context.Background(), cfg, sessionID, items, tools, nil, state, factory)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "外接 Planner 未正常完成：refused")
	assert.Nil(t, response)
	assert.True(t, decisionAccepted.Load(), "失败前已提交的决策仅确认接收")
	assert.Contains(t, server.methods(), "session/close", "清理阶段仍应关闭远端会话")
	assert.NotContains(t, server.notificationMethods(), MethodSessionCancel, "非取消失败不需要发送取消通知")

	stored := NewPlannerStateAt(stateRoot, sessionID)
	require.NoError(t, stored.Load())
	assert.True(t, stored.Data.Pending, "失败必须保持 pending=true")
	assert.Equal(t, "planner-sid-fail", stored.Data.SessionID)
	assert.Empty(t, stored.Data.Policy, "失败不得提交 policy")
	assert.Equal(t, 0, stored.Data.Seen[ContentKeyForPlannerItem(items[0], false)], "失败不得提交 seen")
}

func TestGeneratePlannerResponseCancelConfirmedSavesSyncedKeys(t *testing.T) {
	cfg := plannerTestConfig(t)
	sessionID := "chat-planner-cancel"
	stateRoot := t.TempDir()
	tools := plannerTestTools()
	items := []PlannerItem{
		{ItemID: "tmp-cancel", Role: llm.RoleUser, Parts: []llm.Part{llm.TextPart("取消测试")}},
	}

	started := make(chan struct{}, 1)
	cancelReceived := make(chan struct{})
	var once sync.Once
	server, factory := startPlannerTestServer(t, func(req *RPCRequest, send func(string, any) error) plannerTestReply {
		if req.Method == MethodSessionPrompt {
			started <- struct{}{}
			<-cancelReceived
			return plannerTestReply{result: map[string]any{"stopReason": "cancelled"}}
		}
		return plannerTestBaseReply(req, send, "planner-sid-cancel", standardPlannerCapabilities(), nil)
	})
	server.setOnNotify(func(req *RPCRequest) {
		if req.Method == MethodSessionCancel {
			once.Do(func() { close(cancelReceived) })
		}
	})

	state := loadPlannerStateForTest(t, stateRoot, sessionID)
	ctx, cancel := context.WithCancel(context.Background())
	resultCh := make(chan error, 1)
	go func() {
		_, err := generatePlannerWithStateForTest(ctx, cfg, sessionID, items, tools, nil, state, factory)
		resultCh <- err
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("prompt 未开始")
	}
	cancel()
	select {
	case err := <-resultCh:
		require.Error(t, err)
		assert.True(t, errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "context canceled"))
	case <-time.After(3 * time.Second):
		t.Fatal("取消后 GeneratePlannerResponse 未返回")
	}
	assert.Contains(t, server.notificationMethods(), MethodSessionCancel, "应发送 session/cancel 通知")
	assert.Contains(t, server.methods(), "session/close", "取消确认后仍发送 session/close")

	stored := NewPlannerStateAt(stateRoot, sessionID)
	require.NoError(t, stored.Load())
	assert.True(t, stored.Data.Pending, "取消后 pending 保持 true")
	assert.Equal(t, 1, stored.Data.Seen[ContentKeyForPlannerItem(items[0], false)], "取消确认后保存已同步键")
	assert.Equal(t, hashString(loadPlannerPrompt("agent_planner", plannerPolicyPrompt)), stored.Data.Policy)
}

func TestGeneratePlannerResponseCancelUnconfirmedClosesTransportWithoutSaving(t *testing.T) {
	cfg := plannerTestConfig(t)
	cfg.ACPTimeout = 0.25
	cfg.ACPTurnTimeout = 10
	cfg.ACPIdleTimeout = 0.2
	sessionID := "chat-planner-cancel-unconfirmed"
	stateRoot := t.TempDir()
	tools := plannerTestTools()
	items := []PlannerItem{
		{ItemID: "tmp-timeout", Role: llm.RoleUser, Parts: []llm.Part{llm.TextPart("超时测试")}},
	}

	cancelSeen := make(chan struct{}, 1)
	release := make(chan struct{})
	server, factory := startPlannerTestServer(t, func(req *RPCRequest, send func(string, any) error) plannerTestReply {
		if req.Method == MethodSessionPrompt {
			// 不响应取消，直到测试清理释放。
			<-release
			return plannerTestReply{errCode: CodeInternalError, errMessage: "已关闭"}
		}
		return plannerTestBaseReply(req, send, "planner-sid-timeout", standardPlannerCapabilities(), nil)
	})
	server.setOnNotify(func(req *RPCRequest) {
		if req.Method == MethodSessionCancel {
			select {
			case cancelSeen <- struct{}{}:
			default:
			}
		}
	})
	defer close(release)

	state := loadPlannerStateForTest(t, stateRoot, sessionID)
	start := time.Now()
	response, err := generatePlannerWithStateForTest(
		context.Background(), cfg, sessionID, items, tools, nil, state, factory)
	elapsed := time.Since(start)
	require.Error(t, err)
	assert.Nil(t, response)
	assert.Contains(t, err.Error(), "连续无进展超过 0.2s")
	assert.GreaterOrEqual(t, elapsed, 350*time.Millisecond, "应等待 idle timeout + 取消确认超时")
	select {
	case <-cancelSeen:
	default:
		t.Fatal("超时后应发送 session/cancel 通知")
	}
	assert.NotContains(t, server.methods(), "session/close", "取消未确认时不再等待 session/close，直接关闭传输")
	waitUntil(t, 2*time.Second, func() bool {
		select {
		case <-server.closed:
			return true
		default:
			return false
		}
	}, "取消未确认后应关闭传输")

	stored := NewPlannerStateAt(stateRoot, sessionID)
	require.NoError(t, stored.Load())
	assert.True(t, stored.Data.Pending)
	assert.Equal(t, "planner-sid-timeout", stored.Data.SessionID)
	assert.Empty(t, stored.Data.Policy, "取消未确认不得提交 policy")
	assert.Equal(t, 0, stored.Data.Seen[ContentKeyForPlannerItem(items[0], false)], "取消未确认不得提交 seen")
}
