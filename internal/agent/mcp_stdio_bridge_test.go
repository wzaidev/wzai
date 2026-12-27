package agent

// 本文件对应 Python 版 src/agent/mcp_stdio_bridge.py 的移植回归测试：
//   1. SSE 载荷解析、ForwardJSONRPCMessage 的 JSON/SSE/202/HTTP 错误/通知/无效 JSON/
//      网络失败/无代理直连行为；
//   2. RunBridge 端到端 NDJSON 并发转发、单行化输出、并发上限、EOF 取消排队任务，
//      以及环境变量读取优先级与超时解析。

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMCPStdioBridgeSSEAndForward(t *testing.T) {
	// ---- ① ParseSSEPayloads ----
	body := ": comment\n" +
		"event: message\n" +
		"data: {\"jsonrpc\":\"2.0\",\n" +
		"data: \"id\":1}\n" +
		"\n" +
		"data:   {\"id\":2}  \n" +
		"\n" +
		"data:\n" +
		"\n" +
		"data: trailing-no-blank"
	payloads := ParseSSEPayloads([]byte(body))
	require.Len(t, payloads, 3)
	assert.Equal(t, "{\"jsonrpc\":\"2.0\",\n\"id\":1}", string(payloads[0]), "多行 data: 用换行连接")
	assert.Equal(t, `{"id":2}`, string(payloads[1]), "去掉 data: 后的一个空格并 trim")
	assert.Equal(t, "trailing-no-blank", string(payloads[2]), "结尾无空行也会 flush")
	assert.Empty(t, ParseSSEPayloads(nil))

	// ---- ② ForwardJSONRPCMessage ----
	var mu sync.Mutex
	var gotAuth, gotAccept, gotCT, gotBody, gotMethod string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotMethod = r.Method
		gotAuth = r.Header.Get("Authorization")
		gotAccept = r.Header.Get("Accept")
		gotCT = r.Header.Get("Content-Type")
		gotBody = string(raw)
		mu.Unlock()
		var req map[string]any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		_ = dec.Decode(&req)
		method, _ := req["method"].(string)
		switch method {
		case "sse":
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			_, _ = io.WriteString(w, "data: {\"jsonrpc\":\"2.0\",\"id\":2,\"result\":\"a\"}\n\n"+
				"data: {\"jsonrpc\":\"2.0\",\"id\":3,\"result\":\"b\"}\n\n")
		case "accepted":
			w.WriteHeader(http.StatusAccepted)
		case "empty-json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "   \n")
		case "notify-fail":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "server boom")
		case "request-fail":
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "  "+strings.Repeat("错", 350)+"  ")
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`)
		}
	}))
	defer server.Close()

	// 无代理直连：即便环境里配置了不可用代理，本机 127.0.0.1 请求也必须成功。
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("ALL_PROXY", "http://127.0.0.1:1")

	initLine := []byte("  {\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\"} \n")
	resp := ForwardJSONRPCMessage(initLine, server.URL, "secret-token", 5*time.Second)
	require.Len(t, resp, 1)
	assert.Equal(t, `{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`, string(resp[0]))
	mu.Lock()
	assert.Equal(t, http.MethodPost, gotMethod)
	assert.Equal(t, "Bearer secret-token", gotAuth)
	assert.Equal(t, "application/json, text/event-stream", gotAccept)
	assert.Equal(t, "application/json", gotCT)
	assert.Equal(t, `{"jsonrpc":"2.0","id":1,"method":"initialize"}`, gotBody, "请求体应传 trim 后的原始行")
	mu.Unlock()

	// SSE 响应：解析出多个 payload。
	resp = ForwardJSONRPCMessage([]byte(`{"jsonrpc":"2.0","id":2,"method":"sse"}`), server.URL, "", 5*time.Second)
	require.Len(t, resp, 2)
	assert.Equal(t, `{"jsonrpc":"2.0","id":2,"result":"a"}`, string(resp[0]))
	assert.Equal(t, `{"jsonrpc":"2.0","id":3,"result":"b"}`, string(resp[1]))
	mu.Lock()
	assert.Equal(t, "", gotAuth, "token 为空时不得发送 Authorization")
	mu.Unlock()

	// 202 / 204 / 空响应体 ⇒ 无需写回载荷。
	assert.Empty(t, ForwardJSONRPCMessage([]byte(`{"jsonrpc":"2.0","id":4,"method":"accepted"}`), server.URL, "", 5*time.Second))
	assert.Empty(t, ForwardJSONRPCMessage([]byte(`{"jsonrpc":"2.0","id":5,"method":"empty-json"}`), server.URL, "", 5*time.Second))

	// 通知（无 id）遇到 HTTP 失败 ⇒ 静默丢弃（不返回错误载荷）。
	assert.Empty(t, ForwardJSONRPCMessage([]byte(`{"jsonrpc":"2.0","method":"notify-fail"}`), server.URL, "", 5*time.Second))
	// 只有 id=null 的通知同样不算请求。
	assert.Empty(t, ForwardJSONRPCMessage([]byte(`{"jsonrpc":"2.0","id":null,"method":"notify-fail"}`), server.URL, "", 5*time.Second))

	// 请求（带 id）遇到 HTTP 失败 ⇒ JSON-RPC error，状态码+detail[:300]。
	resp = ForwardJSONRPCMessage([]byte(`{"jsonrpc":"2.0","id":7,"method":"request-fail"}`), server.URL, "", 5*time.Second)
	require.Len(t, resp, 1)
	var errPayload map[string]any
	dec := json.NewDecoder(bytes.NewReader(resp[0]))
	dec.UseNumber()
	require.NoError(t, dec.Decode(&errPayload))
	assert.Equal(t, "2.0", errPayload["jsonrpc"])
	assert.Equal(t, "7", errPayload["id"].(json.Number).String())
	errObj, _ := errPayload["error"].(map[string]any)
	assert.Equal(t, "2.0", errPayload["jsonrpc"])
	assert.Equal(t, "-32000", errObj["code"].(json.Number).String())
	msg, _ := errObj["message"].(string)
	assert.Contains(t, msg, "MCP HTTP 桥接返回状态 502")
	assert.Contains(t, msg, strings.Repeat("错", 300))
	assert.NotContains(t, msg, strings.Repeat("错", 301), "detail 应截断到 300 字符")

	// 无效 JSON ⇒ -32700，id=null。
	resp = ForwardJSONRPCMessage([]byte(`{not json`), server.URL, "", 5*time.Second)
	require.Len(t, resp, 1)
	var parseErr map[string]any
	dec = json.NewDecoder(bytes.NewReader(resp[0]))
	dec.UseNumber()
	require.NoError(t, dec.Decode(&parseErr))
	assert.Nil(t, parseErr["id"])
	errObj, _ = parseErr["error"].(map[string]any)
	assert.Equal(t, "-32700", errObj["code"].(json.Number).String())
	assert.Contains(t, errObj["message"], "无效的 JSON-RPC 请求")
	assert.Empty(t, ForwardJSONRPCMessage([]byte("  \n"), server.URL, "", time.Second))

	// 网络失败：请求返回 -32000；通知静默返回空。
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	resp = ForwardJSONRPCMessage([]byte(`{"jsonrpc":"2.0","id":9,"method":"ping"}`), deadURL, "", 2*time.Second)
	require.Len(t, resp, 1)
	var netErr map[string]any
	dec = json.NewDecoder(bytes.NewReader(resp[0]))
	dec.UseNumber()
	require.NoError(t, dec.Decode(&netErr))
	errObj, _ = netErr["error"].(map[string]any)
	assert.Contains(t, errObj["message"], "MCP HTTP 桥接请求失败")
	assert.Empty(t, ForwardJSONRPCMessage([]byte(`{"jsonrpc":"2.0","method":"ping"}`), deadURL, "", 2*time.Second))
}

// bridgeCaptureWriter 是线程安全的输出捕获器，用于在 stdin 尚未 EOF 时等待响应写出。
type bridgeCaptureWriter struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	lines int
}

func (w *bridgeCaptureWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.buf.Write(p)
	w.lines += bytes.Count(p, []byte{'\n'})
	return n, err
}

func (w *bridgeCaptureWriter) lineCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.lines
}

func (w *bridgeCaptureWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func waitBridgeLines(t *testing.T, w *bridgeCaptureWriter, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if w.lineCount() >= want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("等待桥接响应写出 %d 行超时（当前 %d 行，输出 %q）", want, w.lineCount(), w.String())
}

// bridgeEchoServer 返回把请求 id/method 原样回显的测试 MCP HTTP 服务。
func bridgeEchoServer(t *testing.T, onRequest func(method string)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req map[string]any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		method, _ := req["method"].(string)
		if onRequest != nil {
			onRequest(method)
		}
		if method == "sse" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":\"s1\"}\n\n"+
				"data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":\"s2\"}\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": req["id"], "result": map[string]any{"method": method},
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestMCPStdioBridgeRunEnvAndCancelQueued(t *testing.T) {
	// ---- ① 环境变量读取 / 超时解析 ----
	t.Run("环境变量与超时", func(t *testing.T) {
		for _, k := range []string{EnvMCPBridgeURL, EnvMCPBridgeToken, EnvMCPBridgeTimeout,
			LegacyEnvMCPBridgeURL, LegacyEnvMCPBridgeToken, LegacyEnvMCPBridgeTimeout} {
			t.Setenv(k, "")
		}
		_, _, _, ok := readBridgeConfig()
		assert.False(t, ok, "没有 URL 时应报告未配置")
		assert.NotEqual(t, 0, MCPStdioBridgeMain(nil), "缺少 URL 时入口应返回非 0")

		// 旧别名 MAIBOT_MCP_BRIDGE_* 仍可读。
		t.Setenv(LegacyEnvMCPBridgeURL, " http://127.0.0.1:9999/mcp ")
		t.Setenv(LegacyEnvMCPBridgeToken, " legacy-token ")
		t.Setenv(LegacyEnvMCPBridgeTimeout, "2.5")
		url, token, timeout, ok := readBridgeConfig()
		require.True(t, ok)
		assert.Equal(t, "http://127.0.0.1:9999/mcp", url)
		assert.Equal(t, "legacy-token", token)
		assert.Equal(t, 2500*time.Millisecond, timeout)

		// WZAI_* 优先于旧别名。
		t.Setenv(EnvMCPBridgeURL, "http://127.0.0.1:1/mcp")
		t.Setenv(EnvMCPBridgeToken, "new-token")
		t.Setenv(EnvMCPBridgeTimeout, "1.5")
		url, token, timeout, ok = readBridgeConfig()
		require.True(t, ok)
		assert.Equal(t, "http://127.0.0.1:1/mcp", url)
		assert.Equal(t, "new-token", token)
		assert.Equal(t, 1500*time.Millisecond, timeout)

		assert.Equal(t, 60*time.Second, parseBridgeTimeout(""))
		assert.Equal(t, 60*time.Second, parseBridgeTimeout("abc"))
		assert.Equal(t, 60*time.Second, parseBridgeTimeout("NaN"))
		assert.Equal(t, 60*time.Second, parseBridgeTimeout("+Inf"))
		assert.Equal(t, time.Second, parseBridgeTimeout("0.2"), "小于 1 秒按 1 秒下限")
		assert.Equal(t, 1500*time.Millisecond, parseBridgeTimeout("1.5"))
	})

	// ---- ② RunBridge 基本 NDJSON 转发 + SSE 单行化输出 ----
	t.Run("端到端转发与单行化", func(t *testing.T) {
		var auths []string
		var mu sync.Mutex
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			auths = append(auths, r.Header.Get("Authorization"))
			mu.Unlock()
			raw, _ := io.ReadAll(r.Body)
			var req map[string]any
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.UseNumber()
			_ = dec.Decode(&req)
			method, _ := req["method"].(string)
			if method == "sse" {
				w.Header().Set("Content-Type", "text/event-stream")
				// 多行 JSON 载荷会被压成单行（数据值内部换行变空格，仍是合法 JSON）。
				_, _ = io.WriteString(w, "data: {\"jsonrpc\":\"2.0\",\"id\":3,\n"+
					"data: \"result\":\"s1\"}\n\n"+
					"data: {\"jsonrpc\":\"2.0\",\"id\":3,\"result\":\"s2\"}\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req["id"], "result": map[string]any{"method": method},
			})
		}))
		defer srv.Close()

		input := "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"a\"}\n" +
			"\n" +
			"   \n" +
			"{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"b\"}\n" +
			"{\"jsonrpc\":\"2.0\",\"id\":3,\"method\":\"sse\"}\n"
		// 保持 stdin 打开直到响应写出（EOF 会按设计取消尚未开始的排队任务）。
		pr, pw := io.Pipe()
		out := &bridgeCaptureWriter{}
		done := make(chan int, 1)
		go func() { done <- RunBridge(srv.URL, "tok", 5*time.Second, pr, out, 2) }()
		_, err := io.WriteString(pw, input)
		require.NoError(t, err)
		waitBridgeLines(t, out, 4)
		require.NoError(t, pw.Close())
		code := <-done
		assert.Equal(t, 0, code)
		lines := splitLinesLikePython(strings.TrimSuffix(out.String(), "\n"))
		// 3 个请求：a/b 各 1 行 + sse 响应被拆成 2 个 payload ⇒ 共 4 行输出。
		require.Len(t, lines, 4, "输出 %q", out.String())
		ids := map[string]int{}
		for _, line := range lines {
			var m map[string]any
			dec := json.NewDecoder(strings.NewReader(line))
			dec.UseNumber()
			require.NoError(t, dec.Decode(&m), "输出每一行必须是合法单行 JSON: %q", line)
			if id, ok := m["id"].(json.Number); ok {
				ids[id.String()]++
			}
		}
		assert.Equal(t, 1, ids["1"])
		assert.Equal(t, 1, ids["2"])
		assert.Equal(t, 2, ids["3"], "SSE 两个 payload id 都是 3，且每个 payload 被压成单行")
		mu.Lock()
		require.Len(t, auths, 3)
		for _, a := range auths {
			assert.Equal(t, "Bearer tok", a)
		}
		mu.Unlock()
	})

	// ---- ③ 并发上限：workers=2 时最多 2 个请求同时在途，并能真正并发 ----
	t.Run("并发上限", func(t *testing.T) {
		var current atomic.Int32
		var maxSeen atomic.Int32
		var once sync.Once
		both := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var req map[string]any
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.UseNumber()
			_ = dec.Decode(&req)
			cur := current.Add(1)
			for {
				old := maxSeen.Load()
				if cur <= old || maxSeen.CompareAndSwap(old, cur) {
					break
				}
			}
			if cur >= 2 {
				once.Do(func() { close(both) })
			}
			select {
			case <-both:
			case <-time.After(time.Second):
			}
			current.Add(-1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req["id"], "result": "ok"})
		}))
		defer srv.Close()

		var in strings.Builder
		for i := 1; i <= 5; i++ {
			in.WriteString(`{"jsonrpc":"2.0","id":`)
			in.WriteString(string(rune('0' + i)))
			in.WriteString(`,"method":"work"}` + "\n")
		}
		pr, pw := io.Pipe()
		out := &bridgeCaptureWriter{}
		done := make(chan int, 1)
		go func() { done <- RunBridge(srv.URL, "", 5*time.Second, pr, out, 2) }()
		_, err := io.WriteString(pw, in.String())
		require.NoError(t, err)
		waitBridgeLines(t, out, 5)
		require.NoError(t, pw.Close())
		code := <-done
		assert.Equal(t, 0, code)
		assert.LessOrEqual(t, maxSeen.Load(), int32(2), "并发请求数不得超过 workers")
		assert.Equal(t, int32(2), maxSeen.Load(), "两个 worker 应真正并发处理")
		assert.Equal(t, 5, len(splitLinesLikePython(strings.TrimSuffix(out.String(), "\n"))))
	})

	// ---- ④ EOF 后取消尚未开始的排队任务（只等在途请求完成）----
	t.Run("EOF取消排队任务", func(t *testing.T) {
		if testing.Short() {
			t.Skip("short mode")
		}
		release := make(chan struct{})
		started := make(chan struct{})
		var startedOnce sync.Once
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var req map[string]any
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.UseNumber()
			_ = dec.Decode(&req)
			startedOnce.Do(func() { close(started) })
			<-release
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req["id"], "result": "done"})
		}))
		defer srv.Close()

		pr, pw := io.Pipe()
		var out bytes.Buffer
		done := make(chan int, 1)
		go func() {
			done <- RunBridge(srv.URL, "", 5*time.Second, pr, &out, 1)
		}()
		// 先只写第一行，等 worker 确认已开始处理它（避免 EOF 先于 worker 启动的竞态）。
		_, err := io.WriteString(pw, `{"jsonrpc":"2.0","id":1,"method":"hold"}`+"\n")
		require.NoError(t, err)
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("首个请求未在限定时间内开始处理")
		}
		// 再写入排队任务并关闭 stdin。
		_, err = io.WriteString(pw, `{"jsonrpc":"2.0","id":2,"method":"hold"}`+"\n"+`{"jsonrpc":"2.0","id":3,"method":"hold"}`+"\n")
		require.NoError(t, err)
		require.NoError(t, pw.Close())
		// 放行首个请求：RunBridge 只应为它写出响应，排队任务被取消。
		close(release)
		select {
		case code := <-done:
			assert.Equal(t, 0, code)
		case <-time.After(3 * time.Second):
			t.Fatal("RunBridge 未在限定时间内退出")
		}
		lines := splitLinesLikePython(strings.TrimSuffix(out.String(), "\n"))
		require.Len(t, lines, 1, "EOF 后未开始的排队任务应被取消，只输出在途请求的响应: %q", out.String())
		var resp map[string]any
		sc := bufio.NewScanner(strings.NewReader(lines[0]))
		require.True(t, sc.Scan())
		dec := json.NewDecoder(strings.NewReader(sc.Text()))
		dec.UseNumber()
		require.NoError(t, dec.Decode(&resp))
		assert.Equal(t, "1", resp["id"].(json.Number).String())
	})
}
