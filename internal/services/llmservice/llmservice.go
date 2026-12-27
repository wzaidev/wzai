// Package llmservice 提供 LLM 服务层封装。
//
// 对应 Python 版 src/services/llm_service.py：
//   - LLMServiceClient 是面向上层模块的模型调用门面
//   - 调用 internal/llm.Manager 完成实际请求
//   - 通过 llm.SetUsageRecorder 注册用量记录器，把用量写入 llm_usage / model_task_usage 表
//
// 设计原则：
//   - 不在 llm 包中直接依赖 db，由本包注册 recorder 解耦
package llmservice

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/llm"
)

// 日志器。
var log = logger.Get("llm_service")

// GenerationOptions 是文本生成选项，对应 Python 版 LLMGenerationOptions。
type GenerationOptions struct {
	Temperature    *float64
	MaxTokens      *int
	ModelName      string
	Tools          []llm.ToolOption
	ResponseFormat *llm.ResponseFormat
}

// ResponseResult 是一次模型调用的结果，对应 Python 版 LLMResponseResult。
type ResponseResult struct {
	Content      string
	Reasoning    string
	ToolCalls    []llm.ToolCall
	Model        string
	Provider     string
	Usage        llm.Usage
	Latency      time.Duration
	FinishReason string
}

// Client 是面向上层模块的 LLM 服务门面，对应 Python 版 LLMServiceClient。
type Client struct {
	manager     *llm.Manager
	taskName    string
	requestType string
	sessionID   string
}

// NewClient 创建 LLM 服务客户端。
func NewClient(manager *llm.Manager, taskName, requestType, sessionID string) *Client {
	return &Client{
		manager:     manager,
		taskName:    resolveTaskName(manager, taskName),
		requestType: requestType,
		sessionID:   strings.TrimSpace(sessionID),
	}
}

// GenerateResponse 生成单轮文本响应，对应 Python 版 generate_response。
func (c *Client) GenerateResponse(ctx context.Context, prompt string, opts GenerationOptions) (*ResponseResult, error) {
	req := &llm.ChatRequest{
		Messages: []llm.ContentMessage{
			llm.UserText(prompt),
		},
		Tools:          opts.Tools,
		ResponseFormat: opts.ResponseFormat,
		Temperature:    opts.Temperature,
		MaxTokens:      opts.MaxTokens,
	}
	return c.complete(ctx, req)
}

// GenerateResponseWithMessages 基于多轮消息生成响应，对应 Python 版 generate_response_with_context。
func (c *Client) GenerateResponseWithMessages(ctx context.Context, messages []llm.ContentMessage, opts GenerationOptions) (*ResponseResult, error) {
	req := &llm.ChatRequest{
		Messages:       messages,
		Tools:          opts.Tools,
		ResponseFormat: opts.ResponseFormat,
		Temperature:    opts.Temperature,
		MaxTokens:      opts.MaxTokens,
	}
	return c.complete(ctx, req)
}

// GenerateResponseForImage 为图片生成响应，对应 Python 版 generate_response_for_image。
func (c *Client) GenerateResponseForImage(ctx context.Context, prompt, imageBase64, imageFormat string, opts GenerationOptions) (*ResponseResult, error) {
	mime := "image/" + imageFormat
	if imageFormat == "jpg" {
		mime = "image/jpeg"
	}
	req := &llm.ChatRequest{
		Messages: []llm.ContentMessage{
			{
				Role: llm.RoleUser,
				Parts: []llm.Part{
					llm.TextPart(prompt),
					llm.ImageBase64Part(mime, imageBase64),
				},
			},
		},
		Temperature:    opts.Temperature,
		MaxTokens:      opts.MaxTokens,
		ResponseFormat: opts.ResponseFormat,
	}
	return c.complete(ctx, req)
}

// complete 调用 Manager.CompleteWithQuality（智能调度）并记录用量。
func (c *Client) complete(ctx context.Context, req *llm.ChatRequest) (*ResponseResult, error) {
	if c.manager == nil {
		return nil, fmt.Errorf("LLM 管理器未初始化")
	}
	resp, model, err := c.manager.CompleteWithQuality(ctx, c.taskName, req)
	if err != nil {
		// 失败也要落库：否则统计看板上的“失败数”永远是 0，
		// “某个档位老是失败”这类问题在用量统计里根本看不见。
		recordFailure(c.taskName, model, c.sessionID, c.requestType, err)
		return nil, err
	}
	// 记录用量到 llm_usage 与 model_task_usage 表。
	recordUsage(c.taskName, model, resp, c.sessionID, c.requestType)
	result := &ResponseResult{
		Content:      resp.Content,
		Reasoning:    resp.Reasoning,
		ToolCalls:    resp.ToolCalls,
		Model:        resp.Model,
		Provider:     resp.Provider,
		Usage:        resp.Usage,
		Latency:      resp.Latency,
		FinishReason: resp.FinishReason,
	}
	return result, nil
}

// resolveTaskName 解析任务名，对应 Python 版 service_task_resolver.resolve_task_name。
func resolveTaskName(manager *llm.Manager, taskName string) string {
	taskName = strings.TrimSpace(taskName)
	if taskName == "" {
		// 返回首个可用任务名。
		if cfg := manager.Config(); cfg != nil {
			if t, ok := cfg.Task("replyer"); ok && len(t.ModelList) > 0 {
				return "replyer"
			}
			if t, ok := cfg.Task("utils"); ok && len(t.ModelList) > 0 {
				return "utils"
			}
		}
		return "replyer"
	}
	return taskName
}

// GetAvailableModels 返回所有可用模型任务配置，对应 Python 版 get_available_models。
func GetAvailableModels(manager *llm.Manager) map[string]config.TaskConfig {
	out := map[string]config.TaskConfig{}
	if cfg := manager.Config(); cfg != nil {
		for _, name := range []string{
			"replyer", "planner", "memory", "utils", "learner",
			"fast_model", "emoji", "vlm", "voice", "embedding",
			"image_embedding", "web_search",
		} {
			if t, ok := cfg.Task(name); ok {
				out[name] = t
			}
		}
	}
	return out
}

// recordUsage 把一次调用用量写入数据库。
// 对应 Python 版 llm_service 通过 LLMOrchestrator 记录用量。
func recordUsage(taskName string, model config.ModelInfo, resp *llm.ChatResponse, sessionID, requestType string) {
	gdb, err := db.Get()
	if err != nil {
		log.Warnf("记录用量失败：数据库不可用: %v", err)
		return
	}
	now := time.Now()
	assignName := model.Name
	usage := db.ModelUsage{
		ModelName:             model.Name,
		ModelAssignName:       &assignName,
		ModelAPIProviderName:  resp.Provider,
		SessionID:             sessionID,
		TaskName:              &taskName,
		RequestType:           requestType,
		TimeCost:              resp.Latency.Seconds(),
		Timestamp:             now,
		PromptTokens:          resp.Usage.PromptTokens,
		CompletionTokens:      resp.Usage.CompletionTokens,
		TotalTokens:           resp.Usage.TotalTokens,
		PromptCacheEnabled:    resp.Usage.CacheReported,
		PromptCacheHitTokens:  resp.Usage.CacheHitTokens,
		PromptCacheMissTokens: resp.Usage.CacheMissTokens,
		Cost:                  calculateCost(model, resp.Usage),
	}
	if err := gdb.Create(&usage).Error; err != nil {
		log.Warnf("写入 llm_usage 失败: %v", err)
	}
	// 同步更新 model_task_usage 分钟桶。
	recordModelTaskUsage(taskName, model, resp, now)
}

// recordModelTaskUsage 原子累加分钟桶并清理旧数据，对应 Python 版 record_model_task_usage。
func recordModelTaskUsage(taskName string, model config.ModelInfo, resp *llm.ChatResponse, recordedAt time.Time) {
	gdb, err := db.Get()
	if err != nil {
		return
	}
	bucketTime := recordedAt.Truncate(time.Minute)
	identifier := model.ModelIdentifier
	if identifier == "" {
		identifier = model.Name
	}
	// 尝试 upsert。
	usage := db.ModelTaskUsage{
		BucketTime:      bucketTime,
		TaskName:        taskName,
		ModelName:       model.Name,
		ModelIdentifier: identifier,
		ProviderName:    resp.Provider,
		RequestCount:    1,
		FailureCount:    0,
		SuccessDuration: resp.Latency.Seconds(),
	}
	// SQLite 的 ON CONFLICT 通过 raw SQL 实现。
	sql := `INSERT INTO model_task_usage (bucket_time, task_name, model_name, model_identifier, provider_name, request_count, failure_count, success_duration)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(bucket_time, task_name, model_name, model_identifier, provider_name) DO UPDATE SET
			request_count = model_task_usage.request_count + excluded.request_count,
			failure_count = model_task_usage.failure_count + excluded.failure_count,
			success_duration = model_task_usage.success_duration + excluded.success_duration`
	if err := gdb.Exec(sql, usage.BucketTime, usage.TaskName, usage.ModelName, usage.ModelIdentifier, usage.ProviderName, usage.RequestCount, usage.FailureCount, usage.SuccessDuration).Error; err != nil {
		log.Warnf("写入 model_task_usage 失败: %v", err)
	}
	// 清理 7 天前的数据。
	cutoff := bucketTime.AddDate(0, 0, -7)
	gdb.Where("bucket_time < ?", cutoff).Delete(&db.ModelTaskUsage{})
}

// recordFailure 记录一次失败的模型调用。
//
// 失败调用没有响应，因此没有 token 用量；但它必须写进 llm_usage，
// 否则统计看板的 FailureCount 恒为 0（历史实现用「延迟 <= 0」当失败标志，
// 而正常调用的延迟几乎不可能恰好为 0）。
func recordFailure(taskName string, model config.ModelInfo, sessionID, requestType string, callErr error) {
	gdb, err := db.Get()
	if err != nil || gdb == nil {
		return
	}
	msg := ""
	if callErr != nil {
		msg = callErr.Error()
		if runes := []rune(msg); len(runes) > 500 {
			msg = string(runes[:500])
		}
	}
	usage := db.ModelUsage{
		ModelName:    model.Name,
		SessionID:    sessionID,
		TaskName:     &taskName,
		RequestType:  requestType,
		Timestamp:    time.Now(),
		Failed:       true,
		ErrorMessage: msg,
	}
	if model.Name != "" {
		assignName := model.Name
		usage.ModelAssignName = &assignName
	}
	if err := gdb.Create(&usage).Error; err != nil {
		log.Warnf("写入失败用量记录失败: %v", err)
	}
	recordModelTaskFailure(taskName, model, usage.Timestamp)
}

// recordModelTaskFailure 把一次失败计入 model_task_usage 分钟桶。
//
// 与成功路径的 recordModelTaskUsage 共用同一张分钟桶表，
// 失败只累加 request_count / failure_count，不动 success_duration。
func recordModelTaskFailure(taskName string, model config.ModelInfo, recordedAt time.Time) {
	gdb, err := db.Get()
	if err != nil || gdb == nil {
		return
	}
	bucketTime := recordedAt.Truncate(time.Minute)
	identifier := model.ModelIdentifier
	if identifier == "" {
		identifier = model.Name
	}
	sql := `INSERT INTO model_task_usage (bucket_time, task_name, model_name, model_identifier, provider_name, request_count, failure_count, success_duration)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(bucket_time, task_name, model_name, model_identifier, provider_name) DO UPDATE SET
			request_count = model_task_usage.request_count + excluded.request_count,
			failure_count = model_task_usage.failure_count + excluded.failure_count`
	if err := gdb.Exec(sql, bucketTime, taskName, model.Name, identifier, "", 1, 1, 0.0).Error; err != nil {
		log.Warnf("写入 model_task_usage 失败记录失败: %v", err)
	}
}

// calculateCost 根据模型价格与用量计算费用，对应 Python 版的 cost 计算。
//
// 计费口径：llm.Usage.PromptTokens **包含**缓存命中的部分
// （各 provider 适配层统一按 CacheMissTokens = PromptTokens - CacheHitTokens
// 计算未命中量），所以未命中的输入 token 必须先从 PromptTokens 里扣出来，
// 否则命中的那部分会被按原价计一次、再按缓存价计一次，等于重复收费。
func calculateCost(model config.ModelInfo, usage llm.Usage) float64 {
	cacheIn := usage.CacheHitTokens
	if cacheIn < 0 {
		cacheIn = 0
	}
	if cacheIn > usage.PromptTokens {
		cacheIn = usage.PromptTokens
	}
	missIn := usage.PromptTokens - cacheIn

	// 没配缓存价时按原价算（等价于缓存不打折）。
	cachePrice := model.CachePriceIn
	if cachePrice <= 0 {
		cachePrice = model.PriceIn
	}

	promptCost := float64(missIn) / 1_000_000 * model.PriceIn
	cacheCost := float64(cacheIn) / 1_000_000 * cachePrice
	completionCost := float64(usage.CompletionTokens) / 1_000_000 * model.PriceOut
	return promptCost + cacheCost + completionCost
}

// RegisterUsageRecorder 注册用量记录器到 llm 包，使 llm.Manager 内部的调用也能记录用量。
// 对应 Python 版通过 LLMOrchestrator 注入记录逻辑。
// 本函数导出供 app 层在初始化时调用。
func RegisterUsageRecorder(manager *llm.Manager) {
	llm.SetUsageRecorder(func(taskName string, model config.ModelInfo, resp *llm.ChatResponse, sessionID string) {
		recordUsage(taskName, model, resp, sessionID, "")
	})
}
