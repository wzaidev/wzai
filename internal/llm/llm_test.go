package llm

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/maibot/maibot/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// think 标签常量：用十六进制转义表示尖括号，避免源码在文本通道中被归一化。
const (
	thinkOpen  = "\x3cthink\x3e"
	thinkClose = "\x3c/response\x3e"
)

// chatOKBody 是一份包含文本、推理、工具调用与缓存用量的标准响应。
const chatOKBody = `{
  "id": "resp-1",
  "model": "gpt-test",
  "choices": [
    {
      "index": 0,
      "message": {
        "role": "assistant",
        "content": "hello",
        "reasoning_content": "native reasoning",
        "tool_calls": [
          {"id": "call-1", "type": "function", "function": {"name": "do_it", "arguments": "{\"x\":1}"}}
        ]
      },
      "finish_reason": "tool_calls"
    }
  ],
  "usage": {
    "prompt_tokens": 100,
    "completion_tokens": 20,
    "total_tokens": 120,
    "prompt_tokens_details": {"cached_tokens": 30}
  }
}`

// captureServer 启动一个记录请求的 httptest 服务。
func captureServer(t *testing.T, status int, body string) (*httptest.Server, <-chan *http.Request) {
	t.Helper()
	ch := make(chan *http.Request, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(data))
		ch <- r.Clone(r.Context())
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, ch
}

// baseProvider 构造无鉴权测试提供方。
func baseProvider(name, baseURL string) config.APIProvider {
	return config.APIProvider{
		Name:     name,
		BaseURL:  baseURL,
		APIKey:   "sk-test",
		AuthType: config.AuthNone,
		Timeout:  5,
	}
}

func modelNames(models []config.ModelInfo) []string {
	out := make([]string, 0, len(models))
	for _, m := range models {
		out = append(out, m.Name)
	}
	return out
}

// TestChatResponseJSON 覆盖带 markdown 围栏的 JSON 解析。
func TestChatResponseJSON(t *testing.T) {
	fenced := &ChatResponse{Content: "```json\n{\"answer\": 42, \"ok\": true}\n```"}
	out, err := fenced.JSON()
	require.NoError(t, err)
	assert.Equal(t, float64(42), out["answer"])
	assert.Equal(t, true, out["ok"])

	plain := &ChatResponse{Content: "{\"name\":\"mai\"}"}
	out, err = plain.JSON()
	require.NoError(t, err)
	assert.Equal(t, "mai", out["name"])

	_, err = (&ChatResponse{Content: "not-json"}).JSON()
	require.Error(t, err)
}

// TestStripCodeFence 覆盖各种代码围栏形态。
func TestStripCodeFence(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"fenced-json", "```json\n{\"a\":1}\n```", "{\"a\":1}"},
		{"fenced-plain", "```\n{\"a\":1}\n```", "{\"a\":1}"},
		{"no-fence", "{\"a\":1}", "{\"a\":1}"},
		{"unclosed", "```json\n{\"a\":1}", "{\"a\":1}"},
		{"single-line", "```{\"a\":1}```", "{\"a\":1}"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, stripCodeFence(tc.in))
		})
	}
}

// TestThinkTag 覆盖 think 标签的抽取与剥离。
func TestThinkTag(t *testing.T) {
	content := "你好 " + thinkOpen + "这是推理" + thinkClose + "这是正文"
	assert.Equal(t, "这是推理", extractThinkTag(content))
	assert.Equal(t, "你好 这是正文", stripThinkTag(content))

	// 多个 think 块：只抽取第一个，全部剥离。
	multi := "a " + thinkOpen + "r1" + thinkClose + "b " + thinkOpen + "r2" + thinkClose + "c"
	assert.Equal(t, "r1", extractThinkTag(multi))
	assert.Equal(t, "a b c", stripThinkTag(multi))

	// 无标签时保持原样。
	assert.Equal(t, "", extractThinkTag("普通文本"))
	assert.Equal(t, "普通文本", stripThinkTag("普通文本"))

	// 未闭合标签不抽取。
	assert.Equal(t, "", extractThinkTag("前缀 "+thinkOpen+"没有闭合"))
}

// TestSplitModel 覆盖 provider/model 拆分。
func TestSplitModel(t *testing.T) {
	cases := []struct {
		in       string
		provider string
		model    string
	}{
		{"openai/gpt-4o", "openai", "gpt-4o"},
		{"gpt-4o", "", "gpt-4o"},
		{"/model", "", "/model"},
		{"a/b/c", "a", "b/c"},
	}
	for _, tc := range cases {
		p, m := SplitModel(tc.in)
		assert.Equal(t, tc.provider, p, tc.in)
		assert.Equal(t, tc.model, m, tc.in)
	}
}

// TestDecodeToolArgs 覆盖工具参数的各种容错解析。
func TestDecodeToolArgs(t *testing.T) {
	t.Run("object", func(t *testing.T) {
		out, err := DecodeToolArgs(json.RawMessage(`{"a":1,"b":"x"}`))
		require.NoError(t, err)
		assert.Equal(t, float64(1), out["a"])
		assert.Equal(t, "x", out["b"])
	})

	t.Run("double-encoded", func(t *testing.T) {
		out, err := DecodeToolArgs(json.RawMessage(`"{\"a\":2}"`))
		require.NoError(t, err)
		assert.Equal(t, float64(2), out["a"])
	})

	t.Run("trailing-comma", func(t *testing.T) {
		out, err := DecodeToolArgs(json.RawMessage(`{"a":1,}`))
		require.NoError(t, err)
		assert.Equal(t, float64(1), out["a"])
	})

	t.Run("nested-trailing-comma", func(t *testing.T) {
		out, err := DecodeToolArgs(json.RawMessage(`{"a":[1,2,],"b":{"c":3,},}`))
		require.NoError(t, err)
		inner, ok := out["b"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, float64(3), inner["c"])
	})

	t.Run("fenced", func(t *testing.T) {
		out, err := DecodeToolArgs(json.RawMessage("```json\n{\"a\":3}\n```"))
		require.NoError(t, err)
		assert.Equal(t, float64(3), out["a"])
	})

	t.Run("empty", func(t *testing.T) {
		out, err := DecodeToolArgs(json.RawMessage("   "))
		require.NoError(t, err)
		assert.Empty(t, out)
	})

	t.Run("invalid", func(t *testing.T) {
		_, err := DecodeToolArgs(json.RawMessage(`{bad`))
		require.Error(t, err)
	})
}

// TestOpenAIClientChat 覆盖 Chat 正常路径、请求构造与用量映射。
func TestOpenAIClientChat(t *testing.T) {
	srv, reqCh := captureServer(t, http.StatusOK, chatOKBody)
	client := NewOpenAIClient(baseProvider("p1", srv.URL))

	resp, err := client.Chat(&ChatRequest{Messages: []ContentMessage{UserText("hi")}})
	require.NoError(t, err)

	req := <-reqCh
	assert.Equal(t, http.MethodPost, req.Method)
	assert.Equal(t, "/v1/chat/completions", req.URL.Path)
	assert.Equal(t, "application/json", req.Header.Get("Content-Type"))

	body, err := io.ReadAll(req.Body)
	require.NoError(t, err)
	var sent struct {
		Model    string `json:"model"`
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(body, &sent))
	// 未显式指定模型时回退提供方名（Manager 会注入 model_identifier）。
	assert.Equal(t, "p1", sent.Model)
	require.Len(t, sent.Messages, 1)
	assert.Equal(t, "user", sent.Messages[0].Role)
	assert.Equal(t, "hi", sent.Messages[0].Content)

	assert.Equal(t, "hello", resp.Content)
	assert.Equal(t, "native reasoning", resp.Reasoning)
	assert.Equal(t, "gpt-test", resp.Model)
	assert.Equal(t, "p1", resp.Provider)
	assert.Equal(t, "resp-1", resp.ResponseID)
	assert.Equal(t, "tool_calls", resp.FinishReason)
	assert.NotEmpty(t, resp.Raw)

	require.Len(t, resp.ToolCalls, 1)
	assert.Equal(t, "call-1", resp.ToolCalls[0].ID)
	assert.Equal(t, "do_it", resp.ToolCalls[0].Name)
	assert.JSONEq(t, `{"x":1}`, string(resp.ToolCalls[0].Arguments))

	assert.Equal(t, 100, resp.Usage.PromptTokens)
	assert.Equal(t, 20, resp.Usage.CompletionTokens)
	assert.Equal(t, 120, resp.Usage.TotalTokens)
	assert.Equal(t, 30, resp.Usage.CacheHitTokens)
	assert.Equal(t, 70, resp.Usage.CacheMissTokens)
	assert.True(t, resp.Usage.CacheReported)
}

// TestOpenAIClientChatBaseURLWithV1 覆盖 base_url 已包含 /v1 的情况。
func TestOpenAIClientChatBaseURLWithV1(t *testing.T) {
	srv, reqCh := captureServer(t, http.StatusOK, chatOKBody)
	client := NewOpenAIClient(baseProvider("p1", srv.URL+"/v1"))

	_, err := client.Chat(&ChatRequest{Messages: []ContentMessage{UserText("hi")}})
	require.NoError(t, err)
	req := <-reqCh
	assert.Equal(t, "/v1/chat/completions", req.URL.Path)
}

// TestOpenAIClientExtractsThinkTag 覆盖响应正文中的 think 标签处理。
func TestOpenAIClientExtractsThinkTag(t *testing.T) {
	body := `{"id":"r","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"prefix ` +
		thinkOpen + `inner` + thinkClose + `answer"},"finish_reason":"stop"}]}`
	srv, _ := captureServer(t, http.StatusOK, body)
	client := NewOpenAIClient(baseProvider("p1", srv.URL))

	resp, err := client.Chat(&ChatRequest{Messages: []ContentMessage{UserText("hi")}})
	require.NoError(t, err)
	assert.Equal(t, "inner", resp.Reasoning)
	assert.Equal(t, "prefix answer", resp.Content)
}

// TestOpenAIClientErrorClassification 覆盖 HTTP 状态码到错误分类的映射。
func TestOpenAIClientErrorClassification(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		wantKind ErrorKind
		retry    bool
	}{
		{"rate-limit", http.StatusTooManyRequests, ErrRateLimit, true},
		{"auth", http.StatusUnauthorized, ErrAuth, false},
		{"forbidden", http.StatusForbidden, ErrAuth, false},
		{"bad-request", http.StatusBadRequest, ErrBadRequest, false},
		{"server", http.StatusInternalServerError, ErrServer, true},
		{"gateway-timeout", http.StatusGatewayTimeout, ErrTimeout, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := captureServer(t, tc.status, `{"error":{"message":"boom"}}`)
			client := NewOpenAIClient(baseProvider("p1", srv.URL))

			_, err := client.Chat(&ChatRequest{Messages: []ContentMessage{UserText("hi")}})
			require.Error(t, err)
			var llmErr *Error
			require.True(t, errors.As(err, &llmErr))
			assert.Equal(t, tc.wantKind, llmErr.Kind)
			assert.Equal(t, tc.status, llmErr.StatusCode)
			assert.Equal(t, tc.retry, llmErr.Retryable())
		})
	}
}

// TestOpenAIClientBodyLevelError 覆盖 200 响应中携带 error 字段的情况。
func TestOpenAIClientBodyLevelError(t *testing.T) {
	srv, _ := captureServer(t, http.StatusOK, `{"error":{"message":"model not found"}}`)
	client := NewOpenAIClient(baseProvider("p1", srv.URL))

	_, err := client.Chat(&ChatRequest{Messages: []ContentMessage{UserText("hi")}})
	require.Error(t, err)
	var llmErr *Error
	require.True(t, errors.As(err, &llmErr))
	assert.Equal(t, ErrServer, llmErr.Kind)
}

// TestOpenAIClientAuth 覆盖 header/query/bearer/none 四种鉴权方式。
func TestOpenAIClientAuth(t *testing.T) {
	t.Run("bearer-default", func(t *testing.T) {
		srv, reqCh := captureServer(t, http.StatusOK, chatOKBody)
		p := baseProvider("p1", srv.URL)
		p.AuthType = ""
		client := NewOpenAIClient(p)

		_, err := client.Chat(&ChatRequest{Messages: []ContentMessage{UserText("hi")}})
		require.NoError(t, err)
		req := <-reqCh
		assert.Equal(t, "Bearer sk-test", req.Header.Get("Authorization"))
	})

	t.Run("header-with-prefix", func(t *testing.T) {
		srv, reqCh := captureServer(t, http.StatusOK, chatOKBody)
		p := baseProvider("p1", srv.URL)
		p.AuthType = config.AuthHeader
		p.AuthHeaderName = "X-Api-Key"
		p.AuthHeaderPrefix = "Token"
		client := NewOpenAIClient(p)

		_, err := client.Chat(&ChatRequest{Messages: []ContentMessage{UserText("hi")}})
		require.NoError(t, err)
		req := <-reqCh
		assert.Equal(t, "Token sk-test", req.Header.Get("X-Api-Key"))
		assert.Empty(t, req.Header.Get("Authorization"))
	})

	t.Run("header-without-prefix", func(t *testing.T) {
		srv, reqCh := captureServer(t, http.StatusOK, chatOKBody)
		p := baseProvider("p1", srv.URL)
		p.AuthType = config.AuthHeader
		p.AuthHeaderName = "X-Api-Key"
		client := NewOpenAIClient(p)

		_, err := client.Chat(&ChatRequest{Messages: []ContentMessage{UserText("hi")}})
		require.NoError(t, err)
		req := <-reqCh
		assert.Equal(t, "sk-test", req.Header.Get("X-Api-Key"))
	})

	t.Run("query", func(t *testing.T) {
		srv, reqCh := captureServer(t, http.StatusOK, chatOKBody)
		p := baseProvider("p1", srv.URL)
		p.AuthType = config.AuthQuery
		p.AuthQueryName = "api_key"
		client := NewOpenAIClient(p)

		_, err := client.Chat(&ChatRequest{Messages: []ContentMessage{UserText("hi")}})
		require.NoError(t, err)
		req := <-reqCh
		assert.Equal(t, "sk-test", req.URL.Query().Get("api_key"))
		assert.Empty(t, req.Header.Get("Authorization"))
	})

	t.Run("none", func(t *testing.T) {
		srv, reqCh := captureServer(t, http.StatusOK, chatOKBody)
		p := baseProvider("p1", srv.URL)
		p.AuthType = config.AuthNone
		client := NewOpenAIClient(p)

		_, err := client.Chat(&ChatRequest{Messages: []ContentMessage{UserText("hi")}})
		require.NoError(t, err)
		req := <-reqCh
		assert.Empty(t, req.Header.Get("Authorization"))
		assert.Empty(t, req.URL.Query().Get("api_key"))
	})

	t.Run("default-headers-org-project", func(t *testing.T) {
		srv, reqCh := captureServer(t, http.StatusOK, chatOKBody)
		p := baseProvider("p1", srv.URL)
		p.AuthType = config.AuthBearer
		p.DefaultHeaders = map[string]string{"X-Custom": "custom"}
		p.Organization = "org-1"
		p.Project = "proj-1"
		client := NewOpenAIClient(p)

		_, err := client.Chat(&ChatRequest{Messages: []ContentMessage{UserText("hi")}})
		require.NoError(t, err)
		req := <-reqCh
		assert.Equal(t, "Bearer sk-test", req.Header.Get("Authorization"))
		assert.Equal(t, "custom", req.Header.Get("X-Custom"))
		assert.Equal(t, "org-1", req.Header.Get("OpenAI-Organization"))
		assert.Equal(t, "proj-1", req.Header.Get("OpenAI-Project"))
	})
}

// TestOpenAIClientEmbed 覆盖 embeddings 端点与向量解析。
func TestOpenAIClientEmbed(t *testing.T) {
	srv, reqCh := captureServer(t, http.StatusOK, `{"data":[{"embedding":[0.5,0.25]},{"embedding":[1.5]}]}`)
	client := NewOpenAIClient(baseProvider("emb", srv.URL))

	vecs, err := client.Embed([]string{"a", "b"})
	require.NoError(t, err)
	require.Len(t, vecs, 2)
	require.Len(t, vecs[0], 2)
	assert.InDelta(t, 0.5, float64(vecs[0][0]), 1e-6)
	assert.InDelta(t, 0.25, float64(vecs[0][1]), 1e-6)
	require.Len(t, vecs[1], 1)
	assert.InDelta(t, 1.5, float64(vecs[1][0]), 1e-6)

	req := <-reqCh
	assert.Equal(t, "/v1/embeddings", req.URL.Path)
	body, err := io.ReadAll(req.Body)
	require.NoError(t, err)
	var sent struct {
		Model string   `json:"model"`
		Input []string `json:"input"`
	}
	require.NoError(t, json.Unmarshal(body, &sent))
	assert.Equal(t, "emb", sent.Model)
	assert.Equal(t, []string{"a", "b"}, sent.Input)
}

// TestOpenAIClientListModels 覆盖模型列表探测。
func TestOpenAIClientListModels(t *testing.T) {
	srv, reqCh := captureServer(t, http.StatusOK, `{"data":[{"id":"m1"},{"id":"m2"}]}`)
	p := baseProvider("p1", srv.URL)
	p.ModelListEndpoint = "/models"
	client := NewOpenAIClient(p)

	names, err := client.ListModels()
	require.NoError(t, err)
	assert.Equal(t, []string{"m1", "m2"}, names)

	req := <-reqCh
	assert.Equal(t, http.MethodGet, req.Method)
	assert.Equal(t, "/v1/models", req.URL.Path)
}

// TestManagerResolveFallback 覆盖任务模型回退链：任务 -> utils -> 任意 llm。
func TestManagerResolveFallback(t *testing.T) {
	cfg := &config.ModelConfig{
		Models: []config.ModelInfo{
			{Name: "m1", ModelType: "llm", APIProvider: "p"},
			{Name: "m2", ModelType: "llm", APIProvider: "p"},
			{Name: "e1", ModelType: "embedding", APIProvider: "p"},
		},
		ModelTaskConfig: config.ModelTaskConfig{
			Utils:   config.TaskConfig{ModelList: []string{"m1"}},
			Replyer: config.TaskConfig{},
		},
	}
	m := NewManager(cfg)

	orders := m.Orders("replyer")
	require.Len(t, orders, 1)
	assert.Equal(t, "m1", orders[0].Name)

	// 清空 utils 后回退到任意 llm 模型（不含 embedding）。
	cfg.ModelTaskConfig.Utils = config.TaskConfig{}
	orders = m.Orders("replyer")
	assert.Equal(t, []string{"m1", "m2"}, modelNames(orders))
}

// TestManagerOrdersSequential 覆盖 sequential 策略保持配置顺序。
func TestManagerOrdersSequential(t *testing.T) {
	cfg := &config.ModelConfig{
		Models: []config.ModelInfo{
			{Name: "m1", ModelType: "llm", APIProvider: "p"},
			{Name: "m2", ModelType: "llm", APIProvider: "p"},
			{Name: "m3", ModelType: "llm", APIProvider: "p"},
		},
		ModelTaskConfig: config.ModelTaskConfig{
			Replyer: config.TaskConfig{
				ModelList:         []string{"m1", "m2", "m3"},
				SelectionStrategy: "sequential",
			},
		},
	}
	m := NewManager(cfg)
	for i := 0; i < 3; i++ {
		assert.Equal(t, []string{"m1", "m2", "m3"}, modelNames(m.Orders("replyer")))
	}
}

// TestManagerOrdersBalance 覆盖 balance 策略的轮询顺序。
func TestManagerOrdersBalance(t *testing.T) {
	cfg := &config.ModelConfig{
		Models: []config.ModelInfo{
			{Name: "m1", ModelType: "llm", APIProvider: "p"},
			{Name: "m2", ModelType: "llm", APIProvider: "p"},
			{Name: "m3", ModelType: "llm", APIProvider: "p"},
		},
		ModelTaskConfig: config.ModelTaskConfig{
			Replyer: config.TaskConfig{
				ModelList:         []string{"m1", "m2", "m3"},
				SelectionStrategy: "balance",
			},
		},
	}
	m := NewManager(cfg)
	assert.Equal(t, []string{"m2", "m3", "m1"}, modelNames(m.Orders("replyer")))
	assert.Equal(t, []string{"m3", "m1", "m2"}, modelNames(m.Orders("replyer")))
	assert.Equal(t, []string{"m1", "m2", "m3"}, modelNames(m.Orders("replyer")))
}

// TestManagerCompleteFallback 覆盖首个提供方 500 后切换到第二个提供方。
func TestManagerCompleteFallback(t *testing.T) {
	var hits1, hits2 int64
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits1, 1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":{"message":"boom"}}`)
	}))
	t.Cleanup(srv1.Close)
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits2, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, chatOKBody)
	}))
	t.Cleanup(srv2.Close)

	cfg := &config.ModelConfig{
		APIProviders: []config.APIProvider{
			{Name: "p1", BaseURL: srv1.URL, APIKey: "k", AuthType: config.AuthNone, MaxRetry: 1, Timeout: 5},
			{Name: "p2", BaseURL: srv2.URL, APIKey: "k", AuthType: config.AuthNone, MaxRetry: 1, Timeout: 5},
		},
		Models: []config.ModelInfo{
			{Name: "m1", ModelType: "llm", APIProvider: "p1"},
			{Name: "m2", ModelType: "llm", APIProvider: "p2"},
		},
		ModelTaskConfig: config.ModelTaskConfig{
			Replyer: config.TaskConfig{
				ModelList:         []string{"m1", "m2"},
				SelectionStrategy: "sequential",
			},
		},
	}
	m := NewManager(cfg)

	resp, model, err := m.Complete("replyer", &ChatRequest{Messages: []ContentMessage{UserText("hi")}})
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, "m2", model.Name)
	assert.Equal(t, "p2", resp.Provider)
	assert.Equal(t, "hello", resp.Content)
	assert.Equal(t, int64(1), atomic.LoadInt64(&hits1))
	assert.Equal(t, int64(1), atomic.LoadInt64(&hits2))
}

// TestManagerInjectsModelIdentifier 验证 Manager 把 model_identifier 注入请求。
//
// 回归测试：早期实现把 provider 名当模型名发送，真实 API 全部报
// "model not found"。模型配置里 name 是别名，model_identifier 才是
// API 真正接受的标识。
func TestManagerInjectsModelIdentifier(t *testing.T) {
	var received string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var sent struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(body, &sent)
		received = sent.Model
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, chatOKBody)
	}))
	t.Cleanup(srv.Close)

	cfg := &config.ModelConfig{
		APIProviders: []config.APIProvider{
			{Name: "prov", BaseURL: srv.URL, APIKey: "k", AuthType: config.AuthNone, MaxRetry: 1, Timeout: 5},
		},
		Models: []config.ModelInfo{
			// name 是本地别名，model_identifier 是 API 侧真实标识。
			{Name: "alias", ModelIdentifier: "real-model-id", ModelType: "llm", APIProvider: "prov"},
		},
		ModelTaskConfig: config.ModelTaskConfig{
			Replyer: config.TaskConfig{ModelList: []string{"alias"}, SelectionStrategy: "sequential"},
		},
	}
	m := NewManager(cfg)

	_, _, err := m.Complete("replyer", &ChatRequest{Messages: []ContentMessage{UserText("hi")}})
	require.NoError(t, err)
	assert.Equal(t, "real-model-id", received)
}
