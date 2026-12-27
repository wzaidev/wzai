package llm

// 成本守卫的预算/比例/排序契约测试（cost_guard.go / scheduler.go）。
//
// 覆盖：
//   - MaxCostRatio：候选模型估算成本超过「基准模型成本 × 比例」时被拦下，
//     恰好等于上限时放行（比较是严格大于，边界值走「放行」一侧）；
//   - BudgetUSD + Window：窗口内累计、超预算熔断（ErrBudgetExceeded）、
//     窗口滚动后自动恢复、并发累计安全；
//   - OrderAuxiliary：便宜优先、同价时低能力优先、并列时顺序确定、
//     且不改动调用方传入的切片；
//   - EstimateCost：缓存命中按缓存价计费、缓存 token 被夹到 prompt token 以内。

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/maibot/maibot/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// guardModel 造一个指定单价的模型。
func guardModel(name string, priceIn, priceOut float64) config.ModelInfo {
	return config.ModelInfo{
		Name:            name,
		ModelIdentifier: name + "-v1",
		ModelType:       "llm",
		APIProvider:     "test-provider",
		PriceIn:         priceIn,
		PriceOut:        priceOut,
	}
}

// tierModel 造一个显式声明能力档位的模型（不依赖名字启发）。
func tierModel(name string, priceIn, priceOut float64, tier string) config.ModelInfo {
	m := guardModel(name, priceIn, priceOut)
	m.ExtraParams = map[string]any{"capability": tier}
	return m
}

// TestCostGuardMaxCostRatioBoundary 用表驱动钉死单次成本上限的比较语义。
//
// 基准请求的估算 token 是确定的：输入 2000、输出 500（见 EstimateRequestCost
// 的默认值）。因此把单价选成能让整除成立的数值，成本就是精确值，
// 边界用例不会被浮点误差污染。
//
// 比较语义：**严格大于**才拦下 —— 恰好等于上限的候选**放行**。
func TestCostGuardMaxCostRatioBoundary(t *testing.T) {
	// 基准：2000×500 + 500×2000 = 2e6 → 成本恰好 2 美元。
	baseline := guardModel("baseline", 500, 2000)
	// 上限 = 2 × 0.5 = 1 美元。
	// 候选：2000×250 + 500×1000 = 1e6 → 成本恰好 1 美元（正好等于上限）。
	exact := guardModel("exact", 250, 1000)
	// 候选：2000×500 + 500×4000 = 3e6 → 成本 3 美元（超过上限）。
	over := guardModel("over", 500, 4000)
	// 候选：2000×250 + 500×500 = 750000 → 成本 0.75 美元（低于上限）。
	under := guardModel("under", 250, 500)

	cases := []struct {
		name      string
		candidate config.ModelInfo
		wantAllow bool
	}{
		{"恰好等于上限（放行）", exact, true},
		{"超过上限（拦下）", over, false},
		{"低于上限（放行）", under, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewCostGuard(CostGuardConfig{MaxCostRatio: 0.5, Window: time.Hour})
			ok, reason := g.AllowCandidate("memory", tc.candidate, &baseline, smallReq())
			assert.Equal(t, tc.wantAllow, ok, "放行判定错误: %s", reason)
			if !tc.wantAllow {
				assert.Contains(t, reason, "超过上限", "拦下时应说明超上限: %q", reason)
			}
		})
	}
}

// TestCostGuardMaxCostRatioUsesEstimatedCost 验证比较用的是**估算成本**。
//
// 同一批模型、同一请求下，估算成本与模型身份无关，只与单价有关；
// 断言 ratio 比较的正是 EstimateRequestCost 的结果。
func TestCostGuardMaxCostRatioUsesEstimatedCost(t *testing.T) {
	baseline := guardModel("baseline", 500, 2000)
	g := NewCostGuard(CostGuardConfig{MaxCostRatio: 0.5, Window: time.Hour})
	req := smallReq()

	// 基准估算成本恰好是 2 美元 → 上限 1 美元。
	baseCost := EstimateRequestCost(baseline, req)
	require.InDelta(t, 2.0, baseCost.USD, 1e-9, "基准估算成本应恰为 2 美元")

	// 候选成本必须与估算函数一致（守卫用的是估算值，不是别的口径）。
	candidate := guardModel("candidate", 250, 1000)
	candCost := EstimateRequestCost(candidate, req)
	require.InDelta(t, 1.0, candCost.USD, 1e-9, "候选估算成本应恰为 1 美元")

	ok, reason := g.AllowCandidate("memory", candidate, &baseline, req)
	assert.True(t, ok, "估算成本恰好等于上限时应放行: %s", reason)
}

// TestCostGuardBudgetAccumulateAndBreaker 验证预算累计与熔断。
//
// 表驱动覆盖「低于预算放行 / 恰好等于预算拦下 / 超过预算拦下」，
// 并验证超预算后**不再花钱**（后续调用一律被拒）。
func TestCostGuardBudgetAccumulateAndBreaker(t *testing.T) {
	cases := []struct {
		name        string
		budget      float64
		record      float64
		wantBlocked bool
	}{
		{"低于预算", 1.0, 0.5, false},
		{"恰好等于预算（视为已耗尽）", 1.0, 1.0, true},
		{"超过预算", 1.0, 1.5, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewCostGuard(CostGuardConfig{BudgetUSD: tc.budget, Window: time.Hour})

			// 初始：未超限，有剩余预算。
			assert.False(t, g.Exceeded("memory"), "初始不应超限")
			assert.Greater(t, g.Remaining("memory"), 0.0, "初始应有剩余预算")

			g.Record("memory", tc.record)
			assert.InDelta(t, tc.record, g.Spend("memory"), 1e-9, "累计花费应正确")

			ok, reason := g.AllowCandidate("memory", cheapModel(), nil, smallReq())
			if tc.wantBlocked {
				assert.False(t, ok, "超预算后不应放行")
				assert.Contains(t, reason, "预算", "拦下时应说明预算耗尽: %q", reason)
				assert.True(t, g.Exceeded("memory"), "应标记为超限")
			} else {
				assert.True(t, ok, "未超预算应放行: %s", reason)
				assert.False(t, g.Exceeded("memory"), "不应标记为超限")
			}
		})
	}
}

// TestCostGuardBudgetRefusesFurtherCalls 验证超预算后进一步调用被彻底拒绝。
//
// 熔断后不再调用模型（不发 HTTP 请求），因此不会继续花钱。
func TestCostGuardBudgetRefusesFurtherCalls(t *testing.T) {
	var calls int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer srv.Close()

	cfg := &config.ModelConfig{
		APIProviders: []config.APIProvider{{
			Name: "test-provider", BaseURL: srv.URL, AuthType: config.AuthNone,
		}},
		Models: []config.ModelInfo{guardModel("m-cheap", 1, 2)},
		ModelTaskConfig: config.ModelTaskConfig{
			Utils:   config.TaskConfig{ModelList: []string{"m-cheap"}},
			Planner: config.TaskConfig{ModelList: []string{"m-cheap"}},
		},
	}
	mgr := NewManager(cfg)

	// 预算极小 → 立刻熔断。
	guard := NewCostGuard(CostGuardConfig{BudgetUSD: 0.0001, Window: time.Hour})
	guard.Record("utils", 1.0)
	mgr.SetCostGuard(guard)

	_, _, err := mgr.CompleteWithQuality(context.Background(), "utils", smallReq())
	require.Error(t, err, "超预算后调用应失败")
	assert.ErrorIs(t, err, ErrBudgetExceeded, "应返回预算耗尽的哨兵错误")

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 0, calls, "熔断后不应再发出任何 HTTP 请求（不再花钱）")
}

// TestCostGuardBudgetWindowRollover 验证窗口滚动后预算自动恢复。
func TestCostGuardBudgetWindowRollover(t *testing.T) {
	g := NewCostGuard(CostGuardConfig{BudgetUSD: 1.0, Window: 20 * time.Millisecond})

	g.Record("memory", 0.8)
	assert.InDelta(t, 0.8, g.Spend("memory"), 1e-9, "窗口内应累计")
	assert.False(t, g.Exceeded("memory"), "未超预算")

	// 再记一笔 → 超预算，被熔断。
	g.Record("memory", 0.5)
	assert.True(t, g.Exceeded("memory"), "应已超预算")
	ok, _ := g.AllowCandidate("memory", cheapModel(), nil, smallReq())
	assert.False(t, ok, "超预算时应被拦下")

	// 等窗口过期 → 自动恢复。
	time.Sleep(40 * time.Millisecond)
	assert.False(t, g.Exceeded("memory"), "窗口过期后应自动恢复")
	assert.InDelta(t, 0.0, g.Spend("memory"), 1e-9, "窗口过期后累计应归零")
	ok, reason := g.AllowCandidate("memory", cheapModel(), nil, smallReq())
	assert.True(t, ok, "恢复后应放行: %s", reason)
}

// TestCostGuardConcurrentRecordIsSafe 验证并发记账/查询不会数据竞争，
// 且累计金额精确（不丢不重）。
func TestCostGuardConcurrentRecordIsSafe(t *testing.T) {
	g := NewCostGuard(CostGuardConfig{BudgetUSD: 1000, Window: time.Hour})

	const workers = 16
	const perWorker = 50
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < perWorker; j++ {
				g.Record("memory", 0.01)
				_ = g.Spend("memory")
				_ = g.Exceeded("memory")
				_ = g.Remaining("memory")
			}
		}()
	}
	wg.Wait()

	assert.InDelta(t, float64(workers*perWorker)*0.01, g.Spend("memory"), 1e-6,
		"并发累计金额应精确")
}

// TestOrderAuxiliaryDoesNotMutateCallerSlice 验证排序不改动调用方的切片。
//
// 表驱动覆盖不同输入长度与不同排序结果的情况。
func TestOrderAuxiliaryDoesNotMutateCallerSlice(t *testing.T) {
	cases := []struct {
		name   string
		models []config.ModelInfo
	}{
		{"两个模型（顺序需要翻转）", []config.ModelInfo{guardModel("rich", 10, 20), guardModel("cheap", 1, 2)}},
		{"三个模型", []config.ModelInfo{
			guardModel("c", 3, 3), guardModel("a", 1, 1), guardModel("b", 2, 2),
		}},
		{"空切片", nil},
		{"单个模型", []config.ModelInfo{guardModel("only", 1, 1)}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := append([]config.ModelInfo(nil), tc.models...)
			_ = OrderAuxiliary(tc.models, nil)
			require.Equal(t, len(before), len(tc.models), "切片长度不应改变")
			for i := range before {
				assert.Equal(t, before[i].Name, tc.models[i].Name, "第 %d 项被改动了", i)
				assert.Equal(t, before[i].PriceIn, tc.models[i].PriceIn, "第 %d 项价格被改动了", i)
			}
		})
	}
}

// TestOrderAuxiliaryPrefersLowestCapability 验证同价时优先**低**能力档位。
//
// 这是回归测试：旧实现用的是 (TierHigh-tier)*100，会优先挑 pro/max 这类
// 强模型，与「辅助任务尽量省钱」的目标完全相反。
// 现在用的是 (tier-TierLow)*100，低能力排在前面。
func TestOrderAuxiliaryPrefersLowestCapability(t *testing.T) {
	cases := []struct {
		name    string
		models  []config.ModelInfo
		wantTop string
	}{
		{
			name:    "high vs low",
			models:  []config.ModelInfo{tierModel("m-high", 1, 1, "high"), tierModel("m-low", 1, 1, "low")},
			wantTop: "m-low",
		},
		{
			name:    "mid vs low",
			models:  []config.ModelInfo{tierModel("m-mid", 1, 1, "mid"), tierModel("m-low", 1, 1, "low")},
			wantTop: "m-low",
		},
		{
			name:    "high vs mid（输入顺序相反）",
			models:  []config.ModelInfo{tierModel("m-low", 1, 1, "low"), tierModel("m-high", 1, 1, "high")},
			wantTop: "m-low",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := OrderAuxiliary(tc.models, nil)
			require.NotEmpty(t, out)
			assert.Equal(t, tc.wantTop, out[0].Name, "同价时应优先低能力档位")
			// 低能力必须排在高能力前面。
			lowIdx, highIdx := -1, -1
			for i, m := range out {
				switch ParseCapabilityTier(m) {
				case TierLow:
					if lowIdx < 0 {
						lowIdx = i
					}
				case TierHigh:
					highIdx = i
				}
			}
			if lowIdx >= 0 && highIdx >= 0 {
				assert.Less(t, lowIdx, highIdx, "低能力应排在高能力之前")
			}
		})
	}
}

// TestOrderAuxiliaryPriceBeatsCapability 验证单价是第一排序键。
//
// 即使便宜模型能力更高，也应排在前面——省钱优先于能力。
func TestOrderAuxiliaryPriceBeatsCapability(t *testing.T) {
	models := []config.ModelInfo{
		tierModel("m-cheap-low", 1, 1, "low"),
		tierModel("m-expensive-high", 50, 50, "high"),
	}
	out := OrderAuxiliary(models, nil)
	require.Len(t, out, 2)
	assert.Equal(t, "m-cheap-low", out[0].Name, "单价应优先于能力档位")
}

// TestOrderAuxiliaryDeterministicTieBreak 验证完全并列时顺序确定且可复现。
//
// 单价与能力都相同时，排序必须稳定（保持输入的相对顺序），
// 多次调用结果一致。
func TestOrderAuxiliaryDeterministicTieBreak(t *testing.T) {
	models := []config.ModelInfo{
		tierModel("m-a", 1, 1, "mid"),
		tierModel("m-b", 1, 1, "mid"),
		tierModel("m-c", 1, 1, "mid"),
	}
	first := OrderAuxiliary(models, nil)
	require.Len(t, first, 3)
	assert.Equal(t, []string{"m-a", "m-b", "m-c"},
		[]string{first[0].Name, first[1].Name, first[2].Name}, "并列时应保持输入顺序")

	for i := 0; i < 5; i++ {
		again := OrderAuxiliary(models, nil)
		for j := range first {
			assert.Equal(t, first[j].Name, again[j].Name, "并列排序应可复现")
		}
	}
}

// TestEstimateCostCacheAwareTable 用表驱动验证缓存计费口径。
//
// PromptTokens 已包含缓存命中部分，命中部分按缓存价计费；
// 缓存 token 数被夹到 prompt token 以内（脏数据不会算出负成本）。
func TestEstimateCostCacheAwareTable(t *testing.T) {
	model := config.ModelInfo{
		Name: "cached", PriceIn: 10.0, PriceOut: 20.0, CachePriceIn: 1.0,
	}
	noCachePrice := config.ModelInfo{Name: "nocache", PriceIn: 10.0, PriceOut: 20.0}

	cases := []struct {
		name    string
		model   config.ModelInfo
		usage   *Usage
		wantUSD float64
	}{
		{
			name:    "全量命中缓存",
			model:   model,
			usage:   &Usage{PromptTokens: 1_000_000, CacheHitTokens: 1_000_000},
			wantUSD: 1.0,
		},
		{
			name:    "一半命中缓存",
			model:   model,
			usage:   &Usage{PromptTokens: 1_000_000, CacheHitTokens: 500_000},
			wantUSD: 5.5,
		},
		{
			name:    "完全未命中缓存",
			model:   model,
			usage:   &Usage{PromptTokens: 1_000_000, CacheHitTokens: 0},
			wantUSD: 10.0,
		},
		{
			// 缓存数被夹到 prompt（100），于是 100 个 token 全部按缓存价计：
			// 100 × 1 美元/百万 = 0.0001 美元（未命中量为 0）。
			name:    "缓存数超过 prompt 数（被夹住）",
			model:   model,
			usage:   &Usage{PromptTokens: 100, CacheHitTokens: 999},
			wantUSD: 0.0001,
		},
		{
			name:    "缓存数为负（按 0 处理）",
			model:   model,
			usage:   &Usage{PromptTokens: 1_000_000, CacheHitTokens: -50},
			wantUSD: 10.0,
		},
		{
			name:    "没配缓存价时按原价计",
			model:   noCachePrice,
			usage:   &Usage{PromptTokens: 1_000_000, CacheHitTokens: 500_000},
			wantUSD: 10.0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			est := EstimateCost(tc.model, tc.usage)
			assert.InDelta(t, tc.wantUSD, est.USD, 1e-9, "成本估算错误")
			assert.GreaterOrEqual(t, est.USD, 0.0, "成本不应为负")
		})
	}
}
