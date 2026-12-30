package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/maibot/maibot/internal/paths"
)

// AuthType 是 OpenAI 兼容接口的鉴权方式。
type AuthType string

// 鉴权方式常量。
const (
	AuthBearer AuthType = "bearer"
	AuthHeader AuthType = "header"
	AuthQuery  AuthType = "query"
	AuthNone   AuthType = "none"
)

// ReasoningParseMode 是推理内容解析策略。
type ReasoningParseMode string

// 推理内容解析策略常量。
const (
	ReasoningAuto     ReasoningParseMode = "auto"
	ReasoningNative   ReasoningParseMode = "native"
	ReasoningThinkTag ReasoningParseMode = "think_tag"
	ReasoningNone     ReasoningParseMode = "none"
)

// ToolArgumentParseMode 是工具调用参数解析策略。
type ToolArgumentParseMode string

// 工具参数解析策略常量。
const (
	ToolArgAuto         ToolArgumentParseMode = "auto"
	ToolArgStrict       ToolArgumentParseMode = "strict"
	ToolArgRepair       ToolArgumentParseMode = "repair"
	ToolArgDoubleDecode ToolArgumentParseMode = "double_decode"
)

// APIProvider 描述一个 API 提供方。
type APIProvider struct {
	Name    string `toml:"name" json:"name"`
	BaseURL string `toml:"base_url" json:"base_url"`
	APIKey  string `toml:"api_key" json:"-"`
	// APIKeys 是同一提供方的多密钥池；与 APIKey 合并去重，空值忽略。
	APIKeys []string `toml:"api_keys" json:"-"`
	// KeyCooldown 是密钥遇到鉴权/限流错误后的默认冷却秒数。
	KeyCooldown           int                   `toml:"key_cooldown" json:"key_cooldown"`
	ClientType            string                `toml:"client_type" json:"client_type"`
	AuthType              AuthType              `toml:"auth_type" json:"auth_type"`
	AuthHeaderName        string                `toml:"auth_header_name" json:"auth_header_name"`
	AuthHeaderPrefix      string                `toml:"auth_header_prefix" json:"auth_header_prefix"`
	AuthQueryName         string                `toml:"auth_query_name" json:"auth_query_name"`
	DefaultHeaders        map[string]string     `toml:"default_headers" json:"default_headers"`
	DefaultQuery          map[string]string     `toml:"default_query" json:"default_query"`
	Organization          string                `toml:"organization" json:"organization"`
	Project               string                `toml:"project" json:"project"`
	ModelListEndpoint     string                `toml:"model_list_endpoint" json:"model_list_endpoint"`
	ReasoningParseMode    ReasoningParseMode    `toml:"reasoning_parse_mode" json:"reasoning_parse_mode"`
	ToolArgumentParseMode ToolArgumentParseMode `toml:"tool_argument_parse_mode" json:"tool_argument_parse_mode"`
	MaxRetry              int                   `toml:"max_retry" json:"max_retry"`
	Timeout               int                   `toml:"timeout" json:"timeout"`
	RetryInterval         int                   `toml:"retry_interval" json:"retry_interval"`
	// RetryMaxInterval 是指数退避/Retry-After 等待的上限秒数。
	RetryMaxInterval int `toml:"retry_max_interval" json:"retry_max_interval"`
	// StreamIdleTimeout 是流式响应无新字节的空闲超时秒数。
	StreamIdleTimeout int `toml:"stream_idle_timeout" json:"stream_idle_timeout"`
	// ForceStreamMode 为 true 时该提供方下的模型默认走流式聚合。
	ForceStreamMode bool `toml:"force_stream_mode" json:"force_stream_mode"`
	// PromptCaching / AnthropicCache 控制 Anthropic Messages 的 prompt caching。
	PromptCaching  bool `toml:"prompt_caching" json:"prompt_caching"`
	AnthropicCache bool `toml:"anthropic_cache" json:"anthropic_cache"`
}

// MergedAPIKeys 返回 APIKey 与 APIKeys 合并去重后的密钥列表（保持顺序，忽略空值）。
// 注意：返回值包含密钥明文，仅用于内部注入客户端，禁止写入日志/响应。
func (p *APIProvider) MergedAPIKeys() []string {
	seen := make(map[string]struct{})
	out := make([]string, 0, 1+len(p.APIKeys))
	add := func(k string) {
		k = strings.TrimSpace(k)
		if k == "" {
			return
		}
		if _, ok := seen[k]; ok {
			return
		}
		seen[k] = struct{}{}
		out = append(out, k)
	}
	add(p.APIKey)
	for _, k := range p.APIKeys {
		add(k)
	}
	return out
}

// Validate 检查提供方配置的完整性。
func (p *APIProvider) Validate() error {
	if p.Name == "" {
		return errors.New("配置校验失败: api_providers.name 不能为空")
	}
	if p.AuthType != AuthNone && len(p.MergedAPIKeys()) == 0 {
		return fmt.Errorf("配置校验失败: 提供方 %s 的 api_key/api_keys 为空", p.Name)
	}
	if p.BaseURL == "" && p.ClientType != "gemini" && p.ClientType != "anthropic" {
		return fmt.Errorf("配置校验失败: 提供方 %s 的 base_url 为空", p.Name)
	}
	if p.AuthType == AuthHeader && strings.TrimSpace(p.AuthHeaderName) == "" && p.ClientType != "anthropic" {
		return fmt.Errorf("配置校验失败: 提供方 %s 在 auth_type=header 时 auth_header_name 不能为空", p.Name)
	}
	if p.AuthType == AuthQuery && strings.TrimSpace(p.AuthQueryName) == "" {
		return fmt.Errorf("配置校验失败: 提供方 %s 在 auth_type=query 时 auth_query_name 不能为空", p.Name)
	}
	return nil
}

// ModelPricePeriod 是按时段生效的模型价格。
type ModelPricePeriod struct {
	StartTime    string  `toml:"start_time" json:"start_time"`
	EndTime      string  `toml:"end_time" json:"end_time"`
	PriceIn      float64 `toml:"price_in" json:"price_in"`
	PriceOut     float64 `toml:"price_out" json:"price_out"`
	CachePriceIn float64 `toml:"cache_price_in" json:"cache_price_in"`
}

// ModelInfo 描述一个可用模型。
type ModelInfo struct {
	ModelType       string             `toml:"model_type" json:"model_type"`
	ModelIdentifier string             `toml:"model_identifier" json:"model_identifier"`
	Name            string             `toml:"name" json:"name"`
	APIProvider     string             `toml:"api_provider" json:"api_provider"`
	PriceIn         float64            `toml:"price_in" json:"price_in"`
	CachePriceIn    float64            `toml:"cache_price_in" json:"cache_price_in"`
	PriceOut        float64            `toml:"price_out" json:"price_out"`
	PricePeriods    []ModelPricePeriod `toml:"price_periods" json:"price_periods"`
	Temperature     *float64           `toml:"temperature" json:"temperature"`
	SendTemperature bool               `toml:"send_temperature" json:"send_temperature"`
	MaxTokens       *int               `toml:"max_tokens" json:"max_tokens"`
	// ContextLength 是模型的上下文窗口（token）。
	//
	// 用于按 token 占用触发上下文压缩（对齐 Hermes 的 context_compressor）。
	// 0 表示未知——此时按消息条数触发。
	ContextLength   int            `toml:"context_length" json:"context_length"`
	ForceStreamMode bool           `toml:"force_stream_mode" json:"force_stream_mode"`
	Visual          bool           `toml:"visual" json:"visual"`
	ExtraParams     map[string]any `toml:"extra_params" json:"extra_params"`
}

// Validate 检查模型配置的完整性。
func (m *ModelInfo) Validate() error {
	m.ModelIdentifier = strings.TrimSpace(m.ModelIdentifier)
	if m.ModelIdentifier == "" {
		return errors.New("配置校验失败: 模型 model_identifier 不能为空")
	}
	if m.Name == "" {
		return fmt.Errorf("配置校验失败: 模型 %s 的 name 不能为空", m.ModelIdentifier)
	}
	if m.APIProvider == "" {
		return fmt.Errorf("配置校验失败: 模型 %s 的 api_provider 不能为空", m.Name)
	}
	switch m.ModelType {
	case "llm", "embedding", "image_embedding":
	default:
		return fmt.Errorf("配置校验失败: 模型 %s 的 model_type 非法: %s", m.Name, m.ModelType)
	}
	return nil
}

// TaskConfig 描述一个模型任务（可多模型负载均衡）。
type TaskConfig struct {
	ModelList         []string `toml:"model_list" json:"model_list"`
	MaxTokens         int      `toml:"max_tokens" json:"max_tokens"`
	Temperature       float64  `toml:"temperature" json:"temperature"`
	SelectionStrategy string   `toml:"selection_strategy" json:"selection_strategy"`
	HardTimeout       float64  `toml:"hard_timeout" json:"hard_timeout"`
	// FirstTokenTimeout 是流式调用的首 token 超时秒数；0 表示关闭。
	FirstTokenTimeout float64 `toml:"first_token_timeout" json:"first_token_timeout"`
}

// ModelTaskConfig 汇总全部任务配置。
type ModelTaskConfig struct {
	WebSearch      TaskConfig `toml:"web_search" json:"web_search"`
	Replyer        TaskConfig `toml:"replyer" json:"replyer"`
	Planner        TaskConfig `toml:"planner" json:"planner"`
	Memory         TaskConfig `toml:"memory" json:"memory"`
	Utils          TaskConfig `toml:"utils" json:"utils"`
	Learner        TaskConfig `toml:"learner" json:"learner"`
	FastModel      TaskConfig `toml:"fast_model" json:"fast_model"`
	Emoji          TaskConfig `toml:"emoji" json:"emoji"`
	VLM            TaskConfig `toml:"vlm" json:"vlm"`
	Voice          TaskConfig `toml:"voice" json:"voice"`
	Embedding      TaskConfig `toml:"embedding" json:"embedding"`
	ImageEmbedding TaskConfig `toml:"image_embedding" json:"image_embedding"`
}

// ModelConfig 是 model_config.toml 的完整结构。
type ModelConfig struct {
	APIProviders    []APIProvider   `toml:"api_providers" json:"api_providers"`
	Models          []ModelInfo     `toml:"models" json:"models"`
	ModelTaskConfig ModelTaskConfig `toml:"model_task_config" json:"model_task_config"`
}

// Provider 按名称查找提供方。
func (c *ModelConfig) Provider(name string) (*APIProvider, bool) {
	for i := range c.APIProviders {
		if c.APIProviders[i].Name == name {
			return &c.APIProviders[i], true
		}
	}
	return nil, false
}

// Model 按名称查找模型。
func (c *ModelConfig) Model(name string) (*ModelInfo, bool) {
	for i := range c.Models {
		if c.Models[i].Name == name {
			return &c.Models[i], true
		}
	}
	return nil, false
}

// Task 返回指定任务配置。
func (c *ModelConfig) Task(name string) (TaskConfig, bool) {
	switch name {
	case "web_search":
		return c.ModelTaskConfig.WebSearch, true
	case "replyer":
		return c.ModelTaskConfig.Replyer, true
	case "planner":
		return c.ModelTaskConfig.Planner, true
	case "memory":
		return c.ModelTaskConfig.Memory, true
	case "utils":
		return c.ModelTaskConfig.Utils, true
	case "learner":
		return c.ModelTaskConfig.Learner, true
	case "fast_model":
		return c.ModelTaskConfig.FastModel, true
	case "emoji":
		return c.ModelTaskConfig.Emoji, true
	case "vlm":
		return c.ModelTaskConfig.VLM, true
	case "voice":
		return c.ModelTaskConfig.Voice, true
	case "embedding":
		return c.ModelTaskConfig.Embedding, true
	case "image_embedding":
		return c.ModelTaskConfig.ImageEmbedding, true
	default:
		return TaskConfig{}, false
	}
}

// Resolve 解析任务使用的模型列表；为空时回退到 utils，再回退到任意 llm 模型。
func (c *ModelConfig) Resolve(taskName string) []ModelInfo {
	if task, ok := c.Task(taskName); ok && len(task.ModelList) > 0 {
		return c.modelsByName(task.ModelList)
	}
	if utils, ok := c.Task("utils"); ok && len(utils.ModelList) > 0 {
		return c.modelsByName(utils.ModelList)
	}
	fallback := make([]ModelInfo, 0, len(c.Models))
	for _, m := range c.Models {
		if m.ModelType == "llm" {
			fallback = append(fallback, m)
		}
	}
	return fallback
}

// ContextLengthForTask 返回某个任务档位所选模型的上下文窗口（token）。
//
// 取该档位候选模型里**最大**的窗口——压缩阈值按最宽的那个算，
// 否则会在能力更强的模型上过早触发压缩。
// 没有配置任何窗口时返回 0（未知 → 按消息条数触发）。
func (c *ModelConfig) ContextLengthForTask(taskName string) int {
	best := 0
	for _, m := range c.Resolve(taskName) {
		if m.ContextLength > best {
			best = m.ContextLength
		}
	}
	return best
}

// MaxOutputTokensForTask 返回某个任务档位的输出预留（token）。
//
// 取候选模型里**最小**的 max_tokens 作为保守预留——预留小了会高估输入窗口。
func (c *ModelConfig) MaxOutputTokensForTask(taskName string) int {
	smallest := 0
	for _, m := range c.Resolve(taskName) {
		if m.MaxTokens == nil || *m.MaxTokens <= 0 {
			continue
		}
		if smallest == 0 || *m.MaxTokens < smallest {
			smallest = *m.MaxTokens
		}
	}
	return smallest
}

func (c *ModelConfig) modelsByName(names []string) []ModelInfo {
	out := make([]ModelInfo, 0, len(names))
	for _, name := range names {
		if m, ok := c.Model(name); ok {
			out = append(out, *m)
		}
	}
	return out
}

// Validate 校验整个模型配置。
func (c *ModelConfig) Validate() error {
	if len(c.APIProviders) == 0 {
		return errors.New("配置校验失败: model_config.api_providers 不能为空")
	}
	providerNames := make(map[string]struct{}, len(c.APIProviders))
	for i := range c.APIProviders {
		if err := c.APIProviders[i].Validate(); err != nil {
			return err
		}
		providerNames[c.APIProviders[i].Name] = struct{}{}
	}
	modelNames := make(map[string]struct{}, len(c.Models))
	for i := range c.Models {
		if err := c.Models[i].Validate(); err != nil {
			return err
		}
		if _, ok := providerNames[c.Models[i].APIProvider]; !ok {
			return fmt.Errorf("配置校验失败: 模型 %s 引用了不存在的提供方 %s", c.Models[i].Name, c.Models[i].APIProvider)
		}
		modelNames[c.Models[i].Name] = struct{}{}
	}
	tasks := map[string]TaskConfig{
		"web_search": c.ModelTaskConfig.WebSearch, "replyer": c.ModelTaskConfig.Replyer,
		"planner": c.ModelTaskConfig.Planner, "memory": c.ModelTaskConfig.Memory,
		"utils": c.ModelTaskConfig.Utils, "learner": c.ModelTaskConfig.Learner,
		"fast_model": c.ModelTaskConfig.FastModel, "emoji": c.ModelTaskConfig.Emoji,
		"vlm": c.ModelTaskConfig.VLM, "voice": c.ModelTaskConfig.Voice,
		"embedding": c.ModelTaskConfig.Embedding, "image_embedding": c.ModelTaskConfig.ImageEmbedding,
	}
	names := make([]string, 0, len(tasks))
	for k := range tasks {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, name := range names {
		for _, modelName := range tasks[name].ModelList {
			if _, ok := modelNames[modelName]; !ok {
				return fmt.Errorf("配置校验失败: 任务 %s 引用了不存在的模型 %s", name, modelName)
			}
		}
	}
	return nil
}

// LoadModelConfigFile 读取指定路径的模型配置；文件缺失时写入默认模板。
//
// 该函数供 WebUI 等控制面直接读写部署目录中的 model_config.toml，
// 与 Manager.Load 使用的解析/校验规则保持一致。
func LoadModelConfigFile(path string) (*ModelConfig, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("模型配置路径不能为空")
	}
	return loadModelConfig(path)
}

// NormalizeModelConfig 补齐模型配置缺省值并执行完整校验。
func NormalizeModelConfig(cfg *ModelConfig) error {
	if cfg == nil {
		return errors.New("模型配置为空")
	}
	applyModelDefaults(cfg)
	return cfg.Validate()
}

// SaveModelConfigAt 将模型配置原子写入指定路径（临时文件 + fsync + rename，权限 0600）。
//
// 写入前不修改 cfg；调用方需要补默认值/校验时先调用 NormalizeModelConfig。
func SaveModelConfigAt(path string, cfg *ModelConfig) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("模型配置路径不能为空")
	}
	if cfg == nil {
		return errors.New("模型配置为空")
	}
	data, err := toml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("序列化模型配置失败: %w", err)
	}
	dir := filepath.Dir(path)
	if err := paths.EnsureDir(dir); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".model_config-*.tmp")
	if err != nil {
		return fmt.Errorf("创建模型配置临时文件失败: %w", err)
	}
	tmpName := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	// Windows 上 chmod 基本是 no-op；忽略错误，POSIX 下确保临时文件为 0600。
	_ = f.Chmod(0o600)
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("写入模型配置临时文件失败: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("同步模型配置临时文件失败: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("关闭模型配置临时文件失败: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("替换模型配置文件失败: %w", err)
	}
	cleanup = false
	_ = os.Chmod(path, 0o600)
	return nil
}

// loadModelConfig 读取模型配置；缺失时写入默认模板。
func loadModelConfig(path string) (*ModelConfig, error) {
	if _, err := os.Stat(path); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("检查模型配置文件失败: %w", err)
		}
		cfg := DefaultModelConfig()
		if err := writeTOML(path, cfg); err != nil {
			return nil, err
		}
		return cfg, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取模型配置文件失败: %w", err)
	}
	cfg := DefaultModelConfig()
	if err := toml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("解析模型配置文件 %s 失败: %w", path, err)
	}
	applyModelDefaults(cfg)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// applyModelDefaults 为缺省字段补齐默认值。
func applyModelDefaults(cfg *ModelConfig) {
	for i := range cfg.APIProviders {
		p := &cfg.APIProviders[i]
		if p.ClientType == "" {
			p.ClientType = "openai"
		}
		if p.ClientType == "anthropic" {
			if strings.TrimSpace(p.BaseURL) == "" {
				p.BaseURL = "https://api.anthropic.com"
			}
			if p.AuthType == "" {
				p.AuthType = AuthHeader
			}
			if p.AuthType == AuthHeader && strings.TrimSpace(p.AuthHeaderName) == "" {
				p.AuthHeaderName = "x-api-key"
			}
			// Anthropic 默认无前缀；仅当调用方显式设置 auth_header_prefix 时保留。
			if p.AuthType != AuthHeader {
				if p.AuthHeaderName == "" {
					p.AuthHeaderName = "Authorization"
				}
				if p.AuthHeaderPrefix == "" {
					p.AuthHeaderPrefix = "Bearer"
				}
			}
		} else {
			if p.AuthType == "" {
				p.AuthType = AuthBearer
			}
			if p.AuthHeaderName == "" {
				p.AuthHeaderName = "Authorization"
			}
			if p.AuthHeaderPrefix == "" {
				p.AuthHeaderPrefix = "Bearer"
			}
		}
		if p.AuthQueryName == "" {
			p.AuthQueryName = "api_key"
		}
		if p.ModelListEndpoint == "" {
			p.ModelListEndpoint = "/models"
		}
		if p.ReasoningParseMode == "" {
			p.ReasoningParseMode = ReasoningAuto
		}
		if p.ToolArgumentParseMode == "" {
			p.ToolArgumentParseMode = ToolArgAuto
		}
		if p.Timeout <= 0 {
			p.Timeout = 120
		}
		if p.RetryInterval <= 0 {
			p.RetryInterval = 4
		}
		if p.KeyCooldown <= 0 {
			p.KeyCooldown = 60
		}
		if p.RetryMaxInterval <= 0 {
			p.RetryMaxInterval = 60
		}
		if p.StreamIdleTimeout <= 0 {
			p.StreamIdleTimeout = 60
		}
		if p.DefaultHeaders == nil {
			p.DefaultHeaders = map[string]string{}
		}
		if p.DefaultQuery == nil {
			p.DefaultQuery = map[string]string{}
		}
	}
	for i := range cfg.Models {
		m := &cfg.Models[i]
		if m.ModelType == "" {
			m.ModelType = "llm"
		}
		if m.ExtraParams == nil {
			m.ExtraParams = map[string]any{}
		}
	}
	tasks := []*TaskConfig{
		&cfg.ModelTaskConfig.WebSearch, &cfg.ModelTaskConfig.Replyer, &cfg.ModelTaskConfig.Planner,
		&cfg.ModelTaskConfig.Memory, &cfg.ModelTaskConfig.Utils, &cfg.ModelTaskConfig.Learner,
		&cfg.ModelTaskConfig.FastModel, &cfg.ModelTaskConfig.Emoji, &cfg.ModelTaskConfig.VLM,
		&cfg.ModelTaskConfig.Voice, &cfg.ModelTaskConfig.Embedding, &cfg.ModelTaskConfig.ImageEmbedding,
	}
	for _, t := range tasks {
		if t.SelectionStrategy == "" {
			t.SelectionStrategy = "balance"
		}
		if t.MaxTokens <= 0 {
			t.MaxTokens = 8192
		}
		if t.HardTimeout <= 0 {
			t.HardTimeout = 240
		}
		if t.FirstTokenTimeout < 0 {
			t.FirstTokenTimeout = 0
		}
	}
}
