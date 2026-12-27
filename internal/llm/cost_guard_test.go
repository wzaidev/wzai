package llm

// 成本守卫的单元测试（cost_guard.go）。
//
// 覆盖：
//   - 成本估算；
//   - 单次成本上限（MaxCostRatio）真的会拦下贵模型；
//   - 周期预算耗尽 → 熔断；
//   - 窗口过期 → 预算恢复；
//   - CheapOnly（free_only 语义）拦下更贵的模型；
//   - 辅助任务排序便宜优先。

import (
	"strings"
	"testing"
	"time"

	"github.com/maibot/maibot/internal/config"
)

// cheapModel 造一个便宜模型。
func cheapModel() config.ModelInfo {
	return config.ModelInfo{
		Name: "cheap", ModelIdentifier: "cheap-v1",
		PriceIn: 0.1, PriceOut: 0.2,
	}
}

// richModel 造一个贵模型。
func richModel() config.ModelInfo {
	return config.ModelInfo{
		Name: "rich", ModelIdentifier: "rich-v1",
		PriceIn: 10.0, PriceOut: 20.0,
	}
}

// smallReq 造一个小请求。
func smallReq() *ChatRequest {
	return &ChatRequest{Messages: []ContentMessage{UserText("你好")}}
}

// TestEstimateCost 验证成本估算。
func TestEstimateCost(t *testing.T) {
	model := richModel()
	usage := &Usage{PromptTokens: 1_000_000, CompletionTokens: 1_000_000}
	est := EstimateCost(model, usage)
	// (1M * 10 + 1M * 20) / 1M = 30 美元。
	if est.USD < 29.9 || est.USD > 30.1 {
		t.Fatalf("成本估算错误: %v", est.USD)
	}
	if est.InputTokens != 1_000_000 || est.OutputTokens != 1_000_000 {
		t.Fatalf("token 数不对: %#v", est)
	}
}

// TestEstimateRequestCost 验证按请求估算成本。
func TestEstimateRequestCost(t *testing.T) {
	model := richModel()
	est := EstimateRequestCost(model, smallReq())
	if est.USD <= 0 {
		t.Fatalf("应估算出正成本，实际 %v", est.USD)
	}
	if est.InputTokens <= 0 {
		t.Fatalf("应估算出正 token 数，实际 %d", est.InputTokens)
	}
}

// TestCostGuardRatioBlocksExpensiveModel 验证单次成本上限真的拦下贵模型。
func TestCostGuardRatioBlocksExpensiveModel(t *testing.T) {
	g := NewCostGuard(CostGuardConfig{MaxCostRatio: 0.5, Window: time.Hour})
	baseline := richModel()
	candidate := richModel()

	ok, reason := g.AllowCandidate("memory", candidate, &baseline, smallReq())
	if ok {
		t.Fatal("同价模型在 0.5 上限下应被拦下（成本相同 = 100%）")
	}
	if !strings.Contains(reason, "超过上限") {
		t.Fatalf("原因应说明超上限: %q", reason)
	}

	// 便宜模型应放行。
	ok, _ = g.AllowCandidate("memory", cheapModel(), &baseline, smallReq())
	if !ok {
		t.Fatal("便宜模型应放行")
	}
}

// TestCostGuardRatioDisabled 验证比例为 0 时不限制。
func TestCostGuardRatioDisabled(t *testing.T) {
	g := NewCostGuard(CostGuardConfig{MaxCostRatio: 0, Window: time.Hour})
	baseline := richModel()
	ok, _ := g.AllowCandidate("memory", richModel(), &baseline, smallReq())
	if !ok {
		t.Fatal("比例未设置时不应限制")
	}
}

// TestCostGuardBudgetExhaustion 验证预算耗尽后熔断。
func TestCostGuardBudgetExhaustion(t *testing.T) {
	g := NewCostGuard(CostGuardConfig{BudgetUSD: 0.01, Window: time.Hour})
	if g.Exceeded("memory") {
		t.Fatal("初始不应超预算")
	}
	if g.Remaining("memory") <= 0 {
		t.Fatal("初始应有剩余预算")
	}

	g.Record("memory", 0.02)
	if !g.Exceeded("memory") {
		t.Fatal("超出预算后应标记为超限")
	}
	if g.Remaining("memory") >= 0 {
		t.Fatal("超预算后剩余应为负")
	}

	// 超预算后候选模型一律被拦下。
	ok, reason := g.AllowCandidate("memory", cheapModel(), nil, smallReq())
	if ok {
		t.Fatal("预算耗尽后不应放行任何模型")
	}
	if !strings.Contains(reason, "预算") {
		t.Fatalf("原因应说明预算耗尽: %q", reason)
	}
}

// TestCostGuardWindowReset 验证窗口过期后预算恢复。
func TestCostGuardBudgetWindowReset(t *testing.T) {
	g := NewCostGuard(CostGuardConfig{BudgetUSD: 0.01, Window: time.Millisecond})
	g.Record("memory", 0.02)
	if !g.Exceeded("memory") {
		t.Fatal("应已超预算")
	}
	time.Sleep(5 * time.Millisecond)
	if g.Exceeded("memory") {
		t.Fatal("窗口过期后预算应恢复")
	}
	if g.Spend("memory") != 0 {
		t.Fatalf("窗口过期后累计应归零，实际 %v", g.Spend("memory"))
	}
}

// TestCostGuardCheapOnly 验证 free_only 语义：更贵的模型被拦。
func TestCostGuardCheapOnly(t *testing.T) {
	g := NewCostGuard(CostGuardConfig{CheapOnly: true, Window: time.Hour})
	baseline := cheapModel()

	ok, reason := g.AllowCandidate("memory", richModel(), &baseline, smallReq())
	if ok {
		t.Fatal("cheap_only 模式下更贵的模型应被拦下")
	}
	if !strings.Contains(reason, "cheap_only") {
		t.Fatalf("原因应说明 cheap_only: %q", reason)
	}

	// 同价模型放行。
	ok, _ = g.AllowCandidate("memory", cheapModel(), &baseline, smallReq())
	if !ok {
		t.Fatal("同价模型应放行")
	}
}

// TestCostGuardFilterCandidates 验证批量过滤。
func TestCostGuardFilterCandidates(t *testing.T) {
	g := NewCostGuard(CostGuardConfig{MaxCostRatio: 0.5, Window: time.Hour})
	baseline := richModel()
	candidates := []config.ModelInfo{richModel(), cheapModel()}

	kept, skipped := g.FilterCandidates("memory", candidates, &baseline, smallReq())
	if len(kept) != 1 {
		t.Fatalf("应保留 1 个，实际 %d", len(kept))
	}
	if kept[0].Name != "cheap" {
		t.Fatalf("应保留便宜的，实际 %s", kept[0].Name)
	}
	if len(skipped) != 1 {
		t.Fatalf("应记录 1 条跳过原因，实际 %d", len(skipped))
	}
}

// TestCostGuardBudgetUnlimited 验证未设预算时 Remaining 为正无穷。
func TestCostGuardBudgetUnlimited(t *testing.T) {
	g := NewCostGuard(CostGuardConfig{Window: time.Hour})
	if g.Remaining("memory") <= 0 {
		t.Fatal("未设预算时剩余应为正无穷")
	}
	if g.Exceeded("memory") {
		t.Fatal("未设预算时不应超限")
	}
}

// TestOrderAuxiliaryPrefersCheap 验证辅助任务排序便宜优先。
func TestOrderAuxiliaryPrefersCheap(t *testing.T) {
	models := []config.ModelInfo{
		richModel(),
		cheapModel(),
	}
	out := OrderAuxiliary(models, nil)
	if len(out) != 2 {
		t.Fatalf("应返回 2 个，实际 %d", len(out))
	}
	if out[0].Name != "cheap" {
		t.Fatalf("便宜模型应排第一，实际 %s", out[0].Name)
	}
}

// TestEstimateCostCacheAware 验证缓存命中的 token 按缓存价计费，不被重复计价。
//
// PromptTokens 已经包含缓存命中的部分，所以未命中的量要先扣出来。
// 命中 50 万（缓存价 1 美元/M）+ 未命中 50 万（原价 10 美元/M）= 5.5 美元；
// 旧实现按 100 万全价算，会算成 10 美元。
func TestEstimateCostCacheAware(t *testing.T) {
	model := config.ModelInfo{
		Name: "cached", ModelIdentifier: "cached-v1",
		PriceIn: 10.0, PriceOut: 20.0, CachePriceIn: 1.0,
	}
	usage := &Usage{PromptTokens: 1_000_000, CacheHitTokens: 500_000}
	est := EstimateCost(model, usage)
	if est.USD < 5.49 || est.USD > 5.51 {
		t.Fatalf("缓存计价错误: %v（期望 5.5）", est.USD)
	}
}

// TestEstimateCostNoCachePrice 验证没配缓存价时按原价算（缓存不打折）。
func TestEstimateCostNoCachePrice(t *testing.T) {
	model := config.ModelInfo{Name: "nocache", PriceIn: 10.0, PriceOut: 20.0}
	usage := &Usage{PromptTokens: 1_000_000, CacheHitTokens: 500_000}
	est := EstimateCost(model, usage)
	if est.USD < 9.99 || est.USD > 10.01 {
		t.Fatalf("未配缓存价时应按原价计: %v（期望 10）", est.USD)
	}
}

// TestEstimateCostClampsCacheTokens 验证缓存 token 数异常时不会算出负成本。
func TestEstimateCostClampsCacheTokens(t *testing.T) {
	model := config.ModelInfo{Name: "m", PriceIn: 10.0, PriceOut: 20.0, CachePriceIn: 1.0}
	// 缓存数大于 prompt 数（脏数据）。
	est := EstimateCost(model, &Usage{PromptTokens: 100, CacheHitTokens: 999})
	if est.USD < 0 {
		t.Fatalf("成本不应为负: %v", est.USD)
	}
	if est.USD > 0.001 {
		t.Fatalf("缓存数被夹到 prompt 后成本应为 100*10/1e6=0.001: %v", est.USD)
	}
}

// TestOrderAuxiliaryPrefersLowCapability 验证同价时辅助任务优先低能力模型。
//
// 辅助任务（压缩摘要、审批分类、标题生成…）要的是「够用就好」，
// 必须挑便宜的弱模型；旧实现的方向是反的，会优先挑 pro/max 这类重模型，
// 与“尽量节约费用”的目标相反。
func TestOrderAuxiliaryPrefersLowCapability(t *testing.T) {
	pro := config.ModelInfo{Name: "some-pro", PriceIn: 1.0, PriceOut: 2.0}
	flash := config.ModelInfo{Name: "some-flash", PriceIn: 1.0, PriceOut: 2.0}
	out := OrderAuxiliary([]config.ModelInfo{pro, flash}, nil)
	if len(out) != 2 {
		t.Fatalf("应返回 2 个，实际 %d", len(out))
	}
	if out[0].Name != "some-flash" {
		t.Fatalf("同价时辅助任务应优先低能力模型，实际 %s", out[0].Name)
	}
}

// TestOrderAuxiliaryDoesNotMutateInput 验证排序不会改动调用方传入的切片。
func TestOrderAuxiliaryDoesNotMutateInput(t *testing.T) {
	models := []config.ModelInfo{richModel(), cheapModel()}
	before := append([]config.ModelInfo(nil), models...)
	_ = OrderAuxiliary(models, nil)
	if models[0].Name != before[0].Name || models[1].Name != before[1].Name {
		t.Fatalf("排序不应改动入参: %v -> %v", before, models)
	}
}

// TestIsAuxiliaryTask 验证辅助任务识别。
//
// 注意：这里识别的是**辅助任务名**（compression/memory/approval/...），
// 而不是档位名（utils/fast_model）。档位名是否属于辅助路径，
// 由 Manager 根据辅助槽位映射判断（见 isAuxiliaryTask）。
func TestIsAuxiliaryTask(t *testing.T) {
	if !IsAuxiliaryTask("memory") {
		t.Fatal("memory 应被识别为辅助任务")
	}
	if !IsAuxiliaryTask("compression") {
		t.Fatal("compression 应被识别为辅助任务")
	}
	if IsAuxiliaryTask("planner") {
		t.Fatal("planner 不应被识别为辅助任务")
	}
	// utils 是档位名不是任务名。
	if IsAuxiliaryTask("utils") {
		t.Fatal("utils 是档位名，不应被识别为辅助任务名")
	}
}

// TestManagerIsAuxiliaryTaskViaSlots 验证通过辅助槽位映射识别辅助路径。
func TestManagerIsAuxiliaryTaskViaSlots(t *testing.T) {
	m := NewManager(&config.ModelConfig{})
	// 没有槽位映射时不是辅助路径。
	if m.isAuxiliaryTask("utils") {
		t.Fatal("没有槽位映射时不应判定为辅助路径")
	}
	// 配了槽位后，槽位名对应的任务走辅助路径。
	m.SetAuxiliarySlots(map[config.AuxiliaryTask]string{
		config.AuxiliarySelfReview: "utils",
	})
	if !m.isAuxiliaryTask("utils") {
		t.Fatal("命中辅助槽位的任务应走辅助路径")
	}
	if m.isAuxiliaryTask("planner") {
		t.Fatal("planner 不应走辅助路径")
	}
}
