package agent

// 本文件对应 MaiBot v1.5.0 src/agent/acp.py 的 Connection 主链路增量：
//   - initialize(config, cwd, client_name, mcp_port)：按配置选择连接并完成握手、
//     保存 authMethods 与 agentCapabilities 原始字典、校验远端目录 + HTTP MCP 能力；
//   - open_session(cwd, mount, session_id, timeout, resume_method)：按能力自动
//     选择 HTTP 直连 / stdio 桥接，支持 session/load 恢复；
//   - select_model(config, session, session_id)；
//   - 服务端 session/request_permission 异步派发、写锁守卫与回执投递失败回调。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/config"
)

func decodeParamsMap(raw json.RawMessage) map[string]any {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return map[string]any{}
	}
	var out map[string]any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil || out == nil {
		return map[string]any{}
	}
	return out
}

// InitializeWithConfig 按 v1.5.0 语义执行 ACP 握手。
//
// 传输层应由 OpenACPTransport 按 config.connection 预先建立（stdio / Desktop 桥接）。
func (c *Connection) InitializeWithConfig(
	ctx context.Context,
	cfg config.AgentConfig,
	cwd string,
	clientName string,
	mcpPort *int,
) (*Capabilities, error) {
	_ = cwd
	_ = mcpPort
	c.capsMu.Lock()
	c.remoteCwd = cfg.ACPRemoteCwd
	c.capsMu.Unlock()

	timeoutSeconds := cfg.ACPTimeout
	if math.IsNaN(timeoutSeconds) || math.IsInf(timeoutSeconds, 0) || timeoutSeconds <= 0 {
		c.setWriteTimeout(30 * time.Second)
	} else {
		if timeoutSeconds < 1 {
			timeoutSeconds = 1
		}
		c.setWriteTimeout(time.Duration(timeoutSeconds * float64(time.Second)))
	}
	if strings.TrimSpace(clientName) == "" {
		clientName = c.opts.ClientName
	}
	if strings.TrimSpace(clientName) == "" {
		clientName = "wzai-agent"
	}
	params := map[string]any{
		"protocolVersion": 1,
		"clientInfo":      map[string]any{"name": clientName, "version": "1"},
		"clientCapabilities": map[string]any{
			"fs":       map[string]any{"readTextFile": false, "writeTextFile": false},
			"terminal": false,
			"plan":     map[string]any{},
			"session": map[string]any{
				"configOptions": map[string]any{"boolean": map[string]any{}},
			},
		},
	}
	raw, err := c.requestWithTimeout(ctx, MethodInitialize, params, ACPConfigTimeout(cfg))
	if err != nil {
		return nil, err
	}
	var rawMap map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&rawMap); err != nil {
		return nil, fmt.Errorf("解析 ACP initialize 结果失败: %w", err)
	}
	protocolVersion, _ := anyToInt(rawMap["protocolVersion"])
	if protocolVersion != 1 {
		return nil, errors.New("外部 Agent 未协商 ACP v1")
	}
	authMethods := []map[string]any{}
	if list, ok := asAnySlice(rawMap["authMethods"]); ok {
		for _, item := range list {
			if method, ok := item.(map[string]any); ok {
				authMethods = append(authMethods, method)
			}
		}
	}
	agentCaps := map[string]any{}
	if capsMap, ok := rawMap["agentCapabilities"].(map[string]any); ok {
		agentCaps = capsMap
	}
	var caps Capabilities
	if err := json.Unmarshal(raw, &caps); err != nil {
		return nil, fmt.Errorf("解析 ACP initialize 能力失败: %w", err)
	}
	caps.Raw = agentCaps
	caps.AuthMethods = authMethods

	httpMCP := false
	if mcpCaps, ok := agentCaps["mcpCapabilities"].(map[string]any); ok {
		if httpEnabled, ok := mcpCaps["http"].(bool); ok && httpEnabled {
			httpMCP = true
		}
	}
	if !httpMCP {
		if cfg.ACPRemoteCwd != "" {
			return nil, errors.New("外部 Agent 未声明 HTTP MCP 能力，且已配置远程工作目录，无法使用本机 stdio MCP 桥接挂载麦麦工具")
		}
		logger.Get("agent.acp").Infof("外部 Agent 未声明 HTTP MCP 能力，将自动启用本机 stdio↔HTTP MCP 桥接挂载麦麦工具")
	}

	c.capsMu.Lock()
	c.caps = &caps
	c.authMethods = authMethods
	c.capabilitiesRaw = agentCaps
	c.capsMu.Unlock()
	return &caps, nil
}

func (c *Connection) snapshotV15State() (capabilities map[string]any, remoteCwd string, authMethods []map[string]any) {
	c.capsMu.RLock()
	defer c.capsMu.RUnlock()
	if c.capabilitiesRaw != nil {
		capabilities = make(map[string]any, len(c.capabilitiesRaw))
		for k, v := range c.capabilitiesRaw {
			capabilities[k] = v
		}
	}
	remoteCwd = c.remoteCwd
	if len(c.authMethods) > 0 {
		authMethods = make([]map[string]any, len(c.authMethods))
		copy(authMethods, c.authMethods)
	}
	return capabilities, remoteCwd, authMethods
}

// OpenSessionWithMount 打开或恢复会话（v1.5.0 语义）。
//
// mount 为 HTTP 挂载且对端未声明 mcpCapabilities.http 时自动替换为本机 stdio 桥接；
// sessionID 非空时按 resumeMethod 选择 session/load 或 session/resume。
func (c *Connection) OpenSessionWithMount(
	ctx context.Context,
	cwd string,
	mount map[string]any,
	sessionID string,
	resumeMethod string,
	timeout time.Duration,
) (*SessionInfo, error) {
	capabilities, remoteCwd, _ := c.snapshotV15State()
	var mcpServers []any
	if mount != nil {
		effective := mount
		if typ, _ := mount["type"].(string); typ == "http" {
			built, err := BuildMCPServerMount(capabilities, mount, remoteCwd, "")
			if err != nil {
				return nil, err
			}
			effective = built
		}
		mcpServers = []any{effective}
	} else {
		mcpServers = []any{}
	}
	params := map[string]any{"cwd": cwd, "mcpServers": mcpServers}
	method := MethodSessionNew
	if sessionID != "" {
		params["sessionId"] = sessionID
		method = MethodSessionResume
		if resumeMethod == "load" {
			method = "session/load"
		}
	}
	if timeout == 0 {
		timeout = c.opts.Timeout
	} else if timeout < 0 {
		// timeout < 0 表示不设内部请求截止时间（由调用方外层看门狗控制并支持迟到回收）。
		timeout = 0
	}
	raw, err := c.requestWithTimeout(ctx, method, params, timeout)
	if err != nil {
		return nil, err
	}
	var session SessionInfo
	if err := json.Unmarshal(raw, &session); err != nil {
		return nil, fmt.Errorf("解析 ACP 会话结果失败: %w", err)
	}
	var rawMap map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&rawMap); err == nil {
		session.Raw = rawMap
	}
	return &session, nil
}

// SelectModelWithConfig 按配置选择模型（v1.5.0 语义）。
//
// cfg.ACPModel 为空不发送请求；否则按 category=="model" 或 id=="model" 查找
// 配置选项，未提供时返回错误（不回退本体模型）。
func (c *Connection) SelectModelWithConfig(
	ctx context.Context,
	cfg config.AgentConfig,
	session *SessionInfo,
) (map[string]any, error) {
	if strings.TrimSpace(cfg.ACPModel) == "" {
		return nil, nil
	}
	if session == nil {
		return nil, errors.New("外部 Agent 未提供 model 配置选项")
	}
	optionID := ""
	for _, option := range session.ConfigOptions {
		if option.Category == "model" || option.ID == "model" {
			if option.ID != "" {
				optionID = option.ID
			}
			break
		}
	}
	if optionID == "" {
		return nil, errors.New("外部 Agent 未提供 model 配置选项")
	}
	timeout := ACPConfigTimeout(cfg)
	raw, err := c.requestWithTimeout(ctx, MethodSetConfigOption, map[string]any{
		"sessionId": session.SessionID,
		"configId":  optionID,
		"value":     cfg.ACPModel,
	}, timeout)
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, nil
	}
	return result, nil
}

// dispatchPermissionV15 在收到权限请求当下同步捕获守卫与投递失败回调，
// 再异步派发处理，避免阻塞读循环导致并发会话卡死。
func (c *Connection) dispatchPermissionV15(req *RPCRequest) {
	params := decodeParamsMap(req.Params)
	var guard func(map[string]any) bool
	if c.opts.PermissionGuardFactory != nil {
		guard = c.opts.PermissionGuardFactory(params)
	}
	var deliveryFailed func(string)
	if c.opts.PermissionDeliveryFailureFactory != nil {
		deliveryFailed = c.opts.PermissionDeliveryFailureFactory(c, params)
	}
	c.runServerTask(func(ctx context.Context) {
		c.handlePermissionV15(ctx, req, params, guard, deliveryFailed)
	})
}

func (c *Connection) handlePermissionV15(
	ctx context.Context,
	req *RPCRequest,
	params map[string]any,
	guard func(map[string]any) bool,
	deliveryFailed func(string),
) {
	sessionID := strings.TrimSpace(anyToString(params["sessionId"]))
	responseFor := func(result any) map[string]any {
		return map[string]any{
			"jsonrpc": JSONRPCVersion,
			"id":      rpcIDValue(req.ID),
			"result":  result,
		}
	}
	cancelledResponse := func() map[string]any {
		return responseFor(map[string]any{"outcome": map[string]any{"outcome": "cancelled"}})
	}
	if ctx == nil {
		ctx = context.Background()
	}
	result, err := c.opts.PermissionHandler(ctx, params)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			if !c.isClosing() && c.Failure() == nil {
				_ = c.send(context.Background(), cancelledResponse(), time.Second, nil)
			}
			return
		}
		logger.Get("agent.acp").Warnf("ACP 权限审批处理异常，已按取消返回: %v", err)
		result = map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}
	}
	if result == nil {
		result = map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}
	}
	beforeWrite := func() map[string]any {
		if guard != nil && !guard(result) {
			return cancelledResponse()
		}
		return responseFor(result)
	}
	err = c.send(context.Background(), responseFor(result), c.permSendTimeout, beforeWrite)
	if err == nil {
		return
	}
	var timeoutErr *ACPWriteTimeoutError
	if errors.As(err, &timeoutErr) {
		if !c.isClosing() && c.Failure() == nil {
			reason := "审批回执等待 ACP 写锁超时未能送达，已中止受影响回合"
			displaySession := sessionID
			if displaySession == "" {
				displaySession = "<unknown>"
			}
			logger.Get("agent.acp").Warnf("%s: session=%s", reason, displaySession)
			if deliveryFailed != nil {
				func() {
					defer func() { _ = recover() }()
					deliveryFailed(reason)
				}()
			} else {
				c.failTransport(timeoutErr)
			}
		}
		return
	}
	if !c.isClosing() && c.Failure() == nil {
		displaySession := sessionID
		if displaySession == "" {
			displaySession = "<unknown>"
		}
		logger.Get("agent.acp").Debugf("ACP 权限回执发送失败: session=%s err=%v", displaySession, err)
	}
}
