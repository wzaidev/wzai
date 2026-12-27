package llm

// 本文件实现模型调用的**成本守卫**（cost guard）。
//
// 背景（用户诉求：尽量节约费用）：
// 仅仅把辅助任务分到便宜的档位还不够——档位里可能有多个模型，
// 其中仍有贵的；而且某个任务（如压缩摘要）调用频繁，累积起来很可观。
// 所以需要两道闸门：
//
//  1. **单次成本上限**（CostGuard.MaxCostRatio）：
//     估算这次调用的成本，超过“主任务模型成本 × 比例”的候选模型直接跳过。
//     实现 Hermes 的 auxiliary.free_only / openrouter_model 那种
//     “后台流量绝不用付费通道”的思路。
//
//  2. **周期预算**（CostGuard.Budget）：
//     每个任务在窗口内累计估算成本，超预算后自动降级到便宜档位，
//     再超就熔断（直接返回错误，不再花钱）。
//     熔断窗口结束后自动恢复（对齐 Hermes 的 rate_limit_backoff）。
//
// 成本估算：model_config.toml 的 PriceIn/PriceOut 是“每百万 token 的美元价”，
// 所以 cost = (tokens_in × PriceIn + tokens_out × PriceOut) / 1_000_000。

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/config"
)

// CostEstimate 是一次调用的成本估算（美元）。
type CostEstimate struct {
	// InputTokens 是输入 token 数。
	InputTokens int
	// OutputTokens 是输出 token 数。
	OutputTokens int
	// USD 是估算成本（美元）。
	USD float64
}

// 估算用的默认 token 数（拿不到真实 usage 时用）。
const (
	// defaultInputTokens 是未知输入长度时的保守估计。
	defaultInputTokens = 2000
	// defaultOutputTokens 是未知输出长度时的保守估计。
	defaultOutputTokens = 500
)

// ErrBudgetExceeded 表示调用预算已耗尽（熔断）。
var ErrBudgetExceeded = errors.New("模型调用预算已耗尽（成本守卫熔断）")

// EstimateCost 估算一次调用的成本。
//
// usage 为 nil 时用默认 token 数估算（保守）。
//
// usage 非 nil 时按**真实值**算：哪怕某一项是 0 也照实用。
// 只有在完全拿不到用量（输入与输出都是 0，说明 provider 没报用量）时
// 才退回保守默认值 —— 否则「这次真的没有输出 token」会被误算成
// defaultOutputTokens 个输出 token，把预算白花掉。
//
// 计费口径：llm.Usage.PromptTokens **包含**缓存命中的部分
// （各 provider 适配层统一按 CacheMissTokens = PromptTokens - CacheHitTokens
// 计算未命中量），所以命中缓存的输入 token 必须从 PromptTokens 里扣出来，
// 按缓存价单独计价，否则缓存 token 会被按原价重复计一次费，
// 成本守卫的周期预算也会被高估。
func EstimateCost(model config.ModelInfo, usage *Usage) CostEstimate {
	in, out := defaultInputTokens, defaultOutputTokens
	cacheIn := 0
	if usage != nil {
		if usage.PromptTokens > 0 || usage.CompletionTokens > 0 {
			in = usage.PromptTokens
			out = usage.CompletionTokens
		}
		cacheIn = usage.CacheHitTokens
		if cacheIn < 0 {
			cacheIn = 0
		}
		if cacheIn > in {
			cacheIn = in
		}
	}
	missIn := in - cacheIn
	// PriceIn/PriceOut/CachePriceIn 是每百万 token 的美元价。
	// 没配缓存价时按原价算（等价于不打折）。
	cachePrice := model.CachePriceIn
	if cachePrice <= 0 {
		cachePrice = model.PriceIn
	}
	usd := (float64(missIn)*model.PriceIn + float64(cacheIn)*cachePrice +
		float64(out)*model.PriceOut) / 1_000_000
	return CostEstimate{InputTokens: in, OutputTokens: out, USD: usd}
}

// EstimateRequestCost 按请求内容估算成本（调用前用）。
//
// 没有真实 usage 时，按消息文本长度估算 token 数。
func EstimateRequestCost(model config.ModelInfo, req *ChatRequest) CostEstimate {
	in := 0
	for _, msg := range req.Messages {
		for _, part := range msg.Parts {
			in += len([]rune(part.Text)) / CharsPerTokenEstimate
			// 图片按固定成本粗估（不做真实多模态计价）。
			if part.Kind == PartImage {
				in += 1000
			}
		}
	}
	if in == 0 {
		in = defaultInputTokens
	}
	out := defaultOutputTokens
	if req.MaxTokens != nil && *req.MaxTokens > 0 {
		out = *req.MaxTokens
	}
	usd := (float64(in)*model.PriceIn + float64(out)*model.PriceOut) / 1_000_000
	return CostEstimate{InputTokens: in, OutputTokens: out, USD: usd}
}

// CharsPerTokenEstimate 是估算字符/token 的比例。
const CharsPerTokenEstimate = 4

// CostGuardConfig 是成本守卫的配置。
type CostGuardConfig struct {
	// MaxCostRatio 是单次调用成本相对主任务模型成本的上限比例。
	//
	// 0 表示不限制。0.5 表示辅助任务的单次成本不能超过主模型的一半。
	MaxCostRatio float64
	// BudgetUSD 是每个任务在窗口内的累计成本上限（美元）。0 表示不限制。
	BudgetUSD float64
	// Window 是预算窗口（默认 1 小时）。
	Window time.Duration
	// CheapOnly 是“只允许免费/最便宜模型”模式（对齐 Hermes 的 auxiliary.free_only）。
	// 开启后单价高于基准的模型一律跳过。
	CheapOnly bool
}

// DefaultCostGuardConfig 返回默认配置。
func DefaultCostGuardConfig() CostGuardConfig {
	return CostGuardConfig{
		MaxCostRatio: 0.5,
		Window:       time.Hour,
	}
}

// taskSpend 记录一个任务在窗口内的累计花费。
type taskSpend struct {
	USD         float64
	Calls       int
	WindowStart time.Time
}

// CostGuard 实现成本闸门。
type CostGuard struct {
	mu    sync.Mutex
	cfg   CostGuardConfig
	spend map[string]*taskSpend
	// mainTaskName 是主任务（用于计算单次成本上限的基准）。
	mainTaskName string
}

// NewCostGuard 创建成本守卫。
func NewCostGuard(cfg CostGuardConfig) *CostGuard {
	if cfg.Window <= 0 {
		cfg.Window = time.Hour
	}
	return &CostGuard{cfg: cfg, spend: make(map[string]*taskSpend)}
}

// SetConfig 更新配置。
func (g *CostGuard) SetConfig(cfg CostGuardConfig) {
	if cfg.Window <= 0 {
		cfg.Window = time.Hour
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cfg = cfg
}

// Config 返回当前配置。
func (g *CostGuard) Config() CostGuardConfig {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.cfg
}

// SetMainTask 设置主任务名（成本上限的基准）。
func (g *CostGuard) SetMainTask(name string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.mainTaskName = name
}

// Spend 返回某任务在窗口内已花费的美元数。
func (g *CostGuard) Spend(task string) float64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.spendLocked(task).USD
}

// Remaining 返回某任务在窗口内还可花费的美元数。
//
// 预算未设置时返回 +Inf（不限制）。
func (g *CostGuard) Remaining(task string) float64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	cfg := g.cfg
	if cfg.BudgetUSD <= 0 {
		return infCost()
	}
	return cfg.BudgetUSD - g.spendLocked(task).USD
}

// Exceeded 判断某任务是否已超预算。
func (g *CostGuard) Exceeded(task string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	cfg := g.cfg
	if cfg.BudgetUSD <= 0 {
		return false
	}
	return g.spendLocked(task).USD >= cfg.BudgetUSD
}

// Record 记录一次调用的花费。
func (g *CostGuard) Record(task string, usd float64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.spendLocked(task)
	s.USD += usd
	s.Calls++
}

// spendLocked 返回任务的开销记录（自动滚动窗口）。调用方需持锁。
func (g *CostGuard) spendLocked(task string) *taskSpend {
	s, ok := g.spend[task]
	now := time.Now()
	if !ok {
		s = &taskSpend{WindowStart: now}
		g.spend[task] = s
		return s
	}
	// 窗口过期 → 重置（预算恢复）。
	if now.Sub(s.WindowStart) >= g.cfg.Window {
		s.USD = 0
		s.Calls = 0
		s.WindowStart = now
	}
	return s
}

// AllowCandidate 判断某个候选模型是否允许用于这次调用。
//
// 参数：
//   - task 是任务名；
//   - candidate 是候选模型；
//   - baseline 是成本基准模型（主任务用的模型）；nil 表示不比较；
//   - req 是请求（用于估算成本）。
//
// 规则：
//  1. 预算已耗尽 → 不允许（熔断）。
//  2. 单次成本超过 baseline × MaxCostRatio → 不允许。
//  3. CheapOnly 模式下，候选模型单价高于基准模型 → 不允许。
func (g *CostGuard) AllowCandidate(task string, candidate config.ModelInfo, baseline *config.ModelInfo, req *ChatRequest) (bool, string) {
	g.mu.Lock()
	cfg := g.cfg
	exceeded := cfg.BudgetUSD > 0 && g.spendLocked(task).USD >= cfg.BudgetUSD
	g.mu.Unlock()

	if exceeded {
		return false, fmt.Sprintf("任务 %s 的预算已耗尽（%.4f/%.4f 美元）", task,
			g.Spend(task), cfg.BudgetUSD)
	}

	cost := EstimateRequestCost(candidate, req)

	if cfg.CheapOnly && baseline != nil {
		// 免费/便宜模式：候选模型的**单价**不得超过基准。
		if candidate.PriceIn > baseline.PriceIn || candidate.PriceOut > baseline.PriceOut {
			return false, fmt.Sprintf("模型 %s 的单价高于基准（cheap_only 模式）", candidate.Name)
		}
	}

	if cfg.MaxCostRatio > 0 && baseline != nil {
		baselineCost := EstimateRequestCost(*baseline, req)
		if baselineCost.USD > 0 {
			limit := baselineCost.USD * cfg.MaxCostRatio
			if cost.USD > limit {
				return false, fmt.Sprintf("模型 %s 的单次成本 %.6f 美元超过上限 %.6f 美元",
					candidate.Name, cost.USD, limit)
			}
		}
	}
	return true, ""
}

// FilterCandidates 过滤掉不允许使用的候选模型。
//
// 返回 (可用候选, 被跳过的原因列表)。全部被跳过时返回空切片。
func (g *CostGuard) FilterCandidates(task string, candidates []config.ModelInfo, baseline *config.ModelInfo, req *ChatRequest) ([]config.ModelInfo, []string) {
	out := make([]config.ModelInfo, 0, len(candidates))
	skipped := make([]string, 0)
	for _, c := range candidates {
		ok, reason := g.AllowCandidate(task, c, baseline, req)
		if ok {
			out = append(out, c)
			continue
		}
		skipped = append(skipped, reason)
	}
	return out, skipped
}

// OrderAuxiliary 为辅助任务排序候选模型：**便宜优先**。
//
// 与 OrderAuto 的区别：
//   - OrderAuto 对重任务（planner/replyer/memory）偏向强模型；
//   - 辅助任务（压缩摘要、审批分类、标题生成、记忆整理…）应当偏向便宜模型，
//     因为它们的输出要求低但调用频繁。
//
// 排序键：单价（PriceIn+PriceOut）→ 能力档位（低优先）→ 响应速度。
func OrderAuxiliary(models []config.ModelInfo, tracker *Tracker) []config.ModelInfo {
	if len(models) <= 1 {
		return models
	}
	if tracker == nil {
		tracker = DefaultTracker
	}
	type scored struct {
		idx   int
		model config.ModelInfo
		score float64
	}
	out := make([]scored, 0, len(models))
	for i, m := range models {
		health := tracker.get(m.Name)
		base := 0.0
		if !health.Healthy() {
			base += 1e9
		}
		// 单价是辅助任务的第一排序键。
		price := m.PriceIn + m.PriceOut
		base += price * 1000
		// 同价时偏向能力低的（够用就好）：tier 越低分越低，排得越靠前。
		//
		// 注意这里与 OrderAuto 的重任务分支方向相反：OrderAuto 重任务偏好
		// TierHigh，用的是 (TierHigh-tier)；辅助任务要的恰恰是**低能力**，
		// 必须用 (tier-TierLow)，否则辅助任务会优先挑最贵最重的模型，
		// 与“尽量节约费用”的目标完全相反。
		tier := ParseCapabilityTier(m)
		if tier == TierUnknown {
			tier = TierMid
		}
		base += float64(tier-TierLow) * 100
		out = append(out, scored{idx: i, model: m, score: health.Score(base)})
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].score < out[b].score })
	result := make([]config.ModelInfo, 0, len(models))
	for _, s := range out {
		result = append(result, s.model)
	}
	return result
}

// infCost 表示“不限”。
func infCost() float64 {
	return 1 << 62
}

// AuxTaskNames 返回所有辅助任务名（用于遍历应用成本守卫）。
func AuxTaskNames() []config.AuxiliaryTask {
	return []config.AuxiliaryTask{
		config.AuxiliaryCompression,
		config.AuxiliaryMemory,
		config.AuxiliaryApproval,
		config.AuxiliaryReview,
		config.AuxiliarySelfReview,
		config.AuxiliaryTitle,
	}
}

// IsAuxiliaryTask 判断某个档位名是否对应辅助任务（用于选排序策略）。
func IsAuxiliaryTask(taskName string) bool {
	for _, t := range AuxTaskNames() {
		if strings.EqualFold(string(t), taskName) {
			return true
		}
	}
	return false
}
