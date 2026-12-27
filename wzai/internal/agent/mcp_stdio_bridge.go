package agent

// 本文件对应 Python 版 src/agent/mcp_stdio_bridge.py（MaiBot v1.5.0）：
// 独立的 stdio ↔ Streamable HTTP MCP 桥接进程。
//
// 当外部 ACP Agent 未声明 mcpCapabilities.http 能力时，由宿主自动作为标准
// ACP stdio MCP 服务器挂载；通过环境变量读取目标地址与 Bearer 令牌
// （不经命令行参数传递，防止进程列表泄露）。请求强制绕过系统/环境变量代理
// 直连本机回环，并以有界 worker 池并发转发避免多工具调用队头阻塞。
//
// 命名约定：wzai 侧主用 WZAI_MCP_BRIDGE_*，同时向后兼容上游别名 MAIBOT_MCP_BRIDGE_*。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// MCP stdio 桥接环境变量名（WZAI_* 为主，MAIBOT_* 为兼容旧别名）。
const (
	EnvMCPBridgeURL             = "WZAI_MCP_BRIDGE_URL"
	EnvMCPBridgeToken           = "WZAI_MCP_BRIDGE_TOKEN"
	EnvMCPBridgeTimeout         = "WZAI_MCP_BRIDGE_TIMEOUT"
	LegacyEnvMCPBridgeURL       = "MAIBOT_MCP_BRIDGE_URL"
	LegacyEnvMCPBridgeToken     = "MAIBOT_MCP_BRIDGE_TOKEN"
	LegacyEnvMCPBridgeTimeout   = "MAIBOT_MCP_BRIDGE_TIMEOUT"
	defaultMCPBridgeTimeout     = 60 * time.Second
	maxConcurrentBridgeRequests = 8
	bridgeQueueMultiplier       = 4
)

// mcpBridgeHTTPClient 显式不设置 Proxy（Go 中 Proxy=nil 表示不使用任何代理），
// 避免 HTTP_PROXY / ALL_PROXY / 系统代理劫持 127.0.0.1 本机 MCP 回连。
var mcpBridgeHTTPClient = &http.Client{
	Transport: &http.Transport{Proxy: nil},
}

// ParseSSEPayloads 从 text/event-stream 响应体中提取所有非空 JSON-RPC data 载荷。
//
// 多行 data: 以 "\n" 连接；空行分隔事件；结尾未跟空行的事件也会 flush。
func ParseSSEPayloads(body []byte) [][]byte {
	payloads := [][]byte{}
	var eventData []string
	flush := func() {
		if len(eventData) == 0 {
			return
		}
		joined := strings.TrimSpace(strings.Join(eventData, "\n"))
		eventData = eventData[:0]
		if joined != "" {
			payloads = append(payloads, []byte(joined))
		}
	}
	for _, rawLine := range splitLinesLikePython(string(body)) {
		if rawLine == "" {
			flush()
			continue
		}
		if strings.HasPrefix(rawLine, "data:") {
			eventData = append(eventData, strings.TrimLeft(rawLine[5:], " "))
		}
	}
	flush()
	return payloads
}

func makeJSONRPCErrorPayload(requestID any, message string, code int) []byte {
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      requestID,
		"error":   map[string]any{"code": code, "message": message},
	}
	data, err := json.Marshal(payload)
	if err != nil {
		// 仅当 id 含有不可序列化类型时才会出现；回退成 null id，绝不能因此崩溃。
		data, _ = json.Marshal(map[string]any{
			"jsonrpc": "2.0", "id": nil,
			"error": map[string]any{"code": code, "message": message},
		})
	}
	return data
}

func decodeJSONValueUseNumber(data []byte) (any, error) {
	var out any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

// ForwardJSONRPCMessage 将单条 NDJSON MCP 消息 POST 到 Streamable HTTP 端点，
// 并返回需要写回 stdout 的载荷列表。对应 Python 版 forward_jsonrpc_message。
func ForwardJSONRPCMessage(rawLine []byte, url, token string, timeout time.Duration) [][]byte {
	stripped := bytes.TrimSpace(rawLine)
	if len(stripped) == 0 {
		return nil
	}
	if timeout <= 0 {
		timeout = defaultMCPBridgeTimeout
	}
	parsed, err := decodeJSONValueUseNumber(stripped)
	if err != nil {
		return [][]byte{makeJSONRPCErrorPayload(nil, "无效的 JSON-RPC 请求："+err.Error(), -32700)}
	}
	hasID := false
	var requestID any
	if obj, ok := parsed.(map[string]any); ok {
		if id, exists := obj["id"]; exists && id != nil {
			hasID = true
			requestID = id
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(stripped))
	if err != nil {
		if !hasID {
			return nil
		}
		return [][]byte{makeJSONRPCErrorPayload(requestID, "MCP HTTP 桥接请求失败："+err.Error(), -32000)}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := mcpBridgeHTTPClient.Do(req)
	if err != nil {
		if !hasID {
			return nil
		}
		return [][]byte{makeJSONRPCErrorPayload(requestID, "MCP HTTP 桥接请求失败："+err.Error(), -32000)}
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()
	// urllib 对 >=400 抛 HTTPError；这里按相同口径把非 2xx 视作 HTTP 错误。
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if !hasID {
			return nil
		}
		detailBytes, _ := io.ReadAll(resp.Body)
		detail := strings.TrimSpace(string(detailBytes))
		summary := fmt.Sprintf("MCP HTTP 桥接返回状态 %d", resp.StatusCode)
		if detail != "" {
			summary += "：" + truncateRunes(detail, 300)
		}
		return [][]byte{makeJSONRPCErrorPayload(requestID, summary, -32000)}
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		if !hasID {
			return nil
		}
		return [][]byte{makeJSONRPCErrorPayload(requestID, "MCP HTTP 桥接请求失败："+err.Error(), -32000)}
	}
	if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent || len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(contentType, "text/event-stream") {
		return ParseSSEPayloads(body)
	}
	return [][]byte{bytes.TrimSpace(body)}
}

// collapseJSONRPCPayloadLines 把多行载荷压成单行（与 Python b" ".join(payload.splitlines()).strip() 对应）。
func collapseJSONRPCPayloadLines(payload []byte) string {
	lines := splitLinesLikePython(string(payload))
	return strings.TrimSpace(strings.Join(lines, " "))
}

// RunBridge 是主循环：持续从 in 读取 NDJSON 并受限并发转发到本机 MCP HTTP 服务。
//
// in/out 为 nil 时使用 os.Stdin/os.Stdout；timeout<=0 时使用默认 60s；
// maxWorkers<=0 时按默认值 8。返回值 0 与 Python 版保持一致。
func RunBridge(url, token string, timeout time.Duration, in io.Reader, out io.Writer, maxWorkers int) int {
	if in == nil {
		in = os.Stdin
	}
	if out == nil {
		out = os.Stdout
	}
	if timeout <= 0 {
		timeout = defaultMCPBridgeTimeout
	}
	workers := maxWorkers
	if workers <= 0 {
		workers = maxConcurrentBridgeRequests
	}
	queueSize := workers * bridgeQueueMultiplier
	if queueSize < 1 {
		queueSize = 1
	}

	var writeMu sync.Mutex
	bufferedOut := bufio.NewWriter(out)
	writePayloads := func(responses [][]byte) {
		if len(responses) == 0 {
			return
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		for _, payload := range responses {
			singleLine := collapseJSONRPCPayloadLines(payload)
			if singleLine == "" {
				continue
			}
			_, _ = bufferedOut.WriteString(singleLine + "\n")
		}
		_ = bufferedOut.Flush()
	}

	jobs := make(chan []byte, queueSize)
	var cancelQueued atomic.Bool
	var wg sync.WaitGroup
	dispatchOne := func(lineBytes []byte) {
		defer func() {
			if r := recover(); r != nil {
				// 兜底捕获未预期 panic，尽量按 JSON-RPC 请求语义返回错误，避免异常静默丢失。
				var reqID any
				hasID := false
				if parsed, err := decodeJSONValueUseNumber(bytes.TrimSpace(lineBytes)); err == nil {
					if obj, ok := parsed.(map[string]any); ok {
						if id, exists := obj["id"]; exists && id != nil {
							hasID = true
							reqID = id
						}
					}
				}
				if hasID {
					writePayloads([][]byte{
						makeJSONRPCErrorPayload(reqID, fmt.Sprintf("MCP stdio 桥接内部异常：%v", r), -32000),
					})
				}
			}
		}()
		responses := ForwardJSONRPCMessage(lineBytes, url, token, timeout)
		writePayloads(responses)
	}

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for rawLine := range jobs {
				if cancelQueued.Load() {
					continue
				}
				dispatchOne(rawLine)
			}
		}()
	}

	reader := bufio.NewReader(in)
	for {
		rawLine, err := reader.ReadBytes('\n')
		if len(rawLine) > 0 {
			if len(bytes.TrimSpace(rawLine)) > 0 {
				jobs <- rawLine
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			// 读入流错误：与 Python for raw_line in in_stream 抛错一致，先收尾再暴露错误。
			cancelQueued.Store(true)
			close(jobs)
			wg.Wait()
			_ = bufferedOut.Flush()
			return 1
		}
	}
	// stdin 到达 EOF 后取消尚未开始执行的排队任务，仅等待已在途请求结束。
	cancelQueued.Store(true)
	close(jobs)
	wg.Wait()
	writeMu.Lock()
	_ = bufferedOut.Flush()
	writeMu.Unlock()
	return 0
}

func bridgeEnvValue(primary, legacy string) string {
	if v := strings.TrimSpace(os.Getenv(primary)); v != "" {
		return v
	}
	return strings.TrimSpace(os.Getenv(legacy))
}

func parseBridgeTimeout(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultMCPBridgeTimeout
	}
	parsed, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
		return defaultMCPBridgeTimeout
	}
	if parsed < 1.0 {
		parsed = 1.0
	}
	return time.Duration(parsed * float64(time.Second))
}

func readBridgeConfig() (url, token string, timeout time.Duration, ok bool) {
	url = bridgeEnvValue(EnvMCPBridgeURL, LegacyEnvMCPBridgeURL)
	if url == "" {
		return "", "", 0, false
	}
	token = bridgeEnvValue(EnvMCPBridgeToken, LegacyEnvMCPBridgeToken)
	rawTimeout := bridgeEnvValue(EnvMCPBridgeTimeout, LegacyEnvMCPBridgeTimeout)
	if rawTimeout == "" {
		rawTimeout = "60"
	}
	return url, token, parseBridgeTimeout(rawTimeout), true
}

// MCPStdioBridgeMain 是桥接进程入口（对应 Python 版 main()）。
// argv 预留但当前不使用；返回退出码：0 成功，2 缺少 URL 配置。
func MCPStdioBridgeMain(argv []string) int {
	_ = argv
	url, token, timeout, ok := readBridgeConfig()
	if !ok {
		_, _ = fmt.Fprintf(os.Stderr, "缺少环境变量 %s，无法启动 wzai MCP stdio 桥接。\n", EnvMCPBridgeURL)
		return 2
	}
	return RunBridge(url, token, timeout, os.Stdin, os.Stdout, maxConcurrentBridgeRequests)
}
