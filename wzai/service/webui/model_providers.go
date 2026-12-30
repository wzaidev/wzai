package webui

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/wzai/wzai/internal/config"
	"github.com/wzai/wzai/internal/llm"
)

// ---------------------------------------------------------------------------
// Model providers / models / task bindings (model_config.toml) admin API
// ---------------------------------------------------------------------------
//
// All mutating endpoints work on a fresh copy loaded from disk, validate with
// config.NormalizeModelConfig, atomically write model_config.toml (0600) and
// then ask the runtime to hot-reload the LLM manager. API keys are only ever
// accepted as input; responses expose masks/counts and never plaintext keys.

var modelConfigMu sync.Mutex

var modelTaskNames = []string{
	"web_search", "replyer", "planner", "memory", "utils", "learner",
	"fast_model", "emoji", "vlm", "voice", "embedding", "image_embedding",
}

var modelTaskStrategies = map[string]bool{
	"auto": true, "balance": true, "random": true, "sequential": true,
	"cheapest": true, "fastest": true, "capability": true,
}

var modelClientTypes = map[string]bool{
	"openai": true, "openai_responses": true, "gemini": true, "anthropic": true,
}

var modelAuthTypes = map[string]bool{
	"bearer": true, "header": true, "query": true, "none": true,
}

type modelAdminError struct {
	code int
	msg  string
}

func (e *modelAdminError) Error() string { return e.msg }

func modelBadRequest(format string, args ...any) error {
	return &modelAdminError{code: CodeBadRequest, msg: fmt.Sprintf(format, args...)}
}

func modelNotFound(format string, args ...any) error {
	return &modelAdminError{code: CodeNotFound, msg: fmt.Sprintf(format, args...)}
}

func modelConflict(format string, args ...any) error {
	return &modelAdminError{code: CodeConflict, msg: fmt.Sprintf(format, args...)}
}

func writeModelError(w http.ResponseWriter, r *http.Request, err error) {
	if err == nil {
		return
	}
	var ae *modelAdminError
	if errors.As(err, &ae) {
		writeErrorReq(w, r, ae.code, ae.msg)
		return
	}
	writeErrorReq(w, r, CodeBadRequest, err.Error())
}

// modelConfigPath resolves the deployment model_config.toml path.
//
// Layout support:
//   - <root>/config/model_config.toml (new layout, especially when bot_config.toml exists)
//   - <root>/human/config/model_config.toml (legacy layout, when present)
//   - fallback: <root>/config/model_config.toml (created on first read/write)
func (s *Service) modelConfigPath() string {
	root := s.marketRootDir()
	newPath := filepath.Join(root, "config", config.ModelConfigFile)
	oldPath := filepath.Join(root, "human", "config", config.ModelConfigFile)
	if fileExists(newPath) || fileExists(filepath.Join(root, "config", "bot_config.toml")) {
		return absPath(newPath)
	}
	if fileExists(oldPath) {
		return absPath(oldPath)
	}
	return absPath(newPath)
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

func absPath(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(path)
}

// reloadModelConfigRuntime asks the runtime bridge to hot-reload the model
// config. Returns an error message (empty when reload succeeded / unavailable).
func (s *Service) reloadModelConfigRuntime() string {
	if s == nil || s.Bridge == nil || s.Bridge.ReloadModelConfig == nil {
		return ""
	}
	if err := s.Bridge.ReloadModelConfig(); err != nil {
		return err.Error()
	}
	return ""
}

// ---------------------------------------------------------------------------
// views (never include plaintext API keys)
// ---------------------------------------------------------------------------

type modelProviderView struct {
	Name                  string            `json:"name"`
	BaseURL               string            `json:"base_url"`
	ClientType            string            `json:"client_type"`
	AuthType              string            `json:"auth_type"`
	AuthHeaderName        string            `json:"auth_header_name"`
	AuthHeaderPrefix      string            `json:"auth_header_prefix"`
	AuthQueryName         string            `json:"auth_query_name"`
	Organization          string            `json:"organization"`
	Project               string            `json:"project"`
	ModelListEndpoint     string            `json:"model_list_endpoint"`
	ReasoningParseMode    string            `json:"reasoning_parse_mode"`
	ToolArgumentParseMode string            `json:"tool_argument_parse_mode"`
	DefaultHeaders        map[string]string `json:"default_headers"`
	DefaultQuery          map[string]string `json:"default_query"`
	MaxRetry              int               `json:"max_retry"`
	Timeout               int               `json:"timeout"`
	RetryInterval         int               `json:"retry_interval"`
	KeyCooldown           int               `json:"key_cooldown"`
	RetryMaxInterval      int               `json:"retry_max_interval"`
	StreamIdleTimeout     int               `json:"stream_idle_timeout"`
	ForceStreamMode       bool              `json:"force_stream_mode"`
	PromptCaching         bool              `json:"prompt_caching"`
	AnthropicCache        bool              `json:"anthropic_cache"`
	HasAPIKey             bool              `json:"has_api_key"`
	KeyCount              int               `json:"key_count"`
	KeyMasks              []string          `json:"key_masks"`
	ModelCount            int               `json:"model_count"`
}

type modelConfigView struct {
	Path        string                       `json:"path"`
	Providers   []modelProviderView          `json:"providers"`
	Models      []config.ModelInfo           `json:"models"`
	Tasks       map[string]config.TaskConfig `json:"tasks"`
	Stats       map[string]any               `json:"stats,omitempty"`
	ReloadError string                       `json:"reload_error,omitempty"`
}

func maskAPIKey(key string) string {
	r := []rune(strings.TrimSpace(key))
	n := len(r)
	switch {
	case n == 0:
		return ""
	case n <= 4:
		return string(r[:1]) + "***"
	case n <= 8:
		return string(r[:1]) + "***" + string(r[n-1:])
	case n <= 12:
		return string(r[:2]) + "***" + string(r[n-2:])
	default:
		return string(r[:4]) + "***" + string(r[n-3:])
	}
}

func isMaskedAPIKey(key string) bool {
	t := strings.TrimSpace(key)
	if t == "" {
		return true
	}
	if strings.Contains(t, "***") {
		return true
	}
	allMask := true
	for _, r := range t {
		if r != '*' && r != '•' {
			allMask = false
			break
		}
	}
	return allMask
}

func buildModelProviderView(p config.APIProvider, modelCount int) modelProviderView {
	keys := p.MergedAPIKeys()
	masks := make([]string, 0, len(keys))
	for _, k := range keys {
		masks = append(masks, maskAPIKey(k))
	}
	headers := p.DefaultHeaders
	if headers == nil {
		headers = map[string]string{}
	}
	query := p.DefaultQuery
	if query == nil {
		query = map[string]string{}
	}
	clientType := p.ClientType
	if clientType == "" {
		clientType = "openai"
	}
	return modelProviderView{
		Name:                  p.Name,
		BaseURL:               p.BaseURL,
		ClientType:            clientType,
		AuthType:              string(p.AuthType),
		AuthHeaderName:        p.AuthHeaderName,
		AuthHeaderPrefix:      p.AuthHeaderPrefix,
		AuthQueryName:         p.AuthQueryName,
		Organization:          p.Organization,
		Project:               p.Project,
		ModelListEndpoint:     p.ModelListEndpoint,
		ReasoningParseMode:    string(p.ReasoningParseMode),
		ToolArgumentParseMode: string(p.ToolArgumentParseMode),
		DefaultHeaders:        headers,
		DefaultQuery:          query,
		MaxRetry:              p.MaxRetry,
		Timeout:               p.Timeout,
		RetryInterval:         p.RetryInterval,
		KeyCooldown:           p.KeyCooldown,
		RetryMaxInterval:      p.RetryMaxInterval,
		StreamIdleTimeout:     p.StreamIdleTimeout,
		ForceStreamMode:       p.ForceStreamMode,
		PromptCaching:         p.PromptCaching,
		AnthropicCache:        p.AnthropicCache,
		HasAPIKey:             len(keys) > 0,
		KeyCount:              len(keys),
		KeyMasks:              masks,
		ModelCount:            modelCount,
	}
}

func buildModelConfigView(cfg *config.ModelConfig, path, reloadErr string) modelConfigView {
	view := modelConfigView{
		Path:        path,
		Providers:   make([]modelProviderView, 0, len(cfg.APIProviders)),
		Models:      make([]config.ModelInfo, 0, len(cfg.Models)),
		Tasks:       make(map[string]config.TaskConfig, len(modelTaskNames)),
		Stats:       map[string]any{"models": llm.DefaultTracker.Snapshot()},
		ReloadError: reloadErr,
	}
	counts := map[string]int{}
	for _, m := range cfg.Models {
		counts[m.APIProvider]++
	}
	for _, p := range cfg.APIProviders {
		view.Providers = append(view.Providers, buildModelProviderView(p, counts[p.Name]))
	}
	for _, m := range cfg.Models {
		if m.PricePeriods == nil {
			m.PricePeriods = []config.ModelPricePeriod{}
		}
		if m.ExtraParams == nil {
			m.ExtraParams = map[string]any{}
		}
		view.Models = append(view.Models, m)
	}
	for _, name := range modelTaskNames {
		tc, _ := taskConfigPtr(cfg, name)
		if tc.ModelList == nil {
			tc.ModelList = []string{}
		}
		view.Tasks[name] = *tc
	}
	return view
}

func taskConfigPtr(cfg *config.ModelConfig, name string) (*config.TaskConfig, bool) {
	switch name {
	case "web_search":
		return &cfg.ModelTaskConfig.WebSearch, true
	case "replyer":
		return &cfg.ModelTaskConfig.Replyer, true
	case "planner":
		return &cfg.ModelTaskConfig.Planner, true
	case "memory":
		return &cfg.ModelTaskConfig.Memory, true
	case "utils":
		return &cfg.ModelTaskConfig.Utils, true
	case "learner":
		return &cfg.ModelTaskConfig.Learner, true
	case "fast_model":
		return &cfg.ModelTaskConfig.FastModel, true
	case "emoji":
		return &cfg.ModelTaskConfig.Emoji, true
	case "vlm":
		return &cfg.ModelTaskConfig.VLM, true
	case "voice":
		return &cfg.ModelTaskConfig.Voice, true
	case "embedding":
		return &cfg.ModelTaskConfig.Embedding, true
	case "image_embedding":
		return &cfg.ModelTaskConfig.ImageEmbedding, true
	default:
		return nil, false
	}
}

// ---------------------------------------------------------------------------
// request decoding helpers
// ---------------------------------------------------------------------------

type modelProviderMutation struct {
	ProviderRaw      json.RawMessage     `json:"provider"`
	APIKey           string              `json:"api_key"`
	APIKeys          []string            `json:"api_keys"`
	ClearAPIKeys     bool                `json:"clear_api_keys"`
	Models           []json.RawMessage   `json:"models"`
	BindTasks        map[string][]string `json:"bind_tasks"`
	BindPrimaryModel string              `json:"bind_primary_model"`
}

var modelMutationControlKeys = map[string]bool{
	"provider": true, "api_key": true, "api_keys": true, "clear_api_keys": true,
	"models": true, "bind_tasks": true, "bind_primary_model": true,
}

func decodeModelProviderMutation(raw []byte) (modelProviderMutation, json.RawMessage, error) {
	var req modelProviderMutation
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return req, nil, err
	}
	if top == nil {
		return req, nil, errors.New("请求体不能为空")
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return req, nil, err
	}
	providerRaw := req.ProviderRaw
	if len(providerRaw) == 0 || string(providerRaw) == "null" {
		flat := map[string]json.RawMessage{}
		for k, v := range top {
			if modelMutationControlKeys[k] {
				continue
			}
			flat[k] = v
		}
		b, err := json.Marshal(flat)
		if err != nil {
			return req, nil, err
		}
		providerRaw = b
	}
	// Validate that the provider payload is a JSON object (when non-empty).
	if len(providerRaw) > 0 && string(providerRaw) != "null" {
		var probe map[string]json.RawMessage
		if err := json.Unmarshal(providerRaw, &probe); err != nil {
			return req, nil, fmt.Errorf("provider 必须是 JSON 对象: %w", err)
		}
	}
	return req, providerRaw, nil
}

func decodeProviderObject(raw json.RawMessage, base *config.APIProvider) (config.APIProvider, error) {
	var rawMap map[string]json.RawMessage
	if len(raw) == 0 || string(raw) == "null" {
		rawMap = map[string]json.RawMessage{}
	} else if err := json.Unmarshal(raw, &rawMap); err != nil {
		return config.APIProvider{}, err
	}
	var out config.APIProvider
	if base != nil {
		b, err := json.Marshal(base)
		if err != nil {
			return out, err
		}
		var merged map[string]any
		if err := json.Unmarshal(b, &merged); err != nil {
			return out, err
		}
		for k, v := range rawMap {
			var anyVal any
			if err := json.Unmarshal(v, &anyVal); err != nil {
				return out, fmt.Errorf("provider.%s 格式非法: %w", k, err)
			}
			merged[k] = anyVal
		}
		mergedRaw, err := json.Marshal(merged)
		if err != nil {
			return out, err
		}
		if err := json.Unmarshal(mergedRaw, &out); err != nil {
			return out, fmt.Errorf("provider 字段格式非法: %w", err)
		}
		// Keys are never accepted through the provider JSON object; preserve base keys.
		out.APIKey = base.APIKey
		out.APIKeys = append([]string(nil), base.APIKeys...)
	} else {
		if err := json.Unmarshal(raw, &out); err != nil {
			return out, fmt.Errorf("provider 字段格式非法: %w", err)
		}
	}
	return out, nil
}

func decodeModelObject(raw json.RawMessage, base *config.ModelInfo) (config.ModelInfo, error) {
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rawMap); err != nil {
		return config.ModelInfo{}, err
	}
	var out config.ModelInfo
	if base != nil {
		b, err := json.Marshal(base)
		if err != nil {
			return out, err
		}
		var merged map[string]any
		if err := json.Unmarshal(b, &merged); err != nil {
			return out, err
		}
		for k, v := range rawMap {
			var anyVal any
			if err := json.Unmarshal(v, &anyVal); err != nil {
				return out, fmt.Errorf("model.%s 格式非法: %w", k, err)
			}
			merged[k] = anyVal
		}
		mergedRaw, err := json.Marshal(merged)
		if err != nil {
			return out, err
		}
		if err := json.Unmarshal(mergedRaw, &out); err != nil {
			return out, fmt.Errorf("model 字段格式非法: %w", err)
		}
	} else {
		if err := json.Unmarshal(raw, &out); err != nil {
			return out, fmt.Errorf("model 字段格式非法: %w", err)
		}
	}
	return out, nil
}

func rawJSONHasKey(raw json.RawMessage, key string) bool {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return false
	}
	v, ok := m[key]
	if !ok || string(v) == "null" {
		return false
	}
	return true
}

func collectIncomingAPIKeys(single string, list []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, 1+len(list))
	addValue := func(v string) {
		for _, part := range strings.FieldsFunc(v, func(r rune) bool {
			return r == '\n' || r == '\r'
		}) {
			k := strings.TrimSpace(part)
			if isMaskedAPIKey(k) {
				continue
			}
			if seen[k] {
				continue
			}
			seen[k] = true
			out = append(out, k)
		}
	}
	addValue(single)
	for _, v := range list {
		addValue(v)
	}
	return out
}

func mergeAPIKeys(existing, incoming []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(existing)+len(incoming))
	for _, list := range [][]string{existing, incoming} {
		for _, k := range list {
			k = strings.TrimSpace(k)
			if isMaskedAPIKey(k) || seen[k] {
				continue
			}
			seen[k] = true
			out = append(out, k)
		}
	}
	return out
}

func setProviderAPIKeys(p *config.APIProvider, keys []string) {
	if len(keys) == 0 {
		p.APIKey = ""
		p.APIKeys = nil
		return
	}
	p.APIKey = keys[0]
	if len(keys) > 1 {
		p.APIKeys = append([]string(nil), keys[1:]...)
	} else {
		p.APIKeys = nil
	}
}

func validateModelProviderName(name string) error {
	if strings.TrimSpace(name) == "" {
		return modelBadRequest("供应商名称不能为空")
	}
	if len([]rune(name)) > 64 {
		return modelBadRequest("供应商名称过长（最多 64 个字符）")
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return modelBadRequest("供应商名称包含非法控制字符")
		}
		if strings.ContainsRune(`/\:*?"<>|`, r) {
			return modelBadRequest("供应商名称不能包含 / \\ : * ? \" < > | 等字符")
		}
	}
	return nil
}

func validateModelProviderInput(p *config.APIProvider) error {
	if p == nil {
		return modelBadRequest("provider 不能为空")
	}
	if err := validateModelProviderName(p.Name); err != nil {
		return err
	}
	if p.ClientType == "" {
		p.ClientType = "openai"
	}
	if !modelClientTypes[p.ClientType] {
		return modelBadRequest("不支持的 client_type: %s（可选 openai/openai_responses/anthropic/gemini）", p.ClientType)
	}
	if p.AuthType == "" {
		if p.ClientType == "anthropic" {
			p.AuthType = config.AuthHeader
		} else {
			p.AuthType = config.AuthBearer
		}
	}
	if !modelAuthTypes[string(p.AuthType)] {
		return modelBadRequest("不支持的 auth_type: %s（可选 bearer/header/query/none）", p.AuthType)
	}
	if strings.TrimSpace(p.BaseURL) != "" {
		u, err := url.Parse(strings.TrimSpace(p.BaseURL))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return modelBadRequest("base_url 必须是合法的 http/https URL")
		}
	}
	if p.ClientType != "anthropic" && p.ClientType != "gemini" && strings.TrimSpace(p.BaseURL) == "" {
		return modelBadRequest("base_url 不能为空")
	}
	switch p.AuthType {
	case config.AuthHeader:
		if strings.TrimSpace(p.AuthHeaderName) == "" && p.ClientType != "anthropic" {
			return modelBadRequest("auth_type=header 时 auth_header_name 不能为空")
		}
	case config.AuthQuery:
		if strings.TrimSpace(p.AuthQueryName) == "" {
			return modelBadRequest("auth_type=query 时 auth_query_name 不能为空")
		}
	}
	if p.AuthType != config.AuthNone && len(p.MergedAPIKeys()) == 0 {
		return modelBadRequest("供应商 %s 需要 API Key（api_key/api_keys 为空）", p.Name)
	}
	return nil
}

// ---------------------------------------------------------------------------
// handlers
// ---------------------------------------------------------------------------

func (s *Service) apiModelConfig(w http.ResponseWriter, r *http.Request) {
	modelConfigMu.Lock()
	defer modelConfigMu.Unlock()
	path := s.modelConfigPath()
	cfg, err := config.LoadModelConfigFile(path)
	if err != nil {
		writeErrorReq(w, r, CodeInternal, err.Error())
		return
	}
	writeJSONReq(w, r, buildModelConfigView(cfg, path, ""))
}

func (s *Service) apiModelPresets(w http.ResponseWriter, r *http.Request) {
	writeJSONReq(w, r, modelProviderPresets())
}

func (s *Service) apiModelProviderTest(w http.ResponseWriter, r *http.Request) {
	raw, err := readAllRequestBody(r)
	if err != nil {
		writeErrorReq(w, r, CodeBadRequest, "读取请求体失败: "+err.Error())
		return
	}
	req, providerRaw, err := decodeModelProviderMutation(raw)
	if err != nil {
		badJSON(w, r, err)
		return
	}

	modelConfigMu.Lock()
	path := s.modelConfigPath()
	cfg, loadErr := config.LoadModelConfigFile(path)
	modelConfigMu.Unlock()
	if loadErr != nil {
		writeErrorReq(w, r, CodeInternal, loadErr.Error())
		return
	}

	probe, err := decodeProviderObject(providerRaw, nil)
	if err != nil {
		writeErrorReq(w, r, CodeBadRequest, err.Error())
		return
	}
	name := strings.TrimSpace(probe.Name)
	var existing *config.APIProvider
	if name != "" {
		if p, ok := cfg.Provider(name); ok {
			cp := *p
			existing = &cp
		}
	}
	if name == "" && existing == nil {
		name = "test"
	}
	p, err := decodeProviderObject(providerRaw, existing)
	if err != nil {
		writeErrorReq(w, r, CodeBadRequest, err.Error())
		return
	}
	p.Name = strings.TrimSpace(p.Name)
	if p.Name == "" {
		p.Name = name
	}

	keys := p.MergedAPIKeys()
	if req.ClearAPIKeys {
		keys = []string{}
	}
	incoming := collectIncomingAPIKeys(req.APIKey, req.APIKeys)
	keys = mergeAPIKeys(keys, incoming)
	setProviderAPIKeys(&p, keys)

	tmp := &config.ModelConfig{APIProviders: []config.APIProvider{p}}
	if err := config.NormalizeModelConfig(tmp); err != nil {
		writeErrorReq(w, r, CodeBadRequest, err.Error())
		return
	}
	p = tmp.APIProviders[0]
	if err := validateModelProviderInput(&p); err != nil {
		writeModelError(w, r, err)
		return
	}
	// Keep connectivity tests snappy.
	if p.Timeout <= 0 || p.Timeout > 30 {
		p.Timeout = 30
	}
	keys = p.MergedAPIKeys()

	var lister interface {
		ListModels() ([]string, error)
	}
	switch p.ClientType {
	case "anthropic":
		lister = llm.NewAnthropicClient(p)
	case "gemini":
		lister = llm.NewGeminiClient(p)
	case "openai_responses":
		lister = llm.NewResponsesClient(p)
	default:
		lister = llm.NewOpenAIClient(p)
	}

	start := time.Now()
	models, err := lister.ListModels()
	latency := time.Since(start).Milliseconds()
	if err != nil {
		msg := sanitizeModelError(err.Error(), keys)
		writeErrorReq(w, r, CodeBadGateway, "模型供应商连通性测试失败: "+msg)
		return
	}
	seen := map[string]bool{}
	cleaned := make([]string, 0, len(models))
	for _, m := range models {
		m = strings.TrimSpace(m)
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true
		cleaned = append(cleaned, m)
	}
	writeJSONReq(w, r, map[string]any{
		"ok":         true,
		"provider":   buildModelProviderView(p, 0),
		"models":     cleaned,
		"count":      len(cleaned),
		"latency_ms": latency,
	})
}

func readAllRequestBody(r *http.Request) ([]byte, error) {
	if r == nil || r.Body == nil {
		return nil, errors.New("empty body")
	}
	defer r.Body.Close()
	const maxBody = 4 << 20
	data, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxBody {
		return nil, errors.New("请求体过大")
	}
	return data, nil
}

var modelErrorQueryKeyRe = regexp.MustCompile(`(?i)(key|api_key)=([^&\s"']+)`)

func sanitizeModelError(msg string, keys []string) string {
	msg = strings.TrimSpace(msg)
	for _, k := range keys {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		msg = strings.ReplaceAll(msg, k, "***")
		msg = strings.ReplaceAll(msg, url.QueryEscape(k), "***")
	}
	msg = modelErrorQueryKeyRe.ReplaceAllString(msg, "$1=***")
	if len(msg) > 400 {
		msg = msg[:400] + "…"
	}
	return msg
}

func (s *Service) apiModelProviderUpsert(w http.ResponseWriter, r *http.Request) {
	raw, err := readAllRequestBody(r)
	if err != nil {
		writeErrorReq(w, r, CodeBadRequest, "读取请求体失败: "+err.Error())
		return
	}
	req, providerRaw, err := decodeModelProviderMutation(raw)
	if err != nil {
		badJSON(w, r, err)
		return
	}
	probe, err := decodeProviderObject(providerRaw, nil)
	if err != nil {
		writeErrorReq(w, r, CodeBadRequest, err.Error())
		return
	}
	name := strings.TrimSpace(probe.Name)

	modelConfigMu.Lock()
	defer modelConfigMu.Unlock()
	path := s.modelConfigPath()
	cfg, err := config.LoadModelConfigFile(path)
	if err != nil {
		writeErrorReq(w, r, CodeInternal, err.Error())
		return
	}
	if err := validateModelProviderName(name); err != nil {
		writeModelError(w, r, err)
		return
	}
	var existing *config.APIProvider
	idx := -1
	for i := range cfg.APIProviders {
		if cfg.APIProviders[i].Name == name {
			idx = i
			cp := cfg.APIProviders[i]
			existing = &cp
			break
		}
	}
	p, err := decodeProviderObject(providerRaw, existing)
	if err != nil {
		writeErrorReq(w, r, CodeBadRequest, err.Error())
		return
	}
	p.Name = name
	if err := validateModelProviderName(p.Name); err != nil {
		writeModelError(w, r, err)
		return
	}

	keys := p.MergedAPIKeys()
	if req.ClearAPIKeys {
		keys = []string{}
	}
	incoming := collectIncomingAPIKeys(req.APIKey, req.APIKeys)
	keys = mergeAPIKeys(keys, incoming)
	setProviderAPIKeys(&p, keys)

	if idx >= 0 {
		cfg.APIProviders[idx] = p
	} else {
		cfg.APIProviders = append(cfg.APIProviders, p)
	}

	if len(req.Models) > 0 {
		if err := upsertProviderModels(cfg, p.Name, req.Models); err != nil {
			writeModelError(w, r, err)
			return
		}
	}

	if err := config.NormalizeModelConfig(cfg); err != nil {
		writeErrorReq(w, r, CodeBadRequest, err.Error())
		return
	}
	if updated, ok := cfg.Provider(p.Name); ok {
		if err := validateModelProviderInput(updated); err != nil {
			writeModelError(w, r, err)
			return
		}
	}
	if err := applyModelTaskBindings(cfg, req.BindPrimaryModel, req.BindTasks); err != nil {
		writeModelError(w, r, err)
		return
	}
	if err := config.NormalizeModelConfig(cfg); err != nil {
		writeErrorReq(w, r, CodeBadRequest, err.Error())
		return
	}
	if err := config.SaveModelConfigAt(path, cfg); err != nil {
		writeErrorReq(w, r, CodeInternal, err.Error())
		return
	}
	reloadErr := s.reloadModelConfigRuntime()
	writeJSONReq(w, r, buildModelConfigView(cfg, path, reloadErr))
}

func upsertProviderModels(cfg *config.ModelConfig, providerName string, raws []json.RawMessage) error {
	for _, raw := range raws {
		var probe struct {
			ModelIdentifier string `json:"model_identifier"`
			Name            string `json:"name"`
		}
		if err := json.Unmarshal(raw, &probe); err != nil {
			return modelBadRequest("models 条目格式非法: %v", err)
		}
		identifier := strings.TrimSpace(probe.ModelIdentifier)
		if identifier == "" {
			return modelBadRequest("模型 model_identifier 不能为空")
		}
		baseIdx := -1
		for i := range cfg.Models {
			if cfg.Models[i].APIProvider == providerName && strings.TrimSpace(cfg.Models[i].ModelIdentifier) == identifier {
				baseIdx = i
				break
			}
		}
		var base *config.ModelInfo
		if baseIdx >= 0 {
			cp := cfg.Models[baseIdx]
			base = &cp
		}
		m, err := decodeModelObject(raw, base)
		if err != nil {
			return modelBadRequest("%v", err)
		}
		m.APIProvider = providerName
		m.ModelIdentifier = strings.TrimSpace(m.ModelIdentifier)
		if m.ModelIdentifier == "" {
			return modelBadRequest("模型 model_identifier 不能为空")
		}
		if m.ModelType == "" {
			m.ModelType = "llm"
		}
		if !isValidModelType(m.ModelType) {
			return modelBadRequest("模型 %s 的 model_type 非法: %s", m.ModelIdentifier, m.ModelType)
		}
		m.Name = strings.TrimSpace(m.Name)
		hasName := rawJSONHasKey(raw, "name")

		if baseIdx >= 0 {
			if m.Name == "" {
				m.Name = m.ModelIdentifier
			}
			if other := findModelIndexByName(cfg, m.Name); other >= 0 && other != baseIdx {
				return modelConflict("模型名称冲突: 已存在名为 %s 的模型", m.Name)
			}
			cfg.Models[baseIdx] = m
			continue
		}

		name := m.Name
		if !hasName || name == "" {
			name = m.ModelIdentifier
			if other := findModelIndexByName(cfg, name); other >= 0 && cfg.Models[other].APIProvider != providerName {
				name = providerName + "/" + m.ModelIdentifier
			}
		}
		if other := findModelIndexByName(cfg, name); other >= 0 {
			// Same name already exists (possibly another provider/model): explicit names conflict;
			// auto-generated names with prefix also conflict only if that name is taken.
			if cfg.Models[other].APIProvider != providerName || cfg.Models[other].ModelIdentifier != m.ModelIdentifier {
				if hasName && m.Name != "" {
					return modelConflict("模型名称冲突: 已存在名为 %s 的模型", name)
				}
				return modelConflict("模型名称冲突: 请为模型 %s 指定唯一名称（建议使用 %s/%s）", m.ModelIdentifier, providerName, m.ModelIdentifier)
			}
		}
		m.Name = name
		cfg.Models = append(cfg.Models, m)
	}
	return nil
}

func isValidModelType(t string) bool {
	switch t {
	case "llm", "embedding", "image_embedding":
		return true
	default:
		return false
	}
}

func findModelIndexByName(cfg *config.ModelConfig, name string) int {
	for i := range cfg.Models {
		if cfg.Models[i].Name == name {
			return i
		}
	}
	return -1
}

func applyModelTaskBindings(cfg *config.ModelConfig, primary string, bindings map[string][]string) error {
	primary = strings.TrimSpace(primary)
	if primary != "" {
		if _, ok := cfg.Model(primary); !ok {
			return modelBadRequest("默认主模型不存在: %s", primary)
		}
		for _, task := range []string{"planner", "replyer", "utils", "fast_model"} {
			tc, ok := taskConfigPtr(cfg, task)
			if !ok {
				continue
			}
			tc.ModelList = []string{primary}
		}
	}
	for rawTask, list := range bindings {
		task := strings.TrimSpace(rawTask)
		tc, ok := taskConfigPtr(cfg, task)
		if !ok {
			return modelBadRequest("未知任务名: %s", task)
		}
		seen := map[string]bool{}
		cleaned := make([]string, 0, len(list))
		for _, rawName := range list {
			modelName := strings.TrimSpace(rawName)
			if modelName == "" {
				continue
			}
			if _, ok := cfg.Model(modelName); !ok {
				return modelBadRequest("任务 %s 引用了不存在的模型 %s", task, modelName)
			}
			if seen[modelName] {
				continue
			}
			seen[modelName] = true
			cleaned = append(cleaned, modelName)
		}
		tc.ModelList = cleaned
	}
	return nil
}

func (s *Service) apiModelProviderDelete(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.PathValue("name"))
	modelConfigMu.Lock()
	defer modelConfigMu.Unlock()
	path := s.modelConfigPath()
	cfg, err := config.LoadModelConfigFile(path)
	if err != nil {
		writeErrorReq(w, r, CodeInternal, err.Error())
		return
	}
	idx := -1
	for i := range cfg.APIProviders {
		if cfg.APIProviders[i].Name == name {
			idx = i
			break
		}
	}
	if idx < 0 {
		writeErrorReq(w, r, CodeNotFound, "供应商不存在: "+name)
		return
	}
	if len(cfg.APIProviders) <= 1 {
		writeErrorReq(w, r, CodeBadRequest, "至少保留一个模型供应商，无法删除最后一个供应商")
		return
	}
	removedModels := map[string]bool{}
	keptModels := make([]config.ModelInfo, 0, len(cfg.Models))
	for _, m := range cfg.Models {
		if m.APIProvider == name {
			removedModels[m.Name] = true
			continue
		}
		keptModels = append(keptModels, m)
	}
	cfg.Models = keptModels
	cfg.APIProviders = append(cfg.APIProviders[:idx], cfg.APIProviders[idx+1:]...)
	removeModelsFromTasks(cfg, removedModels)

	if err := config.NormalizeModelConfig(cfg); err != nil {
		writeErrorReq(w, r, CodeBadRequest, err.Error())
		return
	}
	if err := config.SaveModelConfigAt(path, cfg); err != nil {
		writeErrorReq(w, r, CodeInternal, err.Error())
		return
	}
	reloadErr := s.reloadModelConfigRuntime()
	writeJSONReq(w, r, buildModelConfigView(cfg, path, reloadErr))
}

func removeModelsFromTasks(cfg *config.ModelConfig, removed map[string]bool) {
	if len(removed) == 0 {
		return
	}
	for _, task := range modelTaskNames {
		tc, ok := taskConfigPtr(cfg, task)
		if !ok || len(tc.ModelList) == 0 {
			continue
		}
		kept := make([]string, 0, len(tc.ModelList))
		for _, name := range tc.ModelList {
			if removed[name] {
				continue
			}
			kept = append(kept, name)
		}
		tc.ModelList = kept
	}
}

func (s *Service) apiModelModelUpsert(w http.ResponseWriter, r *http.Request) {
	raw, err := readAllRequestBody(r)
	if err != nil {
		writeErrorReq(w, r, CodeBadRequest, "读取请求体失败: "+err.Error())
		return
	}
	var probe struct {
		Name            string `json:"name"`
		ModelIdentifier string `json:"model_identifier"`
		APIProvider     string `json:"api_provider"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		writeErrorReq(w, r, CodeBadRequest, "模型字段格式非法: "+err.Error())
		return
	}
	modelConfigMu.Lock()
	defer modelConfigMu.Unlock()
	path := s.modelConfigPath()
	cfg, err := config.LoadModelConfigFile(path)
	if err != nil {
		writeErrorReq(w, r, CodeInternal, err.Error())
		return
	}
	idx := -1
	if strings.TrimSpace(probe.Name) != "" {
		idx = findModelIndexByName(cfg, strings.TrimSpace(probe.Name))
	}
	var base *config.ModelInfo
	if idx >= 0 {
		cp := cfg.Models[idx]
		base = &cp
	}
	m, err := decodeModelObject(raw, base)
	if err != nil {
		writeErrorReq(w, r, CodeBadRequest, err.Error())
		return
	}
	m.Name = strings.TrimSpace(m.Name)
	m.ModelIdentifier = strings.TrimSpace(m.ModelIdentifier)
	m.APIProvider = strings.TrimSpace(m.APIProvider)
	if m.Name == "" {
		m.Name = m.ModelIdentifier
	}
	if m.Name == "" {
		writeErrorReq(w, r, CodeBadRequest, "模型 name 不能为空")
		return
	}
	if m.ModelIdentifier == "" {
		writeErrorReq(w, r, CodeBadRequest, "模型 model_identifier 不能为空")
		return
	}
	if m.ModelType == "" {
		m.ModelType = "llm"
	}
	if !isValidModelType(m.ModelType) {
		writeErrorReq(w, r, CodeBadRequest, "model_type 非法: "+m.ModelType)
		return
	}
	if _, ok := cfg.Provider(m.APIProvider); !ok {
		writeErrorReq(w, r, CodeBadRequest, "引用了不存在的供应商: "+m.APIProvider)
		return
	}
	if idx >= 0 {
		if other := findModelIndexByName(cfg, m.Name); other >= 0 && other != idx {
			writeErrorReq(w, r, CodeConflict, "模型名称已存在: "+m.Name)
			return
		}
		cfg.Models[idx] = m
	} else {
		if existing := findModelIndexByName(cfg, m.Name); existing >= 0 {
			// Upsert by name.
			cfg.Models[existing] = m
		} else {
			cfg.Models = append(cfg.Models, m)
		}
	}
	if err := config.NormalizeModelConfig(cfg); err != nil {
		writeErrorReq(w, r, CodeBadRequest, err.Error())
		return
	}
	if err := config.SaveModelConfigAt(path, cfg); err != nil {
		writeErrorReq(w, r, CodeInternal, err.Error())
		return
	}
	reloadErr := s.reloadModelConfigRuntime()
	writeJSONReq(w, r, buildModelConfigView(cfg, path, reloadErr))
}

func (s *Service) apiModelModelDelete(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.PathValue("name"))
	modelConfigMu.Lock()
	defer modelConfigMu.Unlock()
	path := s.modelConfigPath()
	cfg, err := config.LoadModelConfigFile(path)
	if err != nil {
		writeErrorReq(w, r, CodeInternal, err.Error())
		return
	}
	idx := findModelIndexByName(cfg, name)
	if idx < 0 {
		writeErrorReq(w, r, CodeNotFound, "模型不存在: "+name)
		return
	}
	cfg.Models = append(cfg.Models[:idx], cfg.Models[idx+1:]...)
	removeModelsFromTasks(cfg, map[string]bool{name: true})
	if err := config.NormalizeModelConfig(cfg); err != nil {
		writeErrorReq(w, r, CodeBadRequest, err.Error())
		return
	}
	if err := config.SaveModelConfigAt(path, cfg); err != nil {
		writeErrorReq(w, r, CodeInternal, err.Error())
		return
	}
	reloadErr := s.reloadModelConfigRuntime()
	writeJSONReq(w, r, buildModelConfigView(cfg, path, reloadErr))
}

type modelTaskUpdateRequest struct {
	ModelList         *[]string `json:"model_list"`
	MaxTokens         *int      `json:"max_tokens"`
	Temperature       *float64  `json:"temperature"`
	SelectionStrategy *string   `json:"selection_strategy"`
	HardTimeout       *float64  `json:"hard_timeout"`
	FirstTokenTimeout *float64  `json:"first_token_timeout"`
}

func (s *Service) apiModelTaskUpdate(w http.ResponseWriter, r *http.Request) {
	task := strings.TrimSpace(r.PathValue("task"))
	raw, err := readAllRequestBody(r)
	if err != nil {
		writeErrorReq(w, r, CodeBadRequest, "读取请求体失败: "+err.Error())
		return
	}
	var req modelTaskUpdateRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeErrorReq(w, r, CodeBadRequest, "任务字段格式非法: "+err.Error())
		return
	}
	modelConfigMu.Lock()
	defer modelConfigMu.Unlock()
	path := s.modelConfigPath()
	cfg, err := config.LoadModelConfigFile(path)
	if err != nil {
		writeErrorReq(w, r, CodeInternal, err.Error())
		return
	}
	tc, ok := taskConfigPtr(cfg, task)
	if !ok {
		writeErrorReq(w, r, CodeBadRequest, "未知任务名: "+task)
		return
	}
	if req.ModelList != nil {
		seen := map[string]bool{}
		cleaned := make([]string, 0, len(*req.ModelList))
		for _, rawName := range *req.ModelList {
			name := strings.TrimSpace(rawName)
			if name == "" || seen[name] {
				continue
			}
			if _, ok := cfg.Model(name); !ok {
				writeErrorReq(w, r, CodeBadRequest, fmt.Sprintf("任务 %s 引用了不存在的模型 %s", task, name))
				return
			}
			seen[name] = true
			cleaned = append(cleaned, name)
		}
		tc.ModelList = cleaned
	}
	if req.MaxTokens != nil {
		if *req.MaxTokens < 0 {
			writeErrorReq(w, r, CodeBadRequest, "max_tokens 不能为负数")
			return
		}
		tc.MaxTokens = *req.MaxTokens
	}
	if req.Temperature != nil {
		if *req.Temperature < 0 {
			writeErrorReq(w, r, CodeBadRequest, "temperature 不能为负数")
			return
		}
		tc.Temperature = *req.Temperature
	}
	if req.SelectionStrategy != nil {
		strategy := strings.ToLower(strings.TrimSpace(*req.SelectionStrategy))
		if !modelTaskStrategies[strategy] {
			writeErrorReq(w, r, CodeBadRequest, "selection_strategy 非法: "+strategy+"（可选 auto/balance/random/sequential/cheapest/fastest/capability）")
			return
		}
		tc.SelectionStrategy = strategy
	}
	if req.HardTimeout != nil {
		if *req.HardTimeout < 0 {
			writeErrorReq(w, r, CodeBadRequest, "hard_timeout 不能为负数")
			return
		}
		tc.HardTimeout = *req.HardTimeout
	}
	if req.FirstTokenTimeout != nil {
		if *req.FirstTokenTimeout < 0 {
			writeErrorReq(w, r, CodeBadRequest, "first_token_timeout 不能为负数")
			return
		}
		tc.FirstTokenTimeout = *req.FirstTokenTimeout
	}
	if err := config.NormalizeModelConfig(cfg); err != nil {
		writeErrorReq(w, r, CodeBadRequest, err.Error())
		return
	}
	if err := config.SaveModelConfigAt(path, cfg); err != nil {
		writeErrorReq(w, r, CodeInternal, err.Error())
		return
	}
	reloadErr := s.reloadModelConfigRuntime()
	writeJSONReq(w, r, buildModelConfigView(cfg, path, reloadErr))
}

func (s *Service) apiModelReload(w http.ResponseWriter, r *http.Request) {
	modelConfigMu.Lock()
	defer modelConfigMu.Unlock()
	path := s.modelConfigPath()
	cfg, err := config.LoadModelConfigFile(path)
	if err != nil {
		writeErrorReq(w, r, CodeInternal, err.Error())
		return
	}
	reloadErr := s.reloadModelConfigRuntime()
	writeJSONReq(w, r, buildModelConfigView(cfg, path, reloadErr))
}

// ---------------------------------------------------------------------------
// built-in provider presets (frontend wizard)
// ---------------------------------------------------------------------------

type modelProviderPreset struct {
	ID                string   `json:"id"`
	Label             string   `json:"label"`
	Description       string   `json:"description"`
	ProviderName      string   `json:"provider_name"`
	BaseURL           string   `json:"base_url"`
	ClientType        string   `json:"client_type"`
	AuthType          string   `json:"auth_type"`
	AuthHeaderName    string   `json:"auth_header_name"`
	AuthHeaderPrefix  string   `json:"auth_header_prefix"`
	AuthQueryName     string   `json:"auth_query_name,omitempty"`
	RequiresKey       bool     `json:"requires_key"`
	PromptCaching     bool     `json:"prompt_caching"`
	AnthropicCache    bool     `json:"anthropic_cache"`
	SuggestedModels   []string `json:"suggested_models"`
	DefaultModel      string   `json:"default_model"`
	Tags              []string `json:"tags"`
	ModelListEndpoint string   `json:"model_list_endpoint,omitempty"`
}

func modelProviderPresets() []modelProviderPreset {
	return []modelProviderPreset{
		{
			ID: "deepseek", Label: "DeepSeek", Description: "DeepSeek 官方 OpenAI 兼容接口，性价比高",
			ProviderName: "DeepSeek", BaseURL: "https://api.deepseek.com",
			ClientType: "openai", AuthType: "bearer", AuthHeaderName: "Authorization", AuthHeaderPrefix: "Bearer",
			RequiresKey: true, SuggestedModels: []string{"deepseek-chat", "deepseek-reasoner"},
			DefaultModel: "deepseek-chat", Tags: []string{"推荐", "国产", "高性价比"},
		},
		{
			ID: "openai", Label: "OpenAI", Description: "OpenAI 官方 API（GPT / o 系列）",
			ProviderName: "OpenAI", BaseURL: "https://api.openai.com/v1",
			ClientType: "openai", AuthType: "bearer", AuthHeaderName: "Authorization", AuthHeaderPrefix: "Bearer",
			RequiresKey: true, SuggestedModels: []string{"gpt-4o-mini", "gpt-4o", "gpt-4.1"},
			DefaultModel: "gpt-4o-mini", Tags: []string{"海外", "官方"},
		},
		{
			ID: "anthropic", Label: "Anthropic Claude", Description: "Anthropic Messages 原生协议，支持 prompt caching",
			ProviderName: "Anthropic", BaseURL: "https://api.anthropic.com",
			ClientType: "anthropic", AuthType: "header", AuthHeaderName: "x-api-key", AuthHeaderPrefix: "",
			RequiresKey: true, PromptCaching: true, AnthropicCache: true,
			SuggestedModels: []string{"claude-sonnet-4-5", "claude-haiku-4-5", "claude-opus-4-1"},
			DefaultModel:    "claude-sonnet-4-5", Tags: []string{"海外", "长上下文", "Prompt Caching"},
		},
		{
			ID: "gemini", Label: "Google Gemini", Description: "Google Gemini 原生 generateContent 接口",
			ProviderName: "Google Gemini", BaseURL: "https://generativelanguage.googleapis.com/v1beta",
			ClientType: "gemini", AuthType: "query", AuthHeaderName: "Authorization", AuthHeaderPrefix: "Bearer", AuthQueryName: "key",
			RequiresKey: true, SuggestedModels: []string{"gemini-2.5-flash", "gemini-2.5-pro"},
			DefaultModel: "gemini-2.5-flash", Tags: []string{"海外", "多模态"},
		},
		{
			ID: "openrouter", Label: "OpenRouter", Description: "聚合多家模型的一站式 OpenAI 兼容网关",
			ProviderName: "OpenRouter", BaseURL: "https://openrouter.ai/api/v1",
			ClientType: "openai", AuthType: "bearer", AuthHeaderName: "Authorization", AuthHeaderPrefix: "Bearer",
			RequiresKey: true, SuggestedModels: []string{"openai/gpt-4o-mini", "anthropic/claude-sonnet-4.5"},
			DefaultModel: "openai/gpt-4o-mini", Tags: []string{"聚合", "海外"},
		},
		{
			ID: "siliconflow", Label: "硅基流动 SiliconFlow", Description: "国内模型托管平台（DeepSeek / Qwen / GLM 等）",
			ProviderName: "SiliconFlow", BaseURL: "https://api.siliconflow.cn/v1",
			ClientType: "openai", AuthType: "bearer", AuthHeaderName: "Authorization", AuthHeaderPrefix: "Bearer",
			RequiresKey: true, SuggestedModels: []string{"deepseek-ai/DeepSeek-V3", "Qwen/Qwen2.5-72B-Instruct"},
			DefaultModel: "deepseek-ai/DeepSeek-V3", Tags: []string{"国产", "聚合"},
		},
		{
			ID: "ollama", Label: "Ollama（本地）", Description: "本机 Ollama，无需 API Key，需先启动 ollama serve",
			ProviderName: "Ollama", BaseURL: "http://127.0.0.1:11434/v1",
			ClientType: "openai", AuthType: "none", AuthHeaderName: "Authorization", AuthHeaderPrefix: "Bearer",
			RequiresKey: false, SuggestedModels: []string{"qwen2.5:7b", "llama3.1:8b"},
			DefaultModel: "qwen2.5:7b", Tags: []string{"本地", "无需密钥"},
		},
		{
			ID: "moonshot", Label: "Moonshot / Kimi", Description: "月之暗面 Kimi 模型（OpenAI 兼容）",
			ProviderName: "Moonshot", BaseURL: "https://api.moonshot.cn/v1",
			ClientType: "openai", AuthType: "bearer", AuthHeaderName: "Authorization", AuthHeaderPrefix: "Bearer",
			RequiresKey: true, SuggestedModels: []string{"moonshot-v1-8k", "moonshot-v1-32k", "kimi-k2-0711-preview"},
			DefaultModel: "moonshot-v1-8k", Tags: []string{"国产", "长上下文"},
		},
		{
			ID: "zhipu", Label: "智谱 GLM", Description: "智谱 AI 开放平台 GLM 系列模型",
			ProviderName: "Zhipu", BaseURL: "https://open.bigmodel.cn/api/paas/v4",
			ClientType: "openai", AuthType: "bearer", AuthHeaderName: "Authorization", AuthHeaderPrefix: "Bearer",
			RequiresKey: true, SuggestedModels: []string{"glm-4-flash", "glm-4-plus", "glm-4-air"},
			DefaultModel: "glm-4-flash", Tags: []string{"国产", "高性价比"},
		},
		{
			ID: "qwen", Label: "通义千问 Qwen / DashScope", Description: "阿里云百炼 DashScope 兼容模式",
			ProviderName: "DashScope", BaseURL: "https://dashscope.aliyuncs.com/compatible-mode/v1",
			ClientType: "openai", AuthType: "bearer", AuthHeaderName: "Authorization", AuthHeaderPrefix: "Bearer",
			RequiresKey: true, SuggestedModels: []string{"qwen-plus", "qwen-turbo", "qwen-max"},
			DefaultModel: "qwen-plus", Tags: []string{"国产", "官方"},
		},
		{
			ID: "groq", Label: "Groq", Description: "Groq 高速推理（Llama / Mixtral 等）",
			ProviderName: "Groq", BaseURL: "https://api.groq.com/openai/v1",
			ClientType: "openai", AuthType: "bearer", AuthHeaderName: "Authorization", AuthHeaderPrefix: "Bearer",
			RequiresKey: true, SuggestedModels: []string{"llama-3.3-70b-versatile", "llama-3.1-8b-instant"},
			DefaultModel: "llama-3.3-70b-versatile", Tags: []string{"海外", "高速"},
		},
		{
			ID: "mistral", Label: "Mistral AI", Description: "Mistral 官方 API（OpenAI 兼容）",
			ProviderName: "Mistral", BaseURL: "https://api.mistral.ai/v1",
			ClientType: "openai", AuthType: "bearer", AuthHeaderName: "Authorization", AuthHeaderPrefix: "Bearer",
			RequiresKey: true, SuggestedModels: []string{"mistral-small-latest", "mistral-large-latest"},
			DefaultModel: "mistral-small-latest", Tags: []string{"海外", "官方"},
		},
		{
			ID: "xai", Label: "xAI Grok", Description: "xAI Grok 系列模型（OpenAI 兼容）",
			ProviderName: "xAI", BaseURL: "https://api.x.ai/v1",
			ClientType: "openai", AuthType: "bearer", AuthHeaderName: "Authorization", AuthHeaderPrefix: "Bearer",
			RequiresKey: true, SuggestedModels: []string{"grok-3-mini", "grok-3"},
			DefaultModel: "grok-3-mini", Tags: []string{"海外", "官方"},
		},
		{
			ID: "custom", Label: "自定义 OpenAI 兼容", Description: "任意 OpenAI Chat Completions 兼容接口（vLLM / LM Studio / 中转站等）",
			ProviderName: "", BaseURL: "",
			ClientType: "openai", AuthType: "bearer", AuthHeaderName: "Authorization", AuthHeaderPrefix: "Bearer",
			RequiresKey: true, SuggestedModels: []string{}, DefaultModel: "", Tags: []string{"自定义"},
		},
	}
}
