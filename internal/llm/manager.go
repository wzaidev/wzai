package llm

import (
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/config"
)

// Manager 依据 model_config.toml 解析任务模型并做负载均衡与重试。
type Manager struct {
	mu        sync.RWMutex
	cfg       *config.ModelConfig
	clients   map[string]Client
	rr        map[string]*uint64
	log       *logger.Logger
	listeners []func(*config.ModelConfig)
	// auxSlots 是辅助任务 → model_task_config 档位的映射（省钱配置）。
	auxSlots map[config.AuxiliaryTask]string
	// costGuard 是成本守卫（单次成本上限 + 周期预算 + 熔断）。
	costGuard *CostGuard
}

// NewManager 创建模型管理器。
func NewManager(cfg *config.ModelConfig) *Manager {
	m := &Manager{
		cfg:     cfg,
		clients: make(map[string]Client),
		rr:      make(map[string]*uint64),
		log:     logger.Get("llm"),
	}
	m.rebuildClients()
	return m
}

// OnReload 注册模型配置变更回调。
func (m *Manager) OnReload(fn func(*config.ModelConfig)) { m.listeners = append(m.listeners, fn) }

// Reload 替换模型配置并重建客户端。
func (m *Manager) Reload(cfg *config.ModelConfig) {
	m.mu.Lock()
	m.cfg = cfg
	m.clients = make(map[string]Client)
	m.mu.Unlock()
	m.rebuildClients()
	for _, fn := range m.listeners {
		fn(cfg)
	}
}

func (m *Manager) rebuildClients() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cfg == nil {
		return
	}
	for _, p := range m.cfg.APIProviders {
		m.clients[p.Name] = newClient(p)
	}
}

// newClient 按 client_type 选择实现。
func newClient(p config.APIProvider) Client {
	switch p.ClientType {
	case "gemini":
		return NewGeminiClient(p)
	case "openai_responses":
		return NewResponsesClient(p)
	default:
		return NewOpenAIClient(p)
	}
}

// CostGuard 返回成本守卫（可能为 nil）。
func (m *Manager) CostGuard() *CostGuard {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.costGuard
}

// SetCostGuard 设置成本守卫。
func (m *Manager) SetCostGuard(guard *CostGuard) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.costGuard = guard
}

// isAuxiliaryTask 判断任务是否走辅助任务路径。
//
// 判定：任务名本身是辅助任务名，或任务名命中辅助槽位（辅助槽位指向的档位名）。
func (m *Manager) isAuxiliaryTask(taskName string) bool {
	m.mu.RLock()
	slots := m.auxSlots
	m.mu.RUnlock()
	if len(slots) == 0 {
		return false
	}
	if IsAuxiliaryTask(taskName) {
		return true
	}
	for _, slot := range slots {
		if slot == taskName {
			return true
		}
	}
	return false
}

// baselineModel 返回成本比较的基准模型（主任务用的模型）。
func (m *Manager) baselineModel(taskName string) *config.ModelInfo {
	cfg := m.Config()
	if cfg == nil {
		return nil
	}
	// 基准取主任务（planner）的第一个候选；没有则退回本任务。
	base := m.Orders("planner")
	if len(base) == 0 {
		base = m.Orders(taskName)
	}
	if len(base) == 0 {
		return nil
	}
	model := base[0]
	return &model
}

// SetAuxiliarySlots 设置辅助任务 → model_task_config 档位的映射。
//
// 对齐 Hermes 的 auxiliary.<task> 段：每个辅助任务（压缩摘要、记忆整理、
// 审批分类、复盘、自我复盘、标题生成）可以独立选模型档位。
//
// 这是省钱的入口：辅助活默认落在便宜的档位（utils / fast_model），
// 而不是主对话的贵模型（planner）。
func (m *Manager) SetAuxiliarySlots(slots map[config.AuxiliaryTask]string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.auxSlots = make(map[config.AuxiliaryTask]string, len(slots))
	for k, v := range slots {
		m.auxSlots[k] = v
	}
}

// AuxiliaryTaskSlot 返回辅助任务应当使用的 model_task_config 档位。
//
// 未配置时返回 fallback（调用方传的默认值）。
func (m *Manager) AuxiliaryTaskSlot(task config.AuxiliaryTask, fallback string) string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if slot, ok := m.auxSlots[task]; ok && slot != "" {
		return slot
	}
	return fallback
}

// AuxiliarySlots 返回当前辅助任务档位映射（副本）。
func (m *Manager) AuxiliarySlots() map[config.AuxiliaryTask]string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[config.AuxiliaryTask]string, len(m.auxSlots))
	for k, v := range m.auxSlots {
		out[k] = v
	}
	return out
}

// Config 返回当前模型配置。
func (m *Manager) Config() *config.ModelConfig {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cfg
}

// Provider 返回提供方配置。
// ContextLengthForTask 返回某任务档位候选模型里最大的上下文窗口（token）。
//
// 0 表示未配置——调用方应回退到按消息条数触发压缩。
func (m *Manager) ContextLengthForTask(taskName string) int {
	if m == nil {
		return 0
	}
	m.mu.RLock()
	cfg := m.cfg
	m.mu.RUnlock()
	if cfg == nil {
		return 0
	}
	return cfg.ContextLengthForTask(taskName)
}

// MaxOutputTokensForTask 返回某任务档位的输出预留（token，保守取最小）。
func (m *Manager) MaxOutputTokensForTask(taskName string) int {
	if m == nil {
		return 0
	}
	m.mu.RLock()
	cfg := m.cfg
	m.mu.RUnlock()
	if cfg == nil {
		return 0
	}
	return cfg.MaxOutputTokensForTask(taskName)
}

// Provider 返回指定名称的 API 提供方配置。
func (m *Manager) Provider(name string) (*config.APIProvider, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.cfg == nil {
		return nil, false
	}
	return m.cfg.Provider(name)
}

// Orders 返回某任务按选择策略排序后的模型候选。
func (m *Manager) Orders(taskName string) []config.ModelInfo {
	m.mu.RLock()
	cfg := m.cfg
	m.mu.RUnlock()
	if cfg == nil {
		return nil
	}
	models := cfg.Resolve(taskName)
	if len(models) == 0 {
		return nil
	}
	task, _ := cfg.Task(taskName)
	switch task.SelectionStrategy {
	case "random":
		rand.Shuffle(len(models), func(i, j int) { models[i], models[j] = models[j], models[i] })
	case "sequential":
		// 保持配置文件顺序
	default: // balance：轮询
		m.mu.Lock()
		counter, ok := m.rr[taskName]
		if !ok {
			var v uint64
			counter = &v
			m.rr[taskName] = counter
		}
		m.mu.Unlock()
		start := int(atomic.AddUint64(counter, 1)) % len(models)
		rotated := append(append([]config.ModelInfo{}, models[start:]...), models[:start]...)
		models = rotated
	}
	return models
}

// Complete 使用指定任务模型完成一次调用，自动重试与模型切换。
func (m *Manager) Complete(taskName string, req *ChatRequest) (*ChatResponse, config.ModelInfo, error) {
	if ov, ok := ModelOverrideFrom(req.ReqCtx); ok {
		return m.completeOverride(req.ReqCtx, taskName, ov, req)
	}
	candidates := m.Orders(taskName)
	if len(candidates) == 0 {
		return nil, config.ModelInfo{}, fmt.Errorf("任务 %s 没有可用模型，请检查 model_config.toml", taskName)
	}
	var lastErr error
	for _, model := range candidates {
		resp, err := m.callModel(model, req, taskName)
		if err == nil {
			return resp, model, nil
		}
		lastErr = err
		var llmErr *Error
		if errors.As(err, &llmErr) && !llmErr.Retryable() {
			// 参数/鉴权类错误换模型也无意义，但不同提供方可能配置不同，继续尝试。
			continue
		}
	}
	return nil, config.ModelInfo{}, lastErr
}

func (m *Manager) callModel(model config.ModelInfo, req *ChatRequest, taskName string) (*ChatResponse, error) {
	m.mu.RLock()
	cfg := m.cfg
	client := m.clients[model.APIProvider]
	provider, ok := cfg.Provider(model.APIProvider)
	m.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("模型 %s 引用的提供方 %s 不存在", model.Name, model.APIProvider)
	}
	if client == nil {
		client = newClient(*provider)
	}

	task, _ := cfg.Task(taskName)
	attempts := provider.MaxRetry
	if attempts < 1 {
		attempts = 1
	}

	// 把真实模型标识写进请求，客户端不再猜。
	prepared := *req
	if prepared.Model == "" {
		prepared.Model = model.ModelIdentifier
	}
	if prepared.MaxTokens == nil {
		mt := model.MaxTokens
		if mt == nil && task.MaxTokens > 0 {
			v := task.MaxTokens
			mt = &v
		}
		prepared.MaxTokens = mt
	}
	if prepared.Temperature == nil {
		if model.Temperature != nil && model.SendTemperature {
			prepared.Temperature = model.Temperature
		} else if task.Temperature > 0 {
			v := task.Temperature
			prepared.Temperature = &v
		}
	}

	// 用真实模型标识替换占位模型名。
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		start := time.Now()
		resp, err := client.Chat(&prepared)
		if err == nil {
			if resp.Model == "" {
				resp.Model = model.Name
			}
			resp.Provider = provider.Name
			m.log.Debugf("模型调用成功: task=%s model=%s 耗时=%s", taskName, model.Name, time.Since(start))
			return resp, nil
		}
		lastErr = err
		var llmErr *Error
		if errors.As(err, &llmErr) && !llmErr.Retryable() {
			return nil, err
		}
		if attempt < attempts-1 {
			interval := time.Duration(provider.RetryInterval) * time.Second
			if interval <= 0 {
				interval = time.Second
			}
			m.log.Warnf("模型调用失败，%s 后重试 (%d/%d): %v", interval, attempt+1, attempts, err)
			time.Sleep(interval)
		}
	}
	return nil, lastErr
}

// Embed 使用 embedding 任务模型生成嵌入。
func (m *Manager) Embed(texts []string) ([][]float32, error) {
	candidates := m.Orders("embedding")
	if len(candidates) == 0 {
		return nil, errors.New("没有配置 embedding 模型")
	}
	model := candidates[0]
	m.mu.RLock()
	client := m.clients[model.APIProvider]
	m.mu.RUnlock()
	if client == nil {
		return nil, fmt.Errorf("提供方 %s 的客户端不可用", model.APIProvider)
	}
	return client.Embed(texts)
}

// ModelIdentifier 返回模型在提供方侧的标识。
func (m *Manager) ModelIdentifier(name string) string {
	cfg := m.Config()
	if cfg == nil {
		return name
	}
	if model, ok := cfg.Model(name); ok && model.ModelIdentifier != "" {
		return model.ModelIdentifier
	}
	return name
}

// Usage 记录一次调用用量到数据库（由 services 层注入）。
type UsageRecorder func(taskName string, model config.ModelInfo, resp *ChatResponse, sessionID string)

var usageRecorder UsageRecorder
var usageMu sync.RWMutex

// SetUsageRecorder 注册用量记录器，避免 llm 包直接依赖数据库层。
func SetUsageRecorder(fn UsageRecorder) {
	usageMu.Lock()
	defer usageMu.Unlock()
	usageRecorder = fn
}

// RecordUsage 调用已注册的用量记录器。
func RecordUsage(taskName string, model config.ModelInfo, resp *ChatResponse, sessionID string) {
	usageMu.RLock()
	fn := usageRecorder
	usageMu.RUnlock()
	if fn != nil {
		fn(taskName, model, resp, sessionID)
	}
}

// SplitModel 拆分 "provider/model" 形式，供 WebUI 与配置校验使用。
func SplitModel(s string) (provider, model string) {
	if idx := strings.Index(s, "/"); idx > 0 {
		return s[:idx], s[idx+1:]
	}
	return "", s
}
