package agent

// 本文件对应 MaiBot v1.5.0 src/agent/acp.py Connection 主链路增量的回归测试：
//   - Desktop 桥接 manifest 校验、令牌握手与 TCP 传输；
//   - 启动参数解析（dsh 预设 / custom {mcp_port} 占位符）与 OpenACPTransport；
//   - initialize(config, ...) 能力/认证方式保存、远端目录 + HTTP MCP 校验；
//   - open_session 自动选择 HTTP/stdio 桥接、session/load 恢复；
//   - select_model(config, ...)；
//   - send 写锁等待超时与写入超时；
//   - v1.5 权限请求异步派发、写锁守卫与投递失败回调；
//   - stderr 分块读取、超限整行丢弃、脱敏与尾部保留。

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
)

// ---- scripted ACP server ----

type scriptedReply struct {
	result     any
	errCode    int
	errMessage string
	errData    any
}

type scriptedACPServer struct {
	t        *testing.T
	mu       sync.Mutex
	requests []receivedRequest
	reply    func(req *RPCRequest) scriptedReply
}

func newScriptedACPPair(t *testing.T, reply func(*RPCRequest) scriptedReply) (*Connection, *scriptedACPServer) {
	t.Helper()
	clientRead, serverWrite := io.Pipe()
	serverRead, clientWrite := io.Pipe()
	server := &scriptedACPServer{t: t, reply: reply}
	conn := NewConnection(NewPipeTransport(struct {
		io.Reader
		io.Writer
		io.Closer
	}{Reader: clientRead, Writer: clientWrite, Closer: CloserFunc(func() error {
		_ = clientRead.Close()
		_ = clientWrite.Close()
		return nil
	})}), ConnectionOptions{Timeout: 3 * time.Second})
	go server.serve(serverRead, serverWrite)
	t.Cleanup(func() { _ = conn.Close() })
	return conn, server
}

func (s *scriptedACPServer) serve(r io.Reader, w io.Writer) {
	reader := NewFrameReader(r)
	writer := NewFrameWriter(w)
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
		s.requests = append(s.requests, receivedRequest{Method: req.Method, Params: req.Params})
		s.mu.Unlock()
		if req.IsNotification() {
			continue
		}
		var reply scriptedReply
		if s.reply != nil {
			reply = s.reply(req)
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
			if reply.errData != nil {
				payload["error"].(map[string]any)["data"] = reply.errData
			}
			if err := writer.WriteMessage(payload); err != nil {
				return
			}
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
}

func (s *scriptedACPServer) lastParams(t *testing.T, method string) map[string]any {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.requests) - 1; i >= 0; i-- {
		if s.requests[i].Method == method {
			return decodeParamsMap(s.requests[i].Params)
		}
	}
	t.Fatalf("未收到方法 %s 的请求", method)
	return nil
}

func (s *scriptedACPServer) methods() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.requests))
	for _, req := range s.requests {
		out = append(out, req.Method)
	}
	return out
}

// ---- Desktop bridge ----

func writeDesktopManifest(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "maibot-desktop.json")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func TestDesktopManifestValidationAndTransport(t *testing.T) {
	// ---- ① manifest 校验错误分支 ----
	missingPath := filepath.Join(t.TempDir(), "nope.json")
	_, err := LoadDesktopManifest(missingPath)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "未找到 dsh Desktop 桥接文件")
	assert.Contains(t, err.Error(), missingPath)

	_, err = LoadDesktopManifest(writeDesktopManifest(t, "{not json"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "无法读取 dsh Desktop 桥接文件")

	_, err = LoadDesktopManifest(writeDesktopManifest(t, `[]`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "桥接文件格式无效")

	_, err = LoadDesktopManifest(writeDesktopManifest(t, `{"version":2,"host":"127.0.0.1","port":1234,"token":"t"}`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "不支持的 dsh Desktop 桥接协议版本：2")

	_, err = LoadDesktopManifest(writeDesktopManifest(t, `{"host":"127.0.0.1","port":1234,"token":"t"}`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "不支持的 dsh Desktop 桥接协议版本：None")

	badAddrs := []string{
		`{"version":1,"host":"0.0.0.0","port":1234,"token":"t"}`,
		`{"version":1,"host":"localhost","port":1234,"token":"t"}`,
		`{"version":1,"host":"127.0.0.1","port":0,"token":"t"}`,
		`{"version":1,"host":"127.0.0.1","port":70000,"token":"t"}`,
		`{"version":1,"host":"127.0.0.1","port":true,"token":"t"}`,
		`{"version":1,"host":"127.0.0.1","port":"1234","token":"t"}`,
		`{"version":1,"host":"127.0.0.1","token":"t"}`,
	}
	for _, content := range badAddrs {
		path := writeDesktopManifest(t, content)
		_, err = LoadDesktopManifest(path)
		require.Error(t, err, content)
		assert.Contains(t, err.Error(), "桥接地址必须是本机端口", content)
	}

	emptyToken := writeDesktopManifest(t, `{"version":1,"host":"127.0.0.1","port":1234,"token":""}`)
	_, err = LoadDesktopManifest(emptyToken)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "桥接文件缺少令牌")

	// ---- ② 正常握手：发送 token 行并接受 authenticated=true ----
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	manifestPath := writeDesktopManifest(t, fmt.Sprintf(
		`{"version":1,"host":"127.0.0.1","port":%d,"token":"secret-tok"}`, port))

	serverDone := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			serverDone <- err
			return
		}
		defer conn.Close()
		reader := bufio.NewReader(conn)
		line, err := reader.ReadBytes('\n')
		if err != nil {
			serverDone <- err
			return
		}
		var auth map[string]any
		if err := json.Unmarshal(line, &auth); err != nil {
			serverDone <- err
			return
		}
		if auth["token"] != "secret-tok" {
			serverDone <- fmt.Errorf("unexpected token %v", auth["token"])
			return
		}
		_, _ = io.WriteString(conn, `{"authenticated":true}`+"\n")
		next, err := reader.ReadBytes('\n')
		if err != nil {
			serverDone <- err
			return
		}
		_, _ = io.WriteString(conn, "echo:"+string(next))
		serverDone <- nil
	}()

	transport, err := ConnectDesktopTransport(context.Background(), manifestPath, 2*time.Second)
	require.NoError(t, err)
	require.NoError(t, func() error {
		_, err := io.WriteString(transport, "ping\n")
		return err
	}())
	reader := bufio.NewReader(transport)
	line, err := reader.ReadString('\n')
	require.NoError(t, err)
	assert.Equal(t, "echo:ping\n", line)
	require.NoError(t, transport.(CloseTransport).Close())
	require.NoError(t, <-serverDone)

	// ---- ③ 鉴权失败 / 拒绝连接 / 连接失败 ----
	startAuthServer := func(reply string, closeImmediately bool) (int, chan struct{}) {
		ln2, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer ln2.Close()
			conn, err := ln2.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = bufio.NewReader(conn).ReadBytes('\n')
			if !closeImmediately {
				_, _ = io.WriteString(conn, reply)
			}
		}()
		return ln2.Addr().(*net.TCPAddr).Port, done
	}

	badAuthPort, done := startAuthServer(`{"error":"bad token"}`+"\n", false)
	_, err = ConnectDesktopTransport(context.Background(), writeDesktopManifest(t, fmt.Sprintf(
		`{"version":1,"host":"127.0.0.1","port":%d,"token":"x"}`, badAuthPort)), 2*time.Second)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "dsh Desktop 桥接鉴权失败：bad token")
	<-done

	emptyReplyPort, done := startAuthServer("", true)
	_, err = ConnectDesktopTransport(context.Background(), writeDesktopManifest(t, fmt.Sprintf(
		`{"version":1,"host":"127.0.0.1","port":%d,"token":"x"}`, emptyReplyPort)), 2*time.Second)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "拒绝了连接")
	<-done

	// 连接被拒：先占端口再关闭。
	closedLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	deadPort := closedLn.Addr().(*net.TCPAddr).Port
	_ = closedLn.Close()
	_, err = ConnectDesktopTransport(context.Background(), writeDesktopManifest(t, fmt.Sprintf(
		`{"version":1,"host":"127.0.0.1","port":%d,"token":"x"}`, deadPort)), 300*time.Millisecond)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "无法连接 dsh Desktop 桥接端口")
}

// ---- launch args / OpenACPTransport ----

func TestResolveACPLaunchArgsAndOpenTransport(t *testing.T) {
	// dsh 预设忽略 acp_args（即使其中含占位符也不报错）。
	cfg := config.DefaultAgentConfig()
	cfg.Connection = "dsh"
	cfg.ACPArgs = []string{"--custom", "{mcp_port}"}
	args, err := ResolveACPLaunchArgs(cfg, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"--profile", "acp"}, args)

	// custom：占位符缺失工具服务端口 ⇒ 报错。
	cfg = config.DefaultAgentConfig()
	cfg.Connection = "custom"
	cfg.ACPArgs = []string{"-T", "-R", "127.0.0.1:{mcp_port}:127.0.0.1:{mcp_port}", "--tag", "{other}"}
	_, err = ResolveACPLaunchArgs(cfg, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "使用了 {mcp_port}")

	// custom：替换全部 {mcp_port}，保留其它花括号，且不修改原配置切片。
	port := 4312
	args, err = ResolveACPLaunchArgs(cfg, &port)
	require.NoError(t, err)
	assert.Equal(t, []string{"-T", "-R", "127.0.0.1:4312:127.0.0.1:4312", "--tag", "{other}"}, args)
	assert.Equal(t, "127.0.0.1:{mcp_port}:127.0.0.1:{mcp_port}", cfg.ACPArgs[2])

	// desktop 不使用启动参数。
	cfg.Connection = "dsh_desktop"
	args, err = ResolveACPLaunchArgs(cfg, nil)
	require.NoError(t, err)
	assert.Empty(t, args)

	// PATH 覆盖查找（支持 Windows PATHEXT）。
	dir := t.TempDir()
	toolName := "my-acp-tool"
	if runtime.GOOS == "windows" {
		toolName = "my-acp-tool.EXE"
	}
	toolPath := filepath.Join(dir, toolName)
	require.NoError(t, os.WriteFile(toolPath, []byte("x"), 0o755))
	found, err := lookPathInPaths("my-acp-tool", dir, ".EXE")
	require.NoError(t, err)
	if runtime.GOOS == "windows" {
		assert.Equal(t, toolPath, found)
	} else {
		assert.Equal(t, filepath.Join(dir, "my-acp-tool"), found)
	}
	_, err = lookPathInPaths("missing-tool", dir, ".EXE")
	require.Error(t, err)

	// OpenACPTransport：真实启动一个立即退出的 stdio 子进程。
	cfg = config.DefaultAgentConfig()
	cfg.Connection = "custom"
	tempCwd := t.TempDir()
	if runtime.GOOS == "windows" {
		cfg.ACPCommand = "cmd"
		cfg.ACPArgs = []string{"/c", "exit", "0"}
	} else {
		cfg.ACPCommand = "true"
		cfg.ACPArgs = []string{}
	}
	transport, err := OpenACPTransport(context.Background(), cfg, tempCwd, nil)
	require.NoError(t, err)
	st, ok := transport.(*StdioTransport)
	require.True(t, ok)
	require.Equal(t, tempCwd, st.cmd.Dir)
	assert.NoError(t, st.Close())

	// OpenACPTransport：Desktop 模式读取 manifest 并完成握手。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	portNum := ln.Addr().(*net.TCPAddr).Port
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = bufio.NewReader(conn).ReadBytes('\n')
		_, _ = io.WriteString(conn, `{"ok":true}`+"\n")
		time.Sleep(50 * time.Millisecond)
	}()
	defer ln.Close()
	cfg = config.DefaultAgentConfig()
	cfg.Connection = "dsh_desktop"
	cfg.DesktopManifest = writeDesktopManifest(t, fmt.Sprintf(
		`{"version":1,"host":"127.0.0.1","port":%d,"token":"tok"}`, portNum))
	transport, err = OpenACPTransport(context.Background(), cfg, "", nil)
	require.NoError(t, err)
	require.NotNil(t, transport)
	_ = transport.(CloseTransport).Close()
	<-done
}

// ---- InitializeWithConfig / OpenSessionWithMount / SelectModelWithConfig ----

func TestConnectionInitializeV15AndSessionFlow(t *testing.T) {
	// ---- ① 握手：保存 authMethods / agentCapabilities，校验 clientCapabilities ----
	conn, server := newScriptedACPPair(t, func(req *RPCRequest) scriptedReply {
		switch req.Method {
		case MethodInitialize:
			return scriptedReply{result: map[string]any{
				"protocolVersion": 1,
				"authMethods": []any{
					map[string]any{"name": "dsh login", "vars": []any{map[string]any{"name": "DSH_TOKEN"}}},
					"ignored-non-dict",
				},
				"agentCapabilities": map[string]any{
					"mcpCapabilities":     map[string]any{"http": true},
					"loadSession":         true,
					"promptCapabilities":  map[string]any{"image": true},
					"sessionCapabilities": map[string]any{},
				},
			}}
		case MethodSessionNew:
			return scriptedReply{result: map[string]any{
				"sessionId": "sess-new",
				"configOptions": []any{
					map[string]any{"id": "gpt-model", "category": "model", "type": "string"},
				},
			}}
		case "session/load", MethodSessionResume:
			return scriptedReply{result: map[string]any{"sessionId": "sess-restored"}}
		case MethodSetConfigOption:
			return scriptedReply{result: map[string]any{"currentValue": "o3"}}
		case "session/fail":
			return scriptedReply{errCode: ACPAuthRequiredCode, errMessage: "需要登录", errData: map[string]any{"hint": "run dsh login"}}
		default:
			return scriptedReply{errCode: CodeMethodNotFound, errMessage: "未实现"}
		}
	})
	cfg := config.DefaultAgentConfig()
	cfg.ACPTimeout = 5
	caps, err := conn.InitializeWithConfig(context.Background(), cfg, t.TempDir(), "maibot-agent", nil)
	require.NoError(t, err)
	assert.Equal(t, 1, caps.ProtocolVersion)
	assert.True(t, caps.SupportsResume(), "loadSession=true 应视为支持恢复")
	assert.True(t, caps.SupportsImage())
	require.Len(t, caps.AuthMethods, 1)
	assert.Equal(t, 5*time.Second, conn.getWriteTimeout())
	assert.NotNil(t, caps.Raw)

	initParams := server.lastParams(t, MethodInitialize)
	initProto, _ := anyToInt(initParams["protocolVersion"])
	assert.Equal(t, 1, initProto)
	clientInfo, _ := initParams["clientInfo"].(map[string]any)
	assert.Equal(t, "maibot-agent", clientInfo["name"])
	assert.Equal(t, "1", clientInfo["version"])
	clientCaps, _ := initParams["clientCapabilities"].(map[string]any)
	_, hasPlan := clientCaps["plan"]
	assert.True(t, hasPlan, "clientCapabilities 应包含 plan {}")
	sessionCaps, _ := clientCaps["session"].(map[string]any)
	_, hasConfigOptions := sessionCaps["configOptions"]
	assert.True(t, hasConfigOptions, "clientCapabilities.session 应包含 configOptions")

	// 认证错误（-32000）按 FormatACPError 补全登录指引。
	_, err = conn.Request(context.Background(), "session/fail", map[string]any{})
	require.Error(t, err)
	var reqErr *ACPRequestError
	require.True(t, errors.As(err, &reqErr))
	assert.True(t, reqErr.IsAuthRequired())
	assert.Contains(t, err.Error(), "外部 Agent 需要身份认证（ACP -32000）：需要登录（run dsh login）。")
	assert.Contains(t, err.Error(), "dsh login（环境变量：DSH_TOKEN）")

	// ---- ② open_session：session/new、resume 与 load ----
	mount := map[string]any{
		"type": "http", "name": "tools", "url": "http://127.0.0.1:1234/mcp",
		"headers": []any{map[string]any{"name": "Authorization", "value": "Bearer tok"}},
	}
	session, err := conn.OpenSessionWithMount(context.Background(), "/srv/cwd", mount, "", "", time.Second)
	require.NoError(t, err)
	assert.Equal(t, "sess-new", session.SessionID)
	newParams := server.lastParams(t, MethodSessionNew)
	assert.Equal(t, "/srv/cwd", newParams["cwd"])
	servers, _ := newParams["mcpServers"].([]any)
	require.Len(t, servers, 1)
	mountOut, _ := servers[0].(map[string]any)
	assert.Equal(t, "http", mountOut["type"], "对端声明 http 能力时直接复用 HTTP mount")

	session, err = conn.OpenSessionWithMount(context.Background(), "/srv/cwd", mount, "sess-old", "resume", time.Second)
	require.NoError(t, err)
	assert.Equal(t, "sess-restored", session.SessionID)
	resumeParams := server.lastParams(t, MethodSessionResume)
	assert.Equal(t, "sess-old", resumeParams["sessionId"])

	session, err = conn.OpenSessionWithMount(context.Background(), "/srv/cwd", mount, "sess-old", "load", time.Second)
	require.NoError(t, err)
	assert.Equal(t, "sess-restored", session.SessionID)
	loadParams := server.lastParams(t, "session/load")
	assert.Equal(t, "sess-old", loadParams["sessionId"])

	// ---- ③ select_model ----
	modelCfg := config.DefaultAgentConfig()
	modelCfg.ACPModel = ""
	result, err := conn.SelectModelWithConfig(context.Background(), modelCfg, session)
	require.NoError(t, err)
	assert.Nil(t, result)
	assert.NotContains(t, server.methods(), MethodSetConfigOption)

	// 构造带 model 选项的会话对象（session/load 返回没有 configOptions）。
	sessionWithOpts := &SessionInfo{
		SessionID: "sess-1",
		ConfigOptions: []ConfigOption{
			{ID: "gpt-model", Category: "model", Kind: "string"},
		},
	}
	modelCfg.ACPModel = "o3"
	result, err = conn.SelectModelWithConfig(context.Background(), modelCfg, sessionWithOpts)
	require.NoError(t, err)
	assert.Equal(t, "o3", result["currentValue"])
	setParams := server.lastParams(t, MethodSetConfigOption)
	assert.Equal(t, "sess-1", setParams["sessionId"])
	assert.Equal(t, "gpt-model", setParams["configId"])
	assert.Equal(t, "o3", setParams["value"])

	_, err = conn.SelectModelWithConfig(context.Background(), modelCfg, &SessionInfo{SessionID: "sess-1"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "未提供 model 配置选项")

	// ---- ④ 未声明 HTTP MCP 能力 + 远程工作目录 ⇒ 初始化失败 ----
	noHTTPConn, noHTTPServer := newScriptedACPPair(t, func(req *RPCRequest) scriptedReply {
		return scriptedReply{result: map[string]any{
			"protocolVersion":   1,
			"agentCapabilities": map[string]any{"mcpCapabilities": map[string]any{"http": false}},
		}}
	})
	remoteCfg := config.DefaultAgentConfig()
	remoteCfg.ACPRemoteCwd = "/srv/remote"
	_, err = noHTTPConn.InitializeWithConfig(context.Background(), remoteCfg, "", "", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "未声明 HTTP MCP 能力")
	assert.Contains(t, err.Error(), "远程工作目录")
	_ = noHTTPServer

	// 无远程目录时允许桥接回退；open_session 自动把 HTTP mount 换成本机 stdio 桥接。
	bridgeConn, bridgeServer := newScriptedACPPair(t, func(req *RPCRequest) scriptedReply {
		switch req.Method {
		case MethodInitialize:
			return scriptedReply{result: map[string]any{
				"protocolVersion":   1,
				"agentCapabilities": map[string]any{"mcpCapabilities": map[string]any{"http": false}},
			}}
		case MethodSessionNew:
			return scriptedReply{result: map[string]any{"sessionId": "sess-bridge"}}
		default:
			return scriptedReply{errCode: CodeMethodNotFound}
		}
	})
	bridgeCfg := config.DefaultAgentConfig()
	_, err = bridgeConn.InitializeWithConfig(context.Background(), bridgeCfg, "", "", nil)
	require.NoError(t, err)
	_, err = bridgeConn.OpenSessionWithMount(context.Background(), "/srv/cwd", mount, "", "", time.Second)
	require.NoError(t, err)
	bridgeParams := bridgeServer.lastParams(t, MethodSessionNew)
	bridgeServers, _ := bridgeParams["mcpServers"].([]any)
	require.Len(t, bridgeServers, 1)
	bridgeMount, _ := bridgeServers[0].(map[string]any)
	assert.Equal(t, "tools", bridgeMount["name"])
	assert.Equal(t, []any{MCPBridgeSubcommand}, bridgeMount["args"])
	assert.NotContains(t, bridgeMount, "type")

	// 协议版本不对 ⇒ 初始化失败。
	badProtoConn, _ := newScriptedACPPair(t, func(req *RPCRequest) scriptedReply {
		return scriptedReply{result: map[string]any{"protocolVersion": 2}}
	})
	_, err = badProtoConn.InitializeWithConfig(context.Background(), bridgeCfg, "", "", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ACP v1")
}

// ---- write timeout ----

// blockingWriteTransport 的 Read 阻塞到关闭；Write 可配置阻塞时长。
type blockingWriteTransport struct {
	writeDelay time.Duration
	writeStart chan struct{}
	unblock    chan struct{}
	closeOnce  sync.Once
}

func newBlockingWriteTransport(delay time.Duration) *blockingWriteTransport {
	return &blockingWriteTransport{
		writeDelay: delay,
		writeStart: make(chan struct{}, 16),
		unblock:    make(chan struct{}),
	}
}

func (t *blockingWriteTransport) Read(p []byte) (int, error) {
	<-t.unblock
	return 0, io.EOF
}

func (t *blockingWriteTransport) Write(p []byte) (int, error) {
	select {
	case t.writeStart <- struct{}{}:
	default:
	}
	if t.writeDelay > 0 {
		select {
		case <-time.After(t.writeDelay):
		case <-t.unblock:
			return 0, io.ErrClosedPipe
		}
	} else {
		<-t.unblock
	}
	return len(p), nil
}

func (t *blockingWriteTransport) Close() error {
	t.closeOnce.Do(func() { close(t.unblock) })
	return nil
}

func TestConnectionSendTimeoutAndLockWait(t *testing.T) {
	// ---- ① 实际写入超时：标记传输失败并返回 ACPWriteTimeoutError ----
	tr := newBlockingWriteTransport(0) // Write 永远阻塞直到关闭
	conn := NewConnection(tr, ConnectionOptions{
		Timeout:      2 * time.Second,
		WriteTimeout: 60 * time.Millisecond,
	})
	t.Cleanup(func() { _ = conn.Close() })

	start := time.Now()
	_, err := conn.Request(context.Background(), "ping", map[string]any{})
	require.Error(t, err)
	elapsed := time.Since(start)
	assert.Less(t, elapsed, time.Second, "写入超时应快速返回")
	var timeoutErr *ACPWriteTimeoutError
	require.True(t, errors.As(err, &timeoutErr), "err=%v", err)
	assert.Contains(t, err.Error(), "ACP stdin 写入超时")
	failure := conn.Failure()
	require.Error(t, failure)
	assert.True(t, errors.As(failure, &timeoutErr))
	// 失败后后续请求立即报错。
	_, err = conn.Request(context.Background(), "ping2", map[string]any{})
	require.Error(t, err)

	// ---- ② 写锁等待超时：不使共享传输失效，也不影响前一个写入 ----
	tr2 := newBlockingWriteTransport(150 * time.Millisecond)
	conn2 := NewConnection(tr2, ConnectionOptions{
		Timeout:      2 * time.Second,
		WriteTimeout: time.Second,
	})
	t.Cleanup(func() { _ = conn2.Close() })

	firstDone := make(chan error, 1)
	go func() {
		firstDone <- conn2.send(context.Background(), map[string]any{"jsonrpc": "2.0", "method": "first"}, time.Second, nil)
	}()
	select {
	case <-tr2.writeStart:
	case <-time.After(time.Second):
		t.Fatal("首个写入未开始")
	}
	err = conn2.send(context.Background(), map[string]any{"jsonrpc": "2.0", "method": "second"}, 25*time.Millisecond, nil)
	require.Error(t, err)
	require.True(t, errors.As(err, &timeoutErr), "err=%v", err)
	assert.Equal(t, "ACP 写入锁等待超时", timeoutErr.Message)
	assert.NoError(t, conn2.Failure(), "取锁排队超时不得使共享传输失效")
	// 取消第二次失败后，首个写入正常返回。
	require.NoError(t, <-firstDone)
}

// ---- permission handler v1.5 ----

func TestConnectionPermissionHandlerGuardAndDeliveryFailure(t *testing.T) {
	// ---- ① handler 结果直接回传 ----
	var handlerParams map[string]any
	conn, server := newPermissionClientPair(t, ConnectionOptions{
		PermissionHandler: func(ctx context.Context, params map[string]any) (map[string]any, error) {
			handlerParams = params
			return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "allow-custom"}}, nil
		},
	})
	server.requestPermission(t, 31, "call-1")
	outcome := server.awaitOutcome(t, 2*time.Second)
	assert.Equal(t, "selected", outcome.Outcome)
	assert.Equal(t, "allow-custom", outcome.OptionID)
	assert.Equal(t, "sess-1", handlerParams["sessionId"])
	assert.Equal(t, "call-1", handlerParams["toolCallId"])
	_ = conn

	// ---- ② 写锁守卫拒绝 ⇒ 回 cancelled ----
	guardCalled := false
	conn, server = newPermissionClientPair(t, ConnectionOptions{
		PermissionHandler: func(ctx context.Context, params map[string]any) (map[string]any, error) {
			return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "allow-custom"}}, nil
		},
		PermissionGuardFactory: func(params map[string]any) func(map[string]any) bool {
			return func(result map[string]any) bool {
				guardCalled = true
				return false
			}
		},
	})
	server.requestPermission(t, 32, "call-2")
	outcome = server.awaitOutcome(t, 2*time.Second)
	assert.Equal(t, "cancelled", outcome.Outcome)
	assert.True(t, guardCalled)
	_ = conn

	// ---- ③ handler 异常 ⇒ 回 cancelled ----
	conn, server = newPermissionClientPair(t, ConnectionOptions{
		PermissionHandler: func(ctx context.Context, params map[string]any) (map[string]any, error) {
			return nil, errors.New("controller boom")
		},
	})
	server.requestPermission(t, 33, "call-3")
	outcome = server.awaitOutcome(t, 2*time.Second)
	assert.Equal(t, "cancelled", outcome.Outcome)
	_ = conn

	// ---- ④ 权限回执写锁等待超时 ⇒ 调用投递失败回调，不标记传输失败 ----
	deliveryCalled := make(chan string, 1)
	conn, server = newPermissionClientPair(t, ConnectionOptions{
		WriteTimeout:          2 * time.Second,
		PermissionSendTimeout: 30 * time.Millisecond,
		PermissionHandler: func(ctx context.Context, params map[string]any) (map[string]any, error) {
			return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "allow-custom"}}, nil
		},
		PermissionDeliveryFailureFactory: func(conn *Connection, params map[string]any) func(string) {
			return func(reason string) { deliveryCalled <- reason }
		},
	})
	// 占住写锁：向不读取的 pipe 写入会阻塞。
	blockDone := make(chan error, 1)
	go func() {
		blockDone <- conn.send(context.Background(), map[string]any{"jsonrpc": "2.0", "method": "blocker"}, 1500*time.Millisecond, nil)
	}()
	time.Sleep(30 * time.Millisecond)
	server.requestPermission(t, 34, "call-4")
	select {
	case reason := <-deliveryCalled:
		assert.Contains(t, reason, "审批回执等待 ACP 写锁超时未能送达")
		assert.NoError(t, conn.Failure(), "取锁等待超时不应标记共享传输失败")
	case <-time.After(2 * time.Second):
		t.Fatal("未收到权限投递失败回调")
	}
	_ = conn.Close()
	<-blockDone
}

// ---- stderr reader ----

func TestStderrStreamSanitizeOversizedAndTail(t *testing.T) {
	// ---- ① 分块读取 + 脱敏 + 超限整行丢弃 + 末尾无换行 ----
	oversized := strings.Repeat("A", maxStderrRawLineBytes+10)
	input := "Authorization: Bearer secret-token\n" +
		"\x00plain-line\n" +
		"\n" +
		oversized + "\n" +
		"after-oversized\n" +
		"tail-without-newline"
	tr := &StdioTransport{
		stderr: io.NopCloser(&byteReader{data: []byte(input), chunk: 17}),
	}
	tr.collectStderr()
	lines := tr.StderrTail()
	require.Len(t, lines, 5, "lines=%q", lines)
	assert.Equal(t, "Authorization: Bearer [redacted]", lines[0])
	assert.Equal(t, "plain-line", lines[1])
	assert.Equal(t, oversizedStderrLineNotice, lines[2])
	assert.Equal(t, "after-oversized", lines[3])
	assert.Equal(t, "tail-without-newline", lines[4], "EOF 时未换行的尾行也要保留")
}

func TestStderrStreamTailLineAndMaxLines(t *testing.T) {
	input := "tail-without-newline"
	tr := &StdioTransport{stderr: io.NopCloser(strings.NewReader(input))}
	tr.collectStderr()
	assert.Equal(t, []string{"tail-without-newline"}, tr.StderrTail())

	// 超过 20 行只保留最近 20 行。
	var b strings.Builder
	for i := 1; i <= 25; i++ {
		b.WriteString("line-")
		b.WriteString(strconv.Itoa(i))
		b.WriteString("\n")
	}
	tr = &StdioTransport{stderr: io.NopCloser(strings.NewReader(b.String()))}
	tr.collectStderr()
	lines := tr.StderrTail()
	require.Len(t, lines, maxStderrLines)
	assert.Equal(t, "line-6", lines[0])
	assert.Equal(t, "line-25", lines[len(lines)-1])

	// 超限行在块边界被丢弃，后续行继续输出；超限且无换行的尾行也记录一次提示。
	longChunk := strings.Repeat("B", maxStderrRawLineBytes+5)
	tr = &StdioTransport{stderr: io.NopCloser(strings.NewReader(longChunk + "\nok\n"))}
	tr.collectStderr()
	assert.Equal(t, []string{oversizedStderrLineNotice, "ok"}, tr.StderrTail())

	tr = &StdioTransport{stderr: io.NopCloser(strings.NewReader(longChunk))}
	tr.collectStderr()
	assert.Equal(t, []string{oversizedStderrLineNotice}, tr.StderrTail())
}
