package statistics

// 本文件实现用量洞察的生成逻辑（聚合 llm_usage / model_task_usage），
// 对齐 Hermes 的 insights.py。

import (
	"context"
	"sort"
	"time"

	"github.com/maibot/maibot/internal/db"
)

// 兜底价格（美元 / 每百万 token）。
//
// 正常情况下费用由 llmservice 用 model_config.toml 里的真实单价算好并写进
// llm_usage.cost；只有当那一列是 0（例如免费模型、或历史数据没记价）时才会
// 用到下面的兜底值。缓存价取常见的 0.3 折算，用于估算“缓存省了多少钱”。
const (
	defaultPriceInPerMTok      = 3.0
	defaultPriceOutPerMTok     = 15.0
	defaultCachePriceInPerMTok = 0.3
)

// GenerateUsageReport 从数据库聚合生成全局用量与费用洞察报告。
//
// 统计项：
//   - 各任务的请求数、失败数、Token 消耗（Prompt/Completion/CacheHit）；
//   - 缓存命中率；
//   - 估算花费（USD）与通过缓存节省的费用。
//
// 缓存命中率的口径：各 provider 适配层统一按
// CacheMissTokens = PromptTokens - CacheHitTokens 计算未命中量，
// 也就是说 **PromptTokens 已经包含缓存命中的部分**，
// 所以命中率 = CacheHitTokens / PromptTokens（而不是再把 cache 加一次）。
// 当 PromptTokens 为 0 时退回到 CacheHit/(CacheHit+CacheMiss)。
func GenerateUsageReport(ctx context.Context, days int) (GlobalUsageReport, error) {
	gdb, err := db.Get()
	if err != nil {
		// 数据库不可用时必须报错：静默返回空报告会让看板显示「零开销」，
		// 比直接报错危险得多。
		return GlobalUsageReport{}, err
	}
	if gdb == nil {
		return GlobalUsageReport{}, ErrNoDatabase
	}
	if days <= 0 {
		days = 30
	}
	cutoff := time.Now().AddDate(0, 0, -days)

	var usages []db.ModelUsage
	if err := gdb.WithContext(ctx).Where("timestamp >= ?", cutoff).Find(&usages).Error; err != nil {
		return GlobalUsageReport{}, err
	}

	type taskAgg struct {
		reqs     int
		failures int
		prompt   int
		comp     int
		cache    int
		miss     int
		usd      float64
		saved    float64
	}

	byTask := make(map[string]*taskAgg)
	totalReqs, totalFailures := 0, 0
	totalPrompt, totalComp, totalCache, totalMiss := 0, 0, 0, 0
	totalUSD, totalSaved := 0.0, 0.0

	for _, u := range usages {
		task := "unknown"
		if u.TaskName != nil && *u.TaskName != "" {
			task = *u.TaskName
		}
		agg, ok := byTask[task]
		if !ok {
			agg = &taskAgg{}
			byTask[task] = agg
		}
		totalReqs++
		agg.reqs++
		// 失败与否看显式的 failed 标记，而不是拿「延迟 <= 0」当代理指标
		//（正常调用的延迟几乎不可能恰好为 0，那样统计出来的失败数恒为 0）。
		if u.Failed {
			totalFailures++
			agg.failures++
			// 失败调用没有响应，也就没有 token 用量与费用。
			continue
		}
		agg.prompt += u.PromptTokens
		agg.comp += u.CompletionTokens
		agg.cache += u.PromptCacheHitTokens
		agg.miss += u.PromptCacheMissTokens

		totalPrompt += u.PromptTokens
		totalComp += u.CompletionTokens
		totalCache += u.PromptCacheHitTokens
		totalMiss += u.PromptCacheMissTokens

		costUSD := u.Cost
		if costUSD <= 0 {
			// 没有记录真实费用时用兜底价估算。
			costUSD = (float64(u.PromptTokens)*defaultPriceInPerMTok +
				float64(u.CompletionTokens)*defaultPriceOutPerMTok) / 1_000_000
		}
		savedUSD := 0.0
		if u.PromptCacheHitTokens > 0 {
			savedUSD = (float64(u.PromptCacheHitTokens) *
				(defaultPriceInPerMTok - defaultCachePriceInPerMTok)) / 1_000_000
		}

		agg.usd += costUSD
		agg.saved += savedUSD
		totalUSD += costUSD
		totalSaved += savedUSD
	}

	tasks := make([]TaskUsageSummary, 0, len(byTask))
	for name, agg := range byTask {
		tasks = append(tasks, TaskUsageSummary{
			TaskName:         name,
			RequestCount:     agg.reqs,
			FailureCount:     agg.failures,
			PromptTokens:     agg.prompt,
			CompletionTokens: agg.comp,
			CacheHitTokens:   agg.cache,
			CacheHitRate:     cacheHitRate(agg.prompt, agg.cache, agg.miss),
			EstimatedUSD:     agg.usd,
			SavedUSD:         agg.saved,
		})
	}
	// map 的遍历顺序是随机的：不排序的话看板上的任务行每次刷新都在乱跳。
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].TaskName < tasks[j].TaskName })

	return GlobalUsageReport{
		GeneratedAt:       time.Now(),
		TotalRequests:     totalReqs,
		TotalFailures:     totalFailures,
		PromptTokens:      totalPrompt,
		CompletionTokens:  totalComp,
		CacheHitTokens:    totalCache,
		OverallHitRate:    cacheHitRate(totalPrompt, totalCache, totalMiss),
		TotalEstimatedUSD: totalUSD,
		TotalSavedUSD:     totalSaved,
		Tasks:             tasks,
	}, nil
}

// cacheHitRate 计算缓存命中率。
//
// prompt 已经包含缓存命中的 token，所以分母用 prompt；
// prompt 为 0（老数据没记）时退回 cache+miss。
func cacheHitRate(prompt, cache, miss int) float64 {
	denom := prompt
	if denom <= 0 {
		denom = cache + miss
	}
	if denom <= 0 {
		return 0
	}
	if cache < 0 {
		cache = 0
	}
	if cache > denom {
		cache = denom
	}
	return float64(cache) / float64(denom)
}
