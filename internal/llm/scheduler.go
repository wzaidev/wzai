package llm

// 本文件实现异构模型智能调度器（对应并增强 Python 版 TaskConfig 的
// selection_strategy）。
//
// 设计目标：用户的模型"能力参差不齐、响应速度不同"，调度器要能：
//  1. 按能力分级路由——重任务（planner/replyer）优先打给强模型，
//     轻任务（utils/emoji/learner）优先打给快模型；
//  2. 实时健康度感知——连续失败熔断、超时降权，恢复后自动回归；
//  3. 延迟感知——记录滑动窗口 P50 延迟，慢模型自动降级；
//  4. 成本感知——可选按价格排序；
//  5. 并发去载——同一模型并发过高时把溢出请求导给备选。
//
// 配置入口是 TaskConfig.SelectionStrategy 的新取值：
//
//	"auto"（默认）      —— 综合健康度 + 延迟 + 能力分级自动排序
//	"balance"           —— 轮询（保持 Python 语义）
//	"random"            —— 随机
//	"sequential"        —— 按配置顺序（首选项优先，失败才降级）
//	"cheapest"          —— 按 price_out 升序
//	"fastest"           —— 按观测延迟升序
//	"capability"        —— 按 CapabilityTier 降序（最强优先）

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"math/rand"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/maibot/maibot/internal/config"
)

// CapabilityTier 是模型能力分级（配置里可写 capability: "high"/"mid"/"low"）。
type CapabilityTier int

// 能力分级常量；数值越大越强。
const (
	TierUnknown CapabilityTier = 0
	TierLow     CapabilityTier = 1
	TierMid     CapabilityTier = 2
	TierHigh    CapabilityTier = 3
)

// ParseCapabilityTier 解析配置里的能力描述。
// 支持high/mid/low、数字、以及常见模型名启发（含 "pro"/"flash"/"mini"/"nano"）。
func ParseCapabilityTier(model config.ModelInfo) CapabilityTier {
	raw := strings.ToLower(extraString(model, "capability"))
	switch raw {
	case "high", "strong", "large":
		return TierHigh
	case "mid", "medium", "middle":
		return TierMid
	case "low", "weak", "small":
		return TierLow
	}
	if raw != "" {
		if n := atoiSafe(raw); n >= 1 && n <= 3 {
			return CapabilityTier(n)
		}
	}
	// 从模型名启发：flash/mini/nano/tiny 通常是小快模型，pro/max/opus 通常是强模型。
	name := strings.ToLower(model.Name + " " + model.ModelIdentifier)
	switch {
	case containsAny(name, "pro", "max", "opus", "plus", "think"):
		return TierHigh
	case containsAny(name, "flash", "mini", "nano", "tiny", "lite", "instant"):
		return TierLow
	case containsAny(name, "chat", "base", "standard"):
		return TierMid
	default:
		return TierUnknown
	}
}

// extraString 读取模型 extra_params 里的字符串字段。
func extraString(m config.ModelInfo, key string) string {
	if m.ExtraParams == nil {
		return ""
	}
	v, _ := m.ExtraParams[key].(string)
	return v
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func atoiSafe(s string) int {
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0
		}
		n = n*10 + int(r-'0')
	}
	return n
}

// modelHealth 是单个模型（按 name 索引）的运行时健康档案。
type modelHealth struct {
	mu            sync.Mutex
	consecFails   int     // 连续失败次数（熔断依据）
	lastFailAt    float64 // 最近失败时间戳
	emaLatencyMS  float64 // 延迟指数滑动平均
	samples       int     // 延迟样本数
	inflight      int     // 当前并发请求数
	totalOK       int64
	totalFail     int64
	openUntil     float64   // 熔断/冷却截止时间（unix 秒）；0 = 未熔断
	lastSelected  float64   // 最近一次被选中的时间（fairness 用）
	probing       bool      // half-open 探测中（冷却到期后只放行一个请求）
	cooldownKind  ErrorKind // 当前冷却对应的错误类型
	lastErrorKind ErrorKind // 最近一次失败类型
}

// 调度器参数（经验值，可用环境变量覆盖的常量先固定）。
const (
	// breakerThreshold 连续失败 N 次后熔断。
	breakerThreshold = 3
	// breakerCooldown 熔断冷却秒数；期间该模型只在无健康备选时兜底。
	breakerCooldown = 60 * time.Second
	// latencyAlpha 延迟 EMA 平滑系数。
	latencyAlpha = 0.3
	// latencyPenaltyMS 每被熔断/降权一次加的虚拟延迟。
	latencyPenaltyMS = 1500
	// inflightLimit 单模型软并发上限；超过后排序时加罚。
	inflightLimit = 4
)

// Healthy 返回模型当前是否可用（未熔断/冷却已到）。
func (h *modelHealth) Healthy() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.openUntil == 0 || nowSeconds() >= h.openUntil
}

// RecordSuccess 记录一次成功调用。
func (h *modelHealth) RecordSuccess(latency time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.consecFails = 0
	h.openUntil = 0
	h.probing = false
	h.cooldownKind = ""
	h.lastErrorKind = ""
	h.totalOK++
	ms := float64(latency.Milliseconds())
	if h.samples == 0 {
		h.emaLatencyMS = ms
	} else {
		h.emaLatencyMS = latencyAlpha*ms + (1-latencyAlpha)*h.emaLatencyMS
	}
	h.samples++
}

// RecordFailure 记录一次失败；连续失败达到阈值时打开熔断。
func (h *modelHealth) RecordFailure() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.consecFails++
	h.totalFail++
	h.lastFailAt = nowSeconds()
	h.probing = false
	if h.consecFails >= breakerThreshold {
		h.openUntil = nowSeconds() + breakerCooldown.Seconds()
		h.cooldownKind = ErrServer
		h.consecFails = 0
	}
}

func cooldownForKind(kind ErrorKind, retryAfter time.Duration) time.Duration {
	switch kind {
	case ErrRateLimit, ErrOverloaded:
		if retryAfter > 0 {
			if retryAfter > 5*time.Minute {
				return 5 * time.Minute
			}
			return retryAfter
		}
		return 30 * time.Second
	case ErrAuth:
		return 5 * time.Minute
	case ErrTimeout:
		return 20 * time.Second
	case ErrServer:
		return 15 * time.Second
	case ErrNetwork:
		return 10 * time.Second
	case ErrBadRequest:
		return 15 * time.Second
	default:
		return 15 * time.Second
	}
}

// observeError 按错误类型记录失败并设置对应冷却时长。
func (h *modelHealth) observeError(err error) {
	if err == nil {
		h.RecordFailure()
		return
	}
	kind := ErrUnknown
	var retryAfter time.Duration
	var llmErr *Error
	if errors.As(err, &llmErr) {
		kind = llmErr.Kind
		retryAfter = llmErr.RetryAfter
	} else if errors.Is(err, context.DeadlineExceeded) {
		kind = ErrTimeout
	}
	if kind == ErrCanceled || errors.Is(err, context.Canceled) {
		// 用户取消/上下文取消不是模型故障，不惩罚健康度。
		h.mu.Lock()
		h.probing = false
		h.mu.Unlock()
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	now := nowSeconds()
	h.probing = false
	h.consecFails++
	h.totalFail++
	h.lastFailAt = now
	if h.lastErrorKind != kind {
		h.consecFails = 1
	}
	h.lastErrorKind = kind
	h.cooldownKind = kind
	h.openUntil = now + cooldownForKind(kind, retryAfter).Seconds()
}

// tryStart 尝试占用一次调用机会（处理熔断与 half-open 探测）。
func (h *modelHealth) tryStart() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := nowSeconds()
	if h.openUntil != 0 {
		if now < h.openUntil {
			return false
		}
		// 冷却到期：half-open，只允许一个探测请求。
		if h.probing {
			return false
		}
		h.probing = true
	}
	h.inflight++
	return true
}

func (h *modelHealth) endAttempt() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.inflight > 0 {
		h.inflight--
	}
}

// Score 计算选择得分：越小越优先。
func (h *modelHealth) Score(base float64) float64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	score := base
	if h.samples > 0 {
		score += h.emaLatencyMS
	}
	if h.inflight >= inflightLimit {
		score += latencyPenaltyMS * float64(h.inflight-inflightLimit+1)
	}
	return score
}

// Tracker 管理全部模型的健康档案。
type Tracker struct {
	mu      sync.Mutex
	entries map[string]*modelHealth
	owners  map[string]string
}

// NewTracker 创建健康追踪器。
func NewTracker() *Tracker {
	return &Tracker{entries: map[string]*modelHealth{}, owners: map[string]string{}}
}

func (t *Tracker) get(name string) *modelHealth {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.entries == nil {
		t.entries = map[string]*modelHealth{}
	}
	if t.owners == nil {
		t.owners = map[string]string{}
	}
	h, ok := t.entries[name]
	if !ok {
		h = &modelHealth{}
		t.entries[name] = h
	}
	return h
}

func modelLookupKey(m config.ModelInfo) string {
	if m.APIProvider == "" {
		return m.Name
	}
	return m.APIProvider + "/" + m.Name
}

// getForModel 按模型（provider/name）取健康档案；兼容按 name 直接注入的旧行为，
// 并避免不同提供方同名模型共享同一健康状态（name key 冲突）。
func (t *Tracker) getForModel(m config.ModelInfo) *modelHealth {
	name := m.Name
	ownerKey := modelLookupKey(m)
	t.mu.Lock()
	if t.entries == nil {
		t.entries = map[string]*modelHealth{}
	}
	if t.owners == nil {
		t.owners = map[string]string{}
	}
	h, ok := t.entries[name]
	if !ok {
		h = &modelHealth{}
		t.entries[name] = h
		t.owners[name] = ownerKey
		t.mu.Unlock()
		return h
	}
	existingOwner := t.owners[name]
	if existingOwner == "" || existingOwner == ownerKey {
		if existingOwner == "" && m.APIProvider != "" {
			t.owners[name] = ownerKey
		}
		t.mu.Unlock()
		return h
	}
	// 同名但不同 provider：使用独立的 canonical key，避免相互熔断。
	ck := ownerKey
	if h2, ok := t.entries[ck]; ok {
		t.mu.Unlock()
		return h2
	}
	h2 := &modelHealth{}
	t.entries[ck] = h2
	t.owners[ck] = ownerKey
	t.mu.Unlock()
	return h2
}

// ObserveStart 标记一次调用开始（并发计数）。
func (t *Tracker) ObserveStart(modelName string) func(ok bool, latency time.Duration) {
	return t.ObserveStartDetailed(modelName)
}

// ObserveStartDetailed 标记调用开始，返回的 finish 回调只负责减少并发计数并记录结果。
func (t *Tracker) ObserveStartDetailed(modelName string) func(ok bool, latency time.Duration) {
	h := t.get(modelName)
	h.mu.Lock()
	h.inflight++
	h.mu.Unlock()
	return func(ok bool, latency time.Duration) {
		h.mu.Lock()
		if h.inflight > 0 {
			h.inflight--
		}
		h.mu.Unlock()
		if ok {
			h.RecordSuccess(latency)
		} else {
			h.RecordFailure()
		}
	}
}

func (t *Tracker) startAttempt(model config.ModelInfo) (func(), bool) {
	h := t.getForModel(model)
	if !h.tryStart() {
		return nil, false
	}
	return h.endAttempt, true
}

// ObserveSuccess 记录一次成功（重置冷却/失败计数并恢复 half-open）。
func (t *Tracker) ObserveSuccess(modelName string, latency time.Duration) {
	t.get(modelName).RecordSuccess(latency)
}

// ObserveError 按错误类型记录失败冷却（rate limit 用 RetryAfter/默认、
// auth 较长、server/network 较短），并结束 half-open 探测。
func (t *Tracker) ObserveError(modelName string, err error) {
	t.get(modelName).observeError(err)
}

func (t *Tracker) observeSuccessForModel(m config.ModelInfo, latency time.Duration) {
	t.getForModel(m).RecordSuccess(latency)
}

func (t *Tracker) observeErrorForModel(m config.ModelInfo, err error) {
	t.getForModel(m).observeError(err)
}

// Snapshot 返回健康快照（WebUI 展示用；保留旧字段并追加冷却/探测信息）。
func (t *Tracker) Snapshot() map[string]map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := map[string]map[string]any{}
	now := nowSeconds()
	for name, h := range t.entries {
		h.mu.Lock()
		out[name] = map[string]any{
			"healthy":         h.openUntil == 0 || now >= h.openUntil,
			"consec_fails":    h.consecFails,
			"ema_latency_ms":  int64(h.emaLatencyMS),
			"samples":         h.samples,
			"inflight":        h.inflight,
			"total_ok":        h.totalOK,
			"total_fail":      h.totalFail,
			"open_until":      h.openUntil,
			"cooldown_kind":   string(h.cooldownKind),
			"last_error_kind": string(h.lastErrorKind),
			"probing":         h.probing,
		}
		h.mu.Unlock()
	}
	return out
}

// DefaultTracker 是全局健康追踪器。
var DefaultTracker = NewTracker()

// OrderAuto 是 "auto" 策略：健康度 → 能力 → 延迟 → 成本 综合排序。
//
// 排序键（越小越优先）：
//  1. 熔断中的模型排最后（仍可作为兜底）；
//  2. 能力分级：任务权重 × tier 决定基础分——重任务偏好 TierHigh，
//     轻任务偏好 TierLow（快）；
//  3. 观测延迟 EMA；
//  4. 同分时用配置顺序稳定排序。
func OrderAuto(models []config.ModelInfo, taskName string, tracker *Tracker) []config.ModelInfo {
	if len(models) <= 1 {
		return models
	}
	if tracker == nil {
		tracker = DefaultTracker
	}
	heavy := isHeavyTask(taskName)

	type scored struct {
		idx   int
		model config.ModelInfo
		score float64
	}
	out := make([]scored, 0, len(models))
	for i, m := range models {
		health := tracker.getForModel(m)
		base := 0.0
		if !health.Healthy() {
			base += 1e9 // 熔断模型沉底，但保留兜底可能
		}
		tier := ParseCapabilityTier(m)
		// 重任务：tier 越高越好（分越低）；轻任务：tier 越低越好。
		switch {
		case heavy:
			if tier == TierUnknown {
				tier = TierMid
			}
			base += float64(TierHigh-tier) * 3000
		default:
			if tier == TierUnknown {
				tier = TierMid
			}
			base += float64(tier-TierLow) * 3000
		}
		// 成本作次级信号（每百万 token 价格，缩小到毫秒量级参与比较）。
		base += m.PriceOut * 30
		score := health.Score(base)
		out = append(out, scored{idx: i, model: m, score: score})
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].score < out[b].score })
	result := make([]config.ModelInfo, 0, len(models))
	for _, s := range out {
		result = append(result, s.model)
	}
	return result
}

// isHeavyTask 判断任务是否需要强模型。
func isHeavyTask(taskName string) bool {
	switch taskName {
	case "planner", "replyer", "memory":
		return true
	default:
		return false
	}
}

// OrderFastest 按 EMA 延迟升序（"fastest" 策略）。
func OrderFastest(models []config.ModelInfo, tracker *Tracker) []config.ModelInfo {
	if tracker == nil {
		tracker = DefaultTracker
	}
	type pair struct {
		idx   int
		score float64
	}
	pairs := make([]pair, 0, len(models))
	for i, m := range models {
		h := tracker.getForModel(m)
		score := h.Score(0)
		if !h.Healthy() {
			score += 1e9
		}
		pairs = append(pairs, pair{idx: i, score: score})
	}
	sort.SliceStable(pairs, func(a, b int) bool { return pairs[a].score < pairs[b].score })
	out := make([]config.ModelInfo, 0, len(models))
	for _, p := range pairs {
		out = append(out, models[p.idx])
	}
	return out
}

// OrderCheapest 按输出价格升序（"cheapest" 策略）。
func OrderCheapest(models []config.ModelInfo) []config.ModelInfo {
	sorted := append([]config.ModelInfo(nil), models...)
	sort.SliceStable(sorted, func(a, b int) bool { return sorted[a].PriceOut < sorted[b].PriceOut })
	return sorted
}

// OrderCapability 按能力分级降序（"capability" 策略）。
func OrderCapability(models []config.ModelInfo) []config.ModelInfo {
	sorted := append([]config.ModelInfo(nil), models...)
	sort.SliceStable(sorted, func(a, b int) bool {
		return ParseCapabilityTier(sorted[a]) > ParseCapabilityTier(sorted[b])
	})
	return sorted
}

var errAllModelsCooling = &Error{Kind: ErrRateLimit, Message: "所有候选模型均在冷却或熔断中"}

// CompleteWithQuality 是 Complete 的增强版：
// 按策略排序、跳过熔断/冷却中模型（冷却到期后 half-open 探测一次）、
// 调用后按错误类型记录健康度、支持硬超时与流式首 token 超时切换候选。
func (m *Manager) CompleteWithQuality(ctx context.Context, taskName string, req *ChatRequest) (*ChatResponse, config.ModelInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil {
		req = &ChatRequest{}
	}
	if ov, ok := ModelOverrideFrom(ctx); ok {
		return m.completeOverride(ctx, taskName, ov, req)
	}
	if ov, ok := ModelOverrideFrom(req.ReqCtx); ok {
		return m.completeOverride(ctx, taskName, ov, req)
	}
	cfg := m.Config()
	if cfg == nil {
		return nil, config.ModelInfo{}, errNoModels
	}
	task, _ := cfg.Task(taskName)

	var candidates []config.ModelInfo
	switch task.SelectionStrategy {
	case "auto", "":
		if m.isAuxiliaryTask(taskName) {
			// 辅助任务：侮低优先（猩钱），面而重任务的“强模型优先”。
			candidates = OrderAuxiliary(m.Orders(taskName), DefaultTracker)
		} else {
			candidates = OrderAuto(m.Orders(taskName), taskName, DefaultTracker)
		}
	case "fastest":
		candidates = OrderFastest(m.Orders(taskName), DefaultTracker)
	case "cheapest":
		candidates = OrderCheapest(m.Orders(taskName))
	case "capability":
		candidates = OrderCapability(m.Orders(taskName))
	default:
		candidates = m.Orders(taskName)
	}
	if len(candidates) == 0 {
		return nil, config.ModelInfo{}, errNoModels
	}

	// 成本守卫：过滤掉单次成本超限 / 预算已耗尽的候选模型。
	guard := m.CostGuard()
	if guard != nil {
		baseline := m.baselineModel(taskName)
		filtered, skipped := guard.FilterCandidates(taskName, candidates, baseline, req)
		for _, reason := range skipped {
			m.log.Debugf("成本守卫跳践候选（%s）: %s", taskName, reason)
		}
		if len(filtered) == 0 {
			// 全部被守卫拦下：预算爆钓 → 熔断；否则返回原错误。
			if guard.Exceeded(taskName) {
				return nil, config.ModelInfo{}, ErrBudgetExceeded
			}
			return nil, config.ModelInfo{}, errNoModels
		}
		candidates = filtered
	}

	var lastErr error
	skippedCount := 0
	for _, model := range candidates {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, config.ModelInfo{}, ctxErr
		}
		finish, allowed := DefaultTracker.startAttempt(model)
		if !allowed {
			skippedCount++
			m.log.Debugf("模型 %s 熔断/冷却中，跳过", model.Name)
			continue
		}

		// hard_timeout 硬超时：单模型超过配置秒数仍未返回即放弃，
		// 切换下一个候选（防止慢模型拖死整条链路）。
		callCtx := ctx
		cancelHard := func() {}
		if task.HardTimeout > 0 {
			callCtx, cancelHard = context.WithTimeout(ctx,
				time.Duration(task.HardTimeout*float64(time.Second)))
		}

		preparedReq := *req
		preparedReq.ReqCtx = callCtx
		var firstTimedOut atomic.Bool
		var firstTimer *time.Timer
		var firstCancel context.CancelFunc
		if task.FirstTokenTimeout > 0 && m.willUseOpenAIStream(model, req) {
			ftCtx, fc := context.WithCancel(callCtx)
			firstCancel = fc
			timer := time.AfterFunc(time.Duration(task.FirstTokenTimeout*float64(time.Second)), func() {
				firstTimedOut.Store(true)
				fc()
			})
			firstTimer = timer
			prevOnDelta := preparedReq.OnDelta
			preparedReq.OnDelta = func(contentDelta, reasoningDelta string) {
				timer.Stop()
				if prevOnDelta != nil {
					prevOnDelta(contentDelta, reasoningDelta)
				}
			}
			prevFirstDelta := preparedReq.onFirstDelta
			preparedReq.onFirstDelta = func() {
				timer.Stop()
				if prevFirstDelta != nil {
					prevFirstDelta()
				}
			}
			callCtx = ftCtx
			preparedReq.ReqCtx = ftCtx
		}

		resp, err := m.callModelWithContext(callCtx, model, &preparedReq, taskName)
		if firstTimer != nil {
			firstTimer.Stop()
		}
		if firstCancel != nil {
			firstCancel()
		}
		cancelHard()
		finish()
		firstTimeout := firstTimedOut.Load()
		if firstTimeout && err != nil {
			err = &Error{
				Kind:     ErrTimeout,
				Provider: model.APIProvider,
				Model:    model.Name,
				Message:  "流式首 token 超时",
			}
		}
		if err == nil {
			DefaultTracker.observeSuccessForModel(model, measure(err, resp))
			if resp.Model == "" {
				resp.Model = model.Name
			}
			// 记账：把这次花费记进成本守卫，供预算闭關使用。
			if guard != nil {
				est := EstimateCost(model, &resp.Usage)
				guard.Record(taskName, est.USD)
			}
			return resp, model, nil
		}
		DefaultTracker.observeErrorForModel(model, err)
		if firstTimeout {
			m.log.Warnf("模型 %s 首 token 超时 %.2fs，切换下一个候选", model.Name, task.FirstTokenTimeout)
			lastErr = err
			continue
		}
		if errors.Is(err, context.DeadlineExceeded) && !errors.Is(ctx.Err(), context.Canceled) {
			m.log.Warnf("模型 %s 超过硬超时 %.0fs，切换下一个候选", model.Name, task.HardTimeout)
			lastErr = err
			continue
		}
		lastErr = err
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, config.ModelInfo{}, ctxErr
		}
	}
	if lastErr != nil {
		return nil, config.ModelInfo{}, lastErr
	}
	if skippedCount > 0 {
		return nil, config.ModelInfo{}, errAllModelsCooling
	}
	return nil, config.ModelInfo{}, errNoModels
}

var errNoModels = &Error{Kind: ErrUnknown, Message: "没有可用模型"}

func measure(err error, resp *ChatResponse) time.Duration {
	if err != nil {
		return 0
	}
	return resp.Latency
}

// callModelWithContext 是 callModel 的上下文透传版本。
// 超时控制最终落在 HTTP 请求上（Client.Chat 需用 reqCtx 构造请求）。
func (m *Manager) callModelWithContext(ctx context.Context, model config.ModelInfo, req *ChatRequest, taskName string) (*ChatResponse, error) {
	prepared := *req
	prepared.ReqCtx = ctx
	return m.callModel(model, &prepared, taskName)
}

// AutoRouteJSON 返回调度建议的 JSON（WebUI 用）。
func (t *Tracker) AutoRouteJSON(models []config.ModelInfo, taskName string) []byte {
	ordered := OrderAuto(models, taskName, t)
	out := make([]map[string]any, 0, len(ordered))
	for _, m := range ordered {
		health := t.getForModel(m)
		out = append(out, map[string]any{
			"name":       m.Name,
			"identifier": m.ModelIdentifier,
			"provider":   m.APIProvider,
			"tier":       ParseCapabilityTier(m).String(),
			"price_out":  m.PriceOut,
			"healthy":    health.Healthy(),
		})
	}
	b, _ := json.Marshal(out)
	return b
}

// String 返回能力分级的可读名称。
func (c CapabilityTier) String() string {
	switch c {
	case TierHigh:
		return "high"
	case TierMid:
		return "mid"
	case TierLow:
		return "low"
	default:
		return "unknown"
	}
}

// nowSeconds 可测试替换的时钟。
var nowSeconds = func() float64 { return float64(time.Now().UnixNano()) / 1e9 }

// 防止 math/rand 未使用告警（random 策略在 manager.go 已有）。
var _ = math.MaxFloat64
var _ = rand.Int
