package statistics

// 本文件实现“费用、token 与缓存命中率统计看板数据源”，
// 对应 Hermes 的 insights.py / 费用与用量聚合。
//
// 目标：
//   - 统计全局及各任务（planner/memory/utils/...）的请求数、失败数、token 消耗（输入、输出、缓存命中）；
//   - 计算缓存命中率（Cache Hit Rate = CacheHitTokens / PromptTokens，
//     因为 PromptTokens 已经包含缓存命中的部分）；
//   - 估算美元总花费与通过缓存节省的费用。

import (
	"errors"
	"time"
)

// ErrNoDatabase 表示统计聚合时数据库不可用。
//
// 单独定义成哨兵错误，是为了让调用方能区分「数据库没开」和「查询出错」。
var ErrNoDatabase = errors.New("statistics: 数据库不可用")

// TaskUsageSummary 是单个任务的用量与成本汇总。
type TaskUsageSummary struct {
	TaskName         string  `json:"task_name"`
	RequestCount     int     `json:"request_count"`
	FailureCount     int     `json:"failure_count"`
	PromptTokens     int     `json:"prompt_tokens"`
	CompletionTokens int     `json:"completion_tokens"`
	CacheHitTokens   int     `json:"cache_hit_tokens"`
	CacheHitRate     float64 `json:"cache_hit_rate"` // 0 ~ 1
	EstimatedUSD     float64 `json:"estimated_usd"`  // 估算花费
	SavedUSD         float64 `json:"saved_usd"`      // 缓存命节省的估算费用
}

// GlobalUsageReport 是全局用量与费用报告。
type GlobalUsageReport struct {
	GeneratedAt       time.Time          `json:"generated_at"`
	TotalRequests     int                `json:"total_requests"`
	TotalFailures     int                `json:"total_failures"`
	PromptTokens      int                `json:"prompt_tokens"`
	CompletionTokens  int                `json:"completion_tokens"`
	CacheHitTokens    int                `json:"cache_hit_tokens"`
	OverallHitRate    float64            `json:"overall_hit_rate"`
	TotalEstimatedUSD float64            `json:"total_estimated_usd"`
	TotalSavedUSD     float64            `json:"total_saved_usd"`
	Tasks             []TaskUsageSummary `json:"tasks"`
}
