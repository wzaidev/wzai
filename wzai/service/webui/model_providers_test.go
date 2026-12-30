package webui

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wzai/wzai/internal/config"
)

type modelTestEnv struct {
	*dbTestEnv
	root string
	path string
}

func newModelTestEnv(t *testing.T) *modelTestEnv {
	t.Helper()
	e := newDBTestEnv(t)
	root := t.TempDir()
	e.svc.marketRoot = root
	return &modelTestEnv{
		dbTestEnv: e,
		root:      root,
		path:      filepath.Join(root, "config", config.ModelConfigFile),
	}
}

func modelCallAPI(t *testing.T, h http.Handler, method, path, token string, body any) (int, apiEnv, string) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		require.NoError(t, err)
		rdr = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rdr)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	raw := rec.Body.String()
	var env apiEnv
	_ = json.Unmarshal(rec.Body.Bytes(), &env)
	return rec.Code, env, raw
}

func findProviderView(t *testing.T, view map[string]any, name string) map[string]any {
	t.Helper()
	list, _ := view["providers"].([]any)
	for _, item := range list {
		m, ok := item.(map[string]any)
		if ok && m["name"] == name {
			return m
		}
	}
	return nil
}

func findModelView(t *testing.T, view map[string]any, name string) map[string]any {
	t.Helper()
	list, _ := view["models"].([]any)
	for _, item := range list {
		m, ok := item.(map[string]any)
		if ok && m["name"] == name {
			return m
		}
	}
	return nil
}

func taskView(t *testing.T, view map[string]any, name string) map[string]any {
	t.Helper()
	tasks, ok := view["tasks"].(map[string]any)
	require.True(t, ok, "tasks missing: %+v", view["tasks"])
	m, ok := tasks[name].(map[string]any)
	require.True(t, ok, "task %s missing", name)
	return m
}

func stringList(v any) []string {
	arr, _ := v.([]any)
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func TestModelConfigGetMasksKeysAndPermissions(t *testing.T) {
	e := newModelTestEnv(t)
	cfg := config.DefaultModelConfig()
	p := &cfg.APIProviders[0]
	p.APIKey = "sk-abc123456789xyz"
	p.APIKeys = []string{"sk-abc123456789xyz", "sk-second-key-0001"}
	require.NoError(t, config.SaveModelConfigAt(e.path, cfg))

	code, env, raw := modelCallAPI(t, e.h, "GET", "/api/model/config", e.token, nil)
	require.Equal(t, 200, code, raw)
	view := dataMap(t, env)
	assert.Equal(t, e.path, view["path"])
	assert.NotContains(t, raw, "sk-abc123456789xyz")
	assert.NotContains(t, raw, "sk-second-key-0001")

	prov := findProviderView(t, view, "DeepSeek")
	require.NotNil(t, prov)
	assert.Equal(t, true, prov["has_api_key"])
	assert.Equal(t, float64(2), prov["key_count"])
	masks := stringList(prov["key_masks"])
	require.Len(t, masks, 2)
	for _, mask := range masks {
		assert.Contains(t, mask, "***")
		assert.NotEqual(t, "sk-abc123456789xyz", mask)
	}
	assert.Equal(t, float64(1), prov["model_count"])
	assert.Equal(t, "openai", prov["client_type"])
	assert.Equal(t, "bearer", prov["auth_type"])
	assert.Equal(t, "Authorization", prov["auth_header_name"])
	assert.Equal(t, "Bearer", prov["auth_header_prefix"])
	assert.Equal(t, "api_key", prov["auth_query_name"])
	assert.Equal(t, "/models", prov["model_list_endpoint"])
	assert.Equal(t, float64(120), prov["timeout"])

	models, ok := view["models"].([]any)
	require.True(t, ok)
	require.Len(t, models, 1)
	tasks, ok := view["tasks"].(map[string]any)
	require.True(t, ok)
	for _, taskName := range modelTaskNames {
		assert.Contains(t, tasks, taskName)
	}
	assert.NotNil(t, view["stats"])

	// unauthenticated -> 401
	code, _, _ = modelCallAPI(t, e.h, "GET", "/api/model/config", "", nil)
	assert.Equal(t, 401, code)
	// viewer (no ai perm) -> 403
	e.createUser(t, "viewer1", "viewer-pw", "viewer")
	viewerTok := e.login(t, "viewer1", "viewer-pw")
	code, _, _ = modelCallAPI(t, e.h, "GET", "/api/model/config", viewerTok, nil)
	assert.Equal(t, 403, code)
	code, _, _ = modelCallAPI(t, e.h, "POST", "/api/model/providers", viewerTok, map[string]any{"provider": map[string]any{"name": "X"}})
	assert.Equal(t, 403, code)
	// op has ai perm
	e.createUser(t, "op1", "op-pw", "op")
	opTok := e.login(t, "op1", "op-pw")
	code, _, raw = modelCallAPI(t, e.h, "GET", "/api/model/config", opTok, nil)
	assert.Equal(t, 200, code, raw)

	// presets
	code, env, raw = modelCallAPI(t, e.h, "GET", "/api/model/presets", e.token, nil)
	require.Equal(t, 200, code, raw)
	presets := dataList(t, env)
	byID := map[string]map[string]any{}
	for _, preset := range presets {
		byID[preset["id"].(string)] = preset
	}
	for _, id := range []string{"deepseek", "openai", "anthropic", "gemini", "openrouter", "siliconflow", "ollama", "moonshot", "zhipu", "qwen", "groq", "mistral", "xai", "custom"} {
		assert.Contains(t, byID, id, "missing preset %s", id)
	}
	anth := byID["anthropic"]
	assert.Equal(t, "anthropic", anth["client_type"])
	assert.Equal(t, "header", anth["auth_type"])
	assert.Equal(t, "x-api-key", anth["auth_header_name"])
	assert.Equal(t, "", anth["auth_header_prefix"])
	assert.Equal(t, "https://api.anthropic.com", anth["base_url"])
	assert.Equal(t, true, anth["prompt_caching"])
	assert.Equal(t, true, anth["anthropic_cache"])
	ollama := byID["ollama"]
	assert.Equal(t, "none", ollama["auth_type"])
	assert.Equal(t, false, ollama["requires_key"])
	assert.Equal(t, "http://127.0.0.1:11434/v1", ollama["base_url"])
	gemini := byID["gemini"]
	assert.Equal(t, "gemini", gemini["client_type"])
	assert.Equal(t, true, gemini["requires_key"])
}

func mockModelsServer(t *testing.T, check func(r *http.Request), status int, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if check != nil {
			check(r)
		}
		w.Header().Set("Content-Type", "application/json")
		if status != 0 {
			w.WriteHeader(status)
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestModelProviderUpsertKeysModelsBindingsAndDelete(t *testing.T) {
	e := newModelTestEnv(t)
	var reloadCalls int32
	reloadErr := error(nil)
	reloadMu := sync.Mutex{}
	e.svc.Bridge = &RuntimeBridge{
		CWD: func() string { return e.root },
		ReloadModelConfig: func() error {
			atomic.AddInt32(&reloadCalls, 1)
			reloadMu.Lock()
			defer reloadMu.Unlock()
			return reloadErr
		},
	}

	mock := mockModelsServer(t, nil, 200, `{"data":[{"id":"test-model"},{"id":"second-model"}]}`)
	base := mock.URL + "/v1"

	// create provider with multiple keys (dedup/trim), models and bindings
	code, env, raw := modelCallAPI(t, e.h, "POST", "/api/model/providers", e.token, map[string]any{
		"provider": map[string]any{
			"name":        "TestProv",
			"base_url":    base,
			"client_type": "openai",
			"auth_type":   "bearer",
		},
		"api_keys": []string{"sk-one-123456", "  sk-two-123456  ", "sk-one-123456"},
		"models": []map[string]any{
			{"model_identifier": "test-model", "price_in": 0.5, "context_length": 64000},
			{"model_identifier": "second-model"},
		},
		"bind_primary_model": "test-model",
		"bind_tasks":         map[string][]string{"vlm": {"second-model"}},
	})
	require.Equal(t, 200, code, raw)
	assert.NotContains(t, raw, "sk-one-123456")
	assert.NotContains(t, raw, "sk-two-123456")
	view := dataMap(t, env)
	prov := findProviderView(t, view, "TestProv")
	require.NotNil(t, prov)
	assert.Equal(t, true, prov["has_api_key"])
	assert.Equal(t, float64(2), prov["key_count"])
	assert.Len(t, stringList(prov["key_masks"]), 2)
	assert.Equal(t, float64(2), prov["model_count"])

	modelView := findModelView(t, view, "test-model")
	require.NotNil(t, modelView)
	assert.Equal(t, "TestProv", modelView["api_provider"])
	assert.Equal(t, float64(0.5), modelView["price_in"])
	assert.Equal(t, float64(64000), modelView["context_length"])
	require.NotNil(t, findModelView(t, view, "second-model"))
	for _, task := range []string{"planner", "replyer", "utils", "fast_model"} {
		assert.Equal(t, []string{"test-model"}, stringList(taskView(t, view, task)["model_list"]), task)
	}
	assert.Equal(t, []string{"second-model"}, stringList(taskView(t, view, "vlm")["model_list"]))

	// disk contains real keys; no temp files remain
	onDisk, err := config.LoadModelConfigFile(e.path)
	require.NoError(t, err)
	diskProv, ok := onDisk.Provider("TestProv")
	require.True(t, ok)
	assert.Equal(t, []string{"sk-one-123456", "sk-two-123456"}, diskProv.MergedAPIKeys())
	entries, err := os.ReadDir(filepath.Dir(e.path))
	require.NoError(t, err)
	for _, entry := range entries {
		assert.NotContains(t, entry.Name(), ".tmp")
	}
	if runtime.GOOS != "windows" {
		st, err := os.Stat(e.path)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), st.Mode().Perm())
	}
	assert.GreaterOrEqual(t, atomic.LoadInt32(&reloadCalls), int32(1))

	// edit without keys preserves saved keys; masks must not overwrite real keys
	code, env, raw = modelCallAPI(t, e.h, "POST", "/api/model/providers", e.token, map[string]any{
		"provider": map[string]any{"name": "TestProv", "base_url": base, "timeout": 45},
		"api_key":  "********",
		"api_keys": []string{"sk-***xyz", "********"},
	})
	require.Equal(t, 200, code, raw)
	view = dataMap(t, env)
	prov = findProviderView(t, view, "TestProv")
	assert.Equal(t, float64(2), prov["key_count"])
	assert.Equal(t, float64(45), prov["timeout"])
	onDisk, _ = config.LoadModelConfigFile(e.path)
	diskProv, _ = onDisk.Provider("TestProv")
	assert.Equal(t, []string{"sk-one-123456", "sk-two-123456"}, diskProv.MergedAPIKeys())

	// appending new key keeps existing keys
	code, env, raw = modelCallAPI(t, e.h, "POST", "/api/model/providers", e.token, map[string]any{
		"provider": map[string]any{"name": "TestProv"},
		"api_key":  "sk-three-123456",
	})
	require.Equal(t, 200, code, raw)
	view = dataMap(t, env)
	prov = findProviderView(t, view, "TestProv")
	assert.Equal(t, float64(3), prov["key_count"])
	onDisk, _ = config.LoadModelConfigFile(e.path)
	diskProv, _ = onDisk.Provider("TestProv")
	assert.Equal(t, []string{"sk-one-123456", "sk-two-123456", "sk-three-123456"}, diskProv.MergedAPIKeys())

	// clear_api_keys replaces the pool with new keys (dedup)
	code, env, raw = modelCallAPI(t, e.h, "POST", "/api/model/providers", e.token, map[string]any{
		"provider":       map[string]any{"name": "TestProv"},
		"api_keys":       []string{"sk-new-123456", "sk-new-123456"},
		"clear_api_keys": true,
		"models":         []map[string]any{{"model_identifier": "test-model", "price_out": 1.5}},
	})
	require.Equal(t, 200, code, raw)
	view = dataMap(t, env)
	prov = findProviderView(t, view, "TestProv")
	assert.Equal(t, float64(1), prov["key_count"])
	onDisk, _ = config.LoadModelConfigFile(e.path)
	diskProv, _ = onDisk.Provider("TestProv")
	assert.Equal(t, []string{"sk-new-123456"}, diskProv.MergedAPIKeys())
	// upsert preserves previous model fields not mentioned
	mv := findModelView(t, view, "test-model")
	require.NotNil(t, mv)
	assert.Equal(t, float64(1.5), mv["price_out"])
	assert.Equal(t, float64(0.5), mv["price_in"])
	assert.Equal(t, float64(64000), mv["context_length"])

	// second provider with same model identifier gets a prefixed unique name
	code, env, raw = modelCallAPI(t, e.h, "POST", "/api/model/providers", e.token, map[string]any{
		"provider": map[string]any{"name": "OtherProv", "base_url": base, "client_type": "openai"},
		"api_key":  "sk-other-123456",
		"models":   []map[string]any{{"model_identifier": "test-model"}},
	})
	require.Equal(t, 200, code, raw)
	view = dataMap(t, env)
	require.NotNil(t, findModelView(t, view, "OtherProv/test-model"))

	// explicit duplicate model name from another provider -> 409
	code, _, raw = modelCallAPI(t, e.h, "POST", "/api/model/providers", e.token, map[string]any{
		"provider": map[string]any{"name": "OtherProv"},
		"models":   []map[string]any{{"model_identifier": "third-model", "name": "second-model"}},
	})
	assert.Equal(t, 409, code, raw)

	// invalid provider inputs -> 400
	code, _, _ = modelCallAPI(t, e.h, "POST", "/api/model/providers", e.token, map[string]any{
		"provider": map[string]any{"name": "Bad/Name", "base_url": base, "client_type": "openai"},
		"api_key":  "sk-bad-123456",
	})
	assert.Equal(t, 400, code)
	code, _, _ = modelCallAPI(t, e.h, "POST", "/api/model/providers", e.token, map[string]any{
		"provider": map[string]any{"name": "NoBase", "base_url": "", "client_type": "openai"},
		"api_key":  "sk-bad-123456",
	})
	assert.Equal(t, 400, code)
	code, _, _ = modelCallAPI(t, e.h, "POST", "/api/model/providers", e.token, map[string]any{
		"provider": map[string]any{"name": "BadType", "base_url": base, "client_type": "unknown"},
		"api_key":  "sk-bad-123456",
	})
	assert.Equal(t, 400, code)
	code, _, _ = modelCallAPI(t, e.h, "POST", "/api/model/providers", e.token, map[string]any{
		"provider": map[string]any{"name": "NoKey", "base_url": base, "client_type": "openai"},
	})
	assert.Equal(t, 400, code)

	// bind task validation
	code, _, _ = modelCallAPI(t, e.h, "POST", "/api/model/providers", e.token, map[string]any{
		"provider":   map[string]any{"name": "TestProv"},
		"bind_tasks": map[string][]string{"nope": {"test-model"}},
	})
	assert.Equal(t, 400, code)
	code, _, _ = modelCallAPI(t, e.h, "POST", "/api/model/providers", e.token, map[string]any{
		"provider":   map[string]any{"name": "TestProv"},
		"bind_tasks": map[string][]string{"planner": {"missing-model"}},
	})
	assert.Equal(t, 400, code)
	code, _, _ = modelCallAPI(t, e.h, "POST", "/api/model/providers", e.token, map[string]any{
		"provider":           map[string]any{"name": "TestProv"},
		"bind_primary_model": "missing-model",
	})
	assert.Equal(t, 400, code)

	// reload failure is reported but config is still persisted
	reloadMu.Lock()
	reloadErr = errors.New("runtime down")
	reloadMu.Unlock()
	code, env, raw = modelCallAPI(t, e.h, "POST", "/api/model/providers", e.token, map[string]any{
		"provider": map[string]any{"name": "TestProv", "timeout": 77},
	})
	require.Equal(t, 200, code, raw)
	view = dataMap(t, env)
	assert.Contains(t, view["reload_error"], "runtime down")
	onDisk, _ = config.LoadModelConfigFile(e.path)
	diskProv, _ = onDisk.Provider("TestProv")
	assert.Equal(t, 77, diskProv.Timeout)
	reloadMu.Lock()
	reloadErr = nil
	reloadMu.Unlock()

	// bind a model to another task before deleting the provider
	code, env, raw = modelCallAPI(t, e.h, "PUT", "/api/model/tasks/replyer", e.token, map[string]any{
		"model_list": []string{"OtherProv/test-model"},
	})
	require.Equal(t, 200, code, raw)

	// delete provider removes its models and task references
	code, env, raw = modelCallAPI(t, e.h, "DELETE", "/api/model/providers/OtherProv", e.token, nil)
	require.Equal(t, 200, code, raw)
	view = dataMap(t, env)
	assert.Nil(t, findProviderView(t, view, "OtherProv"))
	assert.Nil(t, findModelView(t, view, "OtherProv/test-model"))
	assert.Empty(t, stringList(taskView(t, view, "replyer")["model_list"]))

	// remove the remaining test provider (the default DeepSeek stays)
	code, env, raw = modelCallAPI(t, e.h, "DELETE", "/api/model/providers/TestProv", e.token, nil)
	require.Equal(t, 200, code, raw)
	view = dataMap(t, env)
	assert.Nil(t, findProviderView(t, view, "TestProv"))
	// cannot delete the last provider
	code, _, raw = modelCallAPI(t, e.h, "DELETE", "/api/model/providers/DeepSeek", e.token, nil)
	assert.Equal(t, 400, code, raw)
	code, _, _ = modelCallAPI(t, e.h, "DELETE", "/api/model/providers/Missing", e.token, nil)
	assert.Equal(t, 404, code)
}

func TestModelProviderTestEndpoint(t *testing.T) {
	e := newModelTestEnv(t)

	var sawAuth atomic.Value
	openaiSrv := mockModelsServer(t, func(r *http.Request) {
		sawAuth.Store(r.Header.Get("Authorization"))
	}, 200, `{"data":[{"id":"m2"},{"id":"m1"},{"id":"m1"},{"id":""}]}`)
	openaiBase := openaiSrv.URL + "/v1"

	// top-level provider fields + key, success
	code, env, raw := modelCallAPI(t, e.h, "POST", "/api/model/providers/test", e.token, map[string]any{
		"name":        "DraftProvider",
		"base_url":    openaiBase,
		"client_type": "openai",
		"auth_type":   "bearer",
		"api_key":     "sk-test-123456",
	})
	require.Equal(t, 200, code, raw)
	assert.NotContains(t, raw, "sk-test-123456")
	data := dataMap(t, env)
	assert.Equal(t, true, data["ok"])
	assert.Equal(t, float64(2), data["count"])
	assert.Equal(t, []string{"m2", "m1"}, stringList(data["models"]))
	assert.GreaterOrEqual(t, data["latency_ms"].(float64), float64(0))
	assert.Equal(t, "Bearer sk-test-123456", sawAuth.Load())

	// nested provider form
	code, _, raw = modelCallAPI(t, e.h, "POST", "/api/model/providers/test", e.token, map[string]any{
		"provider": map[string]any{
			"name":        "Nested",
			"base_url":    openaiBase,
			"client_type": "openai",
			"auth_type":   "bearer",
		},
		"api_key": "sk-nested-123456",
	})
	require.Equal(t, 200, code, raw)

	// missing key for new provider -> 400
	code, _, _ = modelCallAPI(t, e.h, "POST", "/api/model/providers/test", e.token, map[string]any{
		"provider": map[string]any{"name": "NoKeyTest", "base_url": openaiBase, "client_type": "openai"},
	})
	assert.Equal(t, 400, code)

	// saved provider reuses saved keys when request carries no key
	code, _, raw = modelCallAPI(t, e.h, "POST", "/api/model/providers", e.token, map[string]any{
		"provider": map[string]any{
			"name":        "SavedProv",
			"base_url":    openaiBase,
			"client_type": "openai",
			"auth_type":   "bearer",
		},
		"api_key": "sk-saved-123456",
	})
	require.Equal(t, 200, code, raw)
	sawAuth.Store("")
	code, _, raw = modelCallAPI(t, e.h, "POST", "/api/model/providers/test", e.token, map[string]any{
		"provider": map[string]any{"name": "SavedProv"},
	})
	require.Equal(t, 200, code, raw)
	assert.Equal(t, "Bearer sk-saved-123456", sawAuth.Load())

	// clear_api_keys without new keys -> 400 for saved provider
	code, _, _ = modelCallAPI(t, e.h, "POST", "/api/model/providers/test", e.token, map[string]any{
		"provider":       map[string]any{"name": "SavedProv"},
		"clear_api_keys": true,
	})
	assert.Equal(t, 400, code)

	// failure -> 502 and key is redacted from error message
	failSrv := mockModelsServer(t, nil, 401, `{"error":"invalid api key sk-secret-987654 for request"}`)
	code, env, raw = modelCallAPI(t, e.h, "POST", "/api/model/providers/test", e.token, map[string]any{
		"provider": map[string]any{
			"name":        "FailProv",
			"base_url":    failSrv.URL + "/v1",
			"client_type": "openai",
			"auth_type":   "bearer",
		},
		"api_key": "sk-secret-987654",
	})
	assert.Equal(t, 502, code, raw)
	assert.NotContains(t, raw, "sk-secret-987654")
	assert.NotEmpty(t, env.Msg)

	// openai_responses routing uses models endpoint with bearer auth
	sawAuth.Store("")
	code, _, raw = modelCallAPI(t, e.h, "POST", "/api/model/providers/test", e.token, map[string]any{
		"provider": map[string]any{
			"name":        "RespProv",
			"base_url":    openaiBase,
			"client_type": "openai_responses",
			"auth_type":   "bearer",
		},
		"api_key": "sk-resp-123456",
	})
	require.Equal(t, 200, code, raw)
	assert.Equal(t, "Bearer sk-resp-123456", sawAuth.Load())

	// anthropic routing: x-api-key header, no prefix, /v1/models
	var anthHeader, anthPrefix atomic.Value
	anthSrv := mockModelsServer(t, func(r *http.Request) {
		anthHeader.Store(r.Header.Get("x-api-key"))
		anthPrefix.Store(r.Header.Get("Authorization"))
	}, 200, `{"data":[{"id":"claude-test"}]}`)
	code, env, raw = modelCallAPI(t, e.h, "POST", "/api/model/providers/test", e.token, map[string]any{
		"provider": map[string]any{
			"name":               "AnthropicTest",
			"base_url":           anthSrv.URL,
			"client_type":        "anthropic",
			"auth_type":          "header",
			"auth_header_name":   "x-api-key",
			"auth_header_prefix": "",
		},
		"api_key": "sk-anth-123456",
	})
	require.Equal(t, 200, code, raw)
	assert.Equal(t, "sk-anth-123456", anthHeader.Load())
	assert.Empty(t, anthPrefix.Load())
	assert.Equal(t, []string{"claude-test"}, stringList(dataMap(t, env)["models"]))

	// gemini routing: key query param, /models under base URL
	var gemKey, gemPath atomic.Value
	gemSrv := mockModelsServer(t, func(r *http.Request) {
		gemKey.Store(r.URL.Query().Get("key"))
		gemPath.Store(r.URL.Path)
	}, 200, `{"models":[{"name":"models/gemini-2.5-flash"}]}`)
	code, env, raw = modelCallAPI(t, e.h, "POST", "/api/model/providers/test", e.token, map[string]any{
		"provider": map[string]any{
			"name":            "GeminiTest",
			"base_url":        gemSrv.URL + "/v1beta",
			"client_type":     "gemini",
			"auth_type":       "query",
			"auth_query_name": "key",
		},
		"api_key": "sk-gem-123456",
	})
	require.Equal(t, 200, code, raw)
	assert.Equal(t, "sk-gem-123456", gemKey.Load())
	assert.Equal(t, "/v1beta/models", gemPath.Load())
	assert.Equal(t, []string{"gemini-2.5-flash"}, stringList(dataMap(t, env)["models"]))

	// auth_type=none does not require a key (Ollama style)
	noAuthSrv := mockModelsServer(t, func(r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Errorf("unexpected Authorization header for auth_type=none")
		}
	}, 200, `{"data":[{"id":"qwen2.5:7b"}]}`)
	code, _, raw = modelCallAPI(t, e.h, "POST", "/api/model/providers/test", e.token, map[string]any{
		"provider": map[string]any{
			"name":        "LocalOllama",
			"base_url":    noAuthSrv.URL + "/v1",
			"client_type": "openai",
			"auth_type":   "none",
		},
	})
	require.Equal(t, 200, code, raw)
}

func TestModelModelsTasksAndReload(t *testing.T) {
	e := newModelTestEnv(t)
	mock := mockModelsServer(t, nil, 200, `{"data":[{"id":"m"}]}`)
	base := mock.URL + "/v1"

	// create two providers
	for _, name := range []string{"P1", "P2"} {
		code, _, raw := modelCallAPI(t, e.h, "POST", "/api/model/providers", e.token, map[string]any{
			"provider": map[string]any{"name": name, "base_url": base, "client_type": "openai"},
			"api_key":  "sk-key-" + strings.ToLower(name) + "-123456",
			"models":   []map[string]any{{"model_identifier": strings.ToLower(name) + "-model"}},
		})
		require.Equal(t, 200, code, raw)
	}

	// single model upsert
	code, env, raw := modelCallAPI(t, e.h, "POST", "/api/model/models", e.token, map[string]any{
		"name":             "manual",
		"model_identifier": "manual-id",
		"api_provider":     "P1",
		"model_type":       "llm",
		"price_in":         0.2,
		"visual":           true,
	})
	require.Equal(t, 200, code, raw)
	view := dataMap(t, env)
	mv := findModelView(t, view, "manual")
	require.NotNil(t, mv)
	assert.Equal(t, "manual-id", mv["model_identifier"])
	assert.Equal(t, true, mv["visual"])
	assert.Equal(t, float64(0.2), mv["price_in"])

	// invalid model upserts
	code, _, _ = modelCallAPI(t, e.h, "POST", "/api/model/models", e.token, map[string]any{
		"name": "bad", "model_identifier": "bad", "api_provider": "Nope", "model_type": "llm",
	})
	assert.Equal(t, 400, code)
	code, _, _ = modelCallAPI(t, e.h, "POST", "/api/model/models", e.token, map[string]any{
		"name": "bad2", "model_identifier": "bad2", "api_provider": "P1", "model_type": "vision",
	})
	assert.Equal(t, 400, code)
	code, _, _ = modelCallAPI(t, e.h, "POST", "/api/model/models", e.token, map[string]any{
		"name": "bad3", "model_identifier": "", "api_provider": "P1", "model_type": "llm",
	})
	assert.Equal(t, 400, code)

	// update task
	code, env, raw = modelCallAPI(t, e.h, "PUT", "/api/model/tasks/planner", e.token, map[string]any{
		"model_list":          []string{"p1-model", "p2-model", "manual"},
		"max_tokens":          4096,
		"temperature":         0.25,
		"selection_strategy":  "cheapest",
		"hard_timeout":        90,
		"first_token_timeout": 30,
	})
	require.Equal(t, 200, code, raw)
	view = dataMap(t, env)
	planner := taskView(t, view, "planner")
	assert.Equal(t, []string{"p1-model", "p2-model", "manual"}, stringList(planner["model_list"]))
	assert.Equal(t, float64(4096), planner["max_tokens"])
	assert.Equal(t, 0.25, planner["temperature"])
	assert.Equal(t, "cheapest", planner["selection_strategy"])
	assert.Equal(t, float64(90), planner["hard_timeout"])
	assert.Equal(t, float64(30), planner["first_token_timeout"])
	// other fields of runtime task remain valid
	assert.NotNil(t, taskView(t, view, "replyer"))

	// invalid task updates
	code, _, _ = modelCallAPI(t, e.h, "PUT", "/api/model/tasks/planner", e.token, map[string]any{
		"selection_strategy": "bogus",
	})
	assert.Equal(t, 400, code)
	code, _, _ = modelCallAPI(t, e.h, "PUT", "/api/model/tasks/planner", e.token, map[string]any{
		"model_list": []string{"does-not-exist"},
	})
	assert.Equal(t, 400, code)
	code, _, _ = modelCallAPI(t, e.h, "PUT", "/api/model/tasks/unknown", e.token, map[string]any{
		"max_tokens": 100,
	})
	assert.Equal(t, 400, code)

	// delete model removes it from tasks too
	code, env, raw = modelCallAPI(t, e.h, "DELETE", "/api/model/models/manual", e.token, nil)
	require.Equal(t, 200, code, raw)
	view = dataMap(t, env)
	assert.Nil(t, findModelView(t, view, "manual"))
	assert.Equal(t, []string{"p1-model", "p2-model"}, stringList(taskView(t, view, "planner")["model_list"]))
	code, _, _ = modelCallAPI(t, e.h, "DELETE", "/api/model/models/manual", e.token, nil)
	assert.Equal(t, 404, code)

	// atomic save + reload reads from disk; concurrent upserts are serialized
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			name := fmt.Sprintf("Conc%d", i)
			code, _, raw := modelCallAPI(t, e.h, "POST", "/api/model/models", e.token, map[string]any{
				"name":             name,
				"model_identifier": "model-" + name,
				"api_provider":     "P1",
			})
			assert.Equal(t, 200, code, raw)
		}(i)
	}
	wg.Wait()
	code, env, raw = modelCallAPI(t, e.h, "GET", "/api/model/config", e.token, nil)
	require.Equal(t, 200, code, raw)
	view = dataMap(t, env)
	for i := 0; i < 6; i++ {
		assert.NotNil(t, findModelView(t, view, fmt.Sprintf("Conc%d", i)))
	}

	// reload endpoint reads disk even if file changed externally
	var reloadCalls int32
	e.svc.Bridge = &RuntimeBridge{
		CWD:               func() string { return e.root },
		ReloadModelConfig: func() error { atomic.AddInt32(&reloadCalls, 1); return nil },
	}
	onDisk, err := config.LoadModelConfigFile(e.path)
	require.NoError(t, err)
	onDisk.Models = append(onDisk.Models, config.ModelInfo{
		Name: "external-model", ModelIdentifier: "external-id", APIProvider: "P1", ModelType: "llm",
	})
	require.NoError(t, config.SaveModelConfigAt(e.path, onDisk))
	code, env, raw = modelCallAPI(t, e.h, "POST", "/api/model/reload", e.token, nil)
	require.Equal(t, 200, code, raw)
	view = dataMap(t, env)
	require.NotNil(t, findModelView(t, view, "external-model"))
	assert.GreaterOrEqual(t, atomic.LoadInt32(&reloadCalls), int32(1))

	// invalid file -> 500 on reload and GET
	require.NoError(t, os.WriteFile(e.path, []byte("not = [valid toml"), 0o600))
	code, _, _ = modelCallAPI(t, e.h, "POST", "/api/model/reload", e.token, nil)
	assert.Equal(t, 500, code)
	code, _, _ = modelCallAPI(t, e.h, "GET", "/api/model/config", e.token, nil)
	assert.Equal(t, 500, code)
}

func TestModelConfigPathLayouts(t *testing.T) {
	// legacy human/config layout
	e := newModelTestEnv(t)
	oldPath := filepath.Join(e.root, "human", "config", config.ModelConfigFile)
	cfg := config.DefaultModelConfig()
	cfg.APIProviders[0].Name = "LegacyProv"
	cfg.Models[0].APIProvider = "LegacyProv"
	cfg.ModelTaskConfig.Replyer.ModelList = []string{cfg.Models[0].Name}
	cfg.ModelTaskConfig.Planner.ModelList = []string{cfg.Models[0].Name}
	cfg.ModelTaskConfig.Utils.ModelList = []string{cfg.Models[0].Name}
	require.NoError(t, config.SaveModelConfigAt(oldPath, cfg))
	code, env, raw := modelCallAPI(t, e.h, "GET", "/api/model/config", e.token, nil)
	require.Equal(t, 200, code, raw)
	view := dataMap(t, env)
	assert.Equal(t, oldPath, view["path"])
	require.NotNil(t, findProviderView(t, view, "LegacyProv"))

	// new layout with bot_config.toml wins
	newPath := filepath.Join(e.root, "config", config.ModelConfigFile)
	require.NoError(t, os.MkdirAll(filepath.Dir(newPath), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(e.root, "config", "bot_config.toml"), []byte(""), 0o600))
	cfg2 := config.DefaultModelConfig()
	cfg2.APIProviders[0].Name = "NewProv"
	cfg2.Models[0].APIProvider = "NewProv"
	cfg2.ModelTaskConfig.Replyer.ModelList = []string{cfg2.Models[0].Name}
	cfg2.ModelTaskConfig.Planner.ModelList = []string{cfg2.Models[0].Name}
	cfg2.ModelTaskConfig.Utils.ModelList = []string{cfg2.Models[0].Name}
	require.NoError(t, config.SaveModelConfigAt(newPath, cfg2))
	code, env, raw = modelCallAPI(t, e.h, "GET", "/api/model/config", e.token, nil)
	require.Equal(t, 200, code, raw)
	view = dataMap(t, env)
	assert.Equal(t, newPath, view["path"])
	require.NotNil(t, findProviderView(t, view, "NewProv"))
}
