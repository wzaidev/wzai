// Package statistics 提供统计服务与小时聚合。
//
// 对应 Python 版：
//   - src/services/statistics_service.py（仪表盘统计、汇总）
//   - src/services/statistics_aggregation_service.py（增量刷新统计汇总表）
//   - src/services/model_task_usage_service.py（模型任务调用统计）
package statistics

import (
	"context"
	"fmt"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/db"
	"gorm.io/gorm"
)

// 日志器。
var log = logger.Get("statistics_service")

// Service 是统计服务，实现 contracts.StatsSink。
type Service struct{}

// NewService 创建统计服务。
func NewService() *Service { return &Service{} }

// RecordMessage 记录一条消息，对应 Python 版 statistics_service 中的消息分桶。
func (s *Service) RecordMessage(sessionID, chatName, chatType string, ts time.Time) {
	gdb, err := db.Get()
	if err != nil {
		return
	}
	bucket := FloorToHour(ts)
	// Upsert 到 statistics_message_hourly。
	sql := `INSERT INTO statistics_message_hourly (bucket_time, chat_id, chat_name, chat_type, message_count, latest_timestamp)
		VALUES (?, ?, ?, ?, 1, ?)
		ON CONFLICT(bucket_time, chat_id) DO UPDATE SET
			message_count = statistics_message_hourly.message_count + 1,
			latest_timestamp = MAX(statistics_message_hourly.latest_timestamp, excluded.latest_timestamp)`
	if err := gdb.Exec(sql, bucket, sessionID, chatName, chatType, ts).Error; err != nil {
		log.Warnf("记录消息统计失败: %v", err)
	}
}

// RecordToolCall 记录一次工具调用。
func (s *Service) RecordToolCall(toolName string, ts time.Time) {
	gdb, err := db.Get()
	if err != nil {
		return
	}
	bucket := FloorToHour(ts)
	sql := `INSERT INTO statistics_tool_hourly (bucket_time, tool_name, call_count)
		VALUES (?, ?, 1)
		ON CONFLICT(bucket_time, tool_name) DO UPDATE SET
			call_count = statistics_tool_hourly.call_count + 1`
	if err := gdb.Exec(sql, bucket, toolName).Error; err != nil {
		log.Warnf("记录工具统计失败: %v", err)
	}
}

// RecordModelCall 记录一次模型调用，对应 contracts.StatsSink.RecordModelCall。
func (s *Service) RecordModelCall(requestType, module, provider, model string, usage contracts.UsageSnapshot, ts time.Time) {
	gdb, err := db.Get()
	if err != nil {
		return
	}
	bucket := FloorToHour(ts)
	timeCostSq := usage.TimeCost * usage.TimeCost
	sql := `INSERT INTO statistics_model_hourly (
			bucket_time, request_type, module_name, provider_name, model_name,
			request_count, prompt_tokens, completion_tokens, total_tokens, cost,
			time_cost_sum, time_cost_sq_sum
		) VALUES (?, ?, ?, ?, ?, 1, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(bucket_time, request_type, model_name, provider_name) DO UPDATE SET
			request_count = statistics_model_hourly.request_count + 1,
			prompt_tokens = statistics_model_hourly.prompt_tokens + excluded.prompt_tokens,
			completion_tokens = statistics_model_hourly.completion_tokens + excluded.completion_tokens,
			total_tokens = statistics_model_hourly.total_tokens + excluded.total_tokens,
			cost = statistics_model_hourly.cost + excluded.cost,
			time_cost_sum = statistics_model_hourly.time_cost_sum + excluded.time_cost_sum,
			time_cost_sq_sum = statistics_model_hourly.time_cost_sq_sum + excluded.time_cost_sq_sum`
	if err := gdb.Exec(sql, bucket, requestType, module, provider, model,
		usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens, usage.Cost,
		usage.TimeCost, timeCostSq).Error; err != nil {
		log.Warnf("记录模型统计失败: %v", err)
	}
}

// FloorToHour 把时间戳向下取整到整点。
func FloorToHour(t time.Time) time.Time {
	return t.Truncate(time.Hour)
}

// Summary 是统计摘要，对应 Python 版 StatisticsSummary。
type Summary struct {
	TotalRequests   int     `json:"total_requests"`
	TotalCost       float64 `json:"total_cost"`
	TotalTokens     int     `json:"total_tokens"`
	InputTokens     int     `json:"input_tokens"`
	OutputTokens    int     `json:"output_tokens"`
	TotalMessages   int64   `json:"total_messages"`
	TotalReplies    int64   `json:"total_replies"`
	AvgResponseTime float64 `json:"avg_response_time"`
}

// GetSummary 获取指定时间范围内的摘要统计，对应 Python 版 get_summary_statistics。
func GetSummary(ctx context.Context, start, end time.Time) (*Summary, error) {
	gdb, err := db.Get()
	if err != nil {
		return nil, err
	}
	var summary Summary
	var totalCost float64
	var inputTokens, outputTokens int
	var avgResponseTime float64
	var requestCount int64
	row := gdb.WithContext(ctx).Model(&db.ModelUsage{}).
		Where("timestamp >= ? AND timestamp <= ?", start, end).
		Select("COUNT(*), COALESCE(SUM(cost),0), COALESCE(SUM(prompt_tokens),0), COALESCE(SUM(completion_tokens),0), COALESCE(AVG(time_cost),0)").
		Row()
	if err := row.Scan(&requestCount, &totalCost, &inputTokens, &outputTokens, &avgResponseTime); err != nil {
		// 空表时 Scan 可能返回错误，返回零值。
		if err.Error() != "sql: no rows" {
			log.Warnf("查询统计摘要失败: %v", err)
		}
	}
	summary.TotalRequests = int(requestCount)
	summary.TotalCost = totalCost
	summary.InputTokens = inputTokens
	summary.OutputTokens = outputTokens
	summary.TotalTokens = inputTokens + outputTokens
	summary.AvgResponseTime = avgResponseTime
	// 消息统计。
	statisticsTime := "COALESCE(received_at, timestamp)"
	gdb.WithContext(ctx).Model(&db.Message{}).
		Where(statisticsTime+" >= ? AND "+statisticsTime+" <= ?", start, end).
		Count(&summary.TotalMessages)
	gdb.WithContext(ctx).Model(&db.Message{}).
		Where(statisticsTime+" >= ? AND "+statisticsTime+" <= ? AND reply_to IS NOT NULL", start, end).
		Count(&summary.TotalReplies)
	return &summary, nil
}

// ModelStat 是模型统计项，对应 Python 版 ModelStatistics。
type ModelStat struct {
	ModelName       string  `json:"model_name"`
	RequestCount    int     `json:"request_count"`
	TotalCost       float64 `json:"total_cost"`
	TotalTokens     int     `json:"total_tokens"`
	InputTokens     int     `json:"input_tokens"`
	OutputTokens    int     `json:"output_tokens"`
	AvgResponseTime float64 `json:"avg_response_time"`
}

// GetModelStats 获取模型统计，对应 Python 版 get_model_statistics。
func GetModelStats(ctx context.Context, start, end time.Time) ([]ModelStat, error) {
	gdb, err := db.Get()
	if err != nil {
		return nil, err
	}
	var stats []ModelStat
	err = gdb.WithContext(ctx).Model(&db.ModelUsage{}).
		Where("timestamp >= ? AND timestamp <= ?", start, end).
		Select("COALESCE(model_assign_name, model_name, 'unknown') as model_name, COUNT(*) as request_count, COALESCE(SUM(cost),0) as total_cost, COALESCE(SUM(prompt_tokens),0) as input_tokens, COALESCE(SUM(completion_tokens),0) as output_tokens, COALESCE(AVG(time_cost),0) as avg_response_time").
		Group("model_name").
		Order("request_count DESC").
		Limit(10).
		Scan(&stats).Error
	if err != nil {
		return nil, err
	}
	for i := range stats {
		stats[i].TotalTokens = stats[i].InputTokens + stats[i].OutputTokens
	}
	return stats, nil
}

// AggregationService 是统计聚合服务，对应 Python 版 statistics_aggregation_service。
type AggregationService struct{}

// NewAggregationService 创建聚合服务。
func NewAggregationService() *AggregationService { return &AggregationService{} }

// Refresh 增量刷新统计汇总表，对应 Python 版 refresh_statistics_aggregates。
func (a *AggregationService) Refresh(ctx context.Context) error {
	gdb, err := db.Get()
	if err != nil {
		return err
	}
	if err := aggregateMessages(gdb); err != nil {
		return fmt.Errorf("聚合消息失败: %w", err)
	}
	if err := aggregateToolRecords(gdb); err != nil {
		return fmt.Errorf("聚合工具记录失败: %w", err)
	}
	if err := aggregateModelUsage(gdb); err != nil {
		return fmt.Errorf("聚合模型用量失败: %w", err)
	}
	return nil
}

// aggregateMessages 聚合消息到小时桶。
func aggregateMessages(gdb *gorm.DB) error {
	// 简化实现：直接调用 upsert。
	sql := `INSERT INTO statistics_message_hourly (bucket_time, chat_id, chat_name, chat_type, message_count, latest_timestamp)
		SELECT
			datetime(strftime('%Y-%m-%d %H:00:00', COALESCE(received_at, timestamp))) AS bucket_time,
			CASE WHEN group_id IS NOT NULL AND group_id != '' THEN 'g' || group_id ELSE 'u' || user_id END AS chat_id,
			COALESCE(group_name, user_nickname, '') AS chat_name,
			CASE WHEN group_id IS NOT NULL AND group_id != '' THEN 'group' ELSE 'private' END AS chat_type,
			COUNT(*) AS message_count,
			MAX(COALESCE(received_at, timestamp)) AS latest_timestamp
		FROM mai_messages
		WHERE id > COALESCE((SELECT last_processed_id FROM statistics_aggregation_cursors WHERE source_name = 'messages'), 0)
		GROUP BY bucket_time, chat_id
		ON CONFLICT(bucket_time, chat_id) DO UPDATE SET
			message_count = statistics_message_hourly.message_count + excluded.message_count,
			latest_timestamp = MAX(statistics_message_hourly.latest_timestamp, excluded.latest_timestamp)`
	if err := gdb.Exec(sql).Error; err != nil {
		return err
	}
	// 更新游标。
	gdb.Exec(`INSERT INTO statistics_aggregation_cursors (source_name, last_processed_id, updated_at)
		VALUES ('messages', (SELECT COALESCE(MAX(id),0) FROM mai_messages), CURRENT_TIMESTAMP)
		ON CONFLICT(source_name) DO UPDATE SET last_processed_id = excluded.last_processed_id, updated_at = excluded.updated_at`)
	return nil
}

// aggregateToolRecords 聚合工具记录。
func aggregateToolRecords(gdb *gorm.DB) error {
	sql := `INSERT INTO statistics_tool_hourly (bucket_time, tool_name, call_count)
		SELECT datetime(strftime('%Y-%m-%d %H:00:00', timestamp)) AS bucket_time,
			COALESCE(tool_name, 'unknown') AS tool_name,
			COUNT(*) AS call_count
		FROM tool_records
		WHERE id > COALESCE((SELECT last_processed_id FROM statistics_aggregation_cursors WHERE source_name = 'tool_records'), 0)
		GROUP BY bucket_time, COALESCE(tool_name, 'unknown')
		ON CONFLICT(bucket_time, tool_name) DO UPDATE SET
			call_count = statistics_tool_hourly.call_count + excluded.call_count`
	if err := gdb.Exec(sql).Error; err != nil {
		return err
	}
	gdb.Exec(`INSERT INTO statistics_aggregation_cursors (source_name, last_processed_id, updated_at)
		VALUES ('tool_records', (SELECT COALESCE(MAX(id),0) FROM tool_records), CURRENT_TIMESTAMP)
		ON CONFLICT(source_name) DO UPDATE SET last_processed_id = excluded.last_processed_id, updated_at = excluded.updated_at`)
	return nil
}

// aggregateModelUsage 聚合模型用量。
func aggregateModelUsage(gdb *gorm.DB) error {
	sql := `INSERT INTO statistics_model_hourly (
			bucket_time, request_type, module_name, provider_name, model_name,
			request_count, prompt_tokens, completion_tokens, total_tokens, cost,
			time_cost_sum, time_cost_sq_sum
		)
		SELECT datetime(strftime('%Y-%m-%d %H:00:00', timestamp)) AS bucket_time,
			COALESCE(request_type, 'unknown') AS request_type,
			COALESCE(request_type, 'unknown') AS module_name,
			COALESCE(model_api_provider_name, 'unknown') AS provider_name,
			COALESCE(model_assign_name, model_name, 'unknown') AS model_name,
			COUNT(*) AS request_count,
			COALESCE(SUM(prompt_tokens), 0) AS prompt_tokens,
			COALESCE(SUM(completion_tokens), 0) AS completion_tokens,
			COALESCE(SUM(total_tokens), 0) AS total_tokens,
			COALESCE(SUM(cost), 0) AS cost,
			COALESCE(SUM(time_cost), 0) AS time_cost_sum,
			COALESCE(SUM(time_cost * time_cost), 0) AS time_cost_sq_sum
		FROM llm_usage
		WHERE id > COALESCE((SELECT last_processed_id FROM statistics_aggregation_cursors WHERE source_name = 'model_usage'), 0)
		GROUP BY bucket_time, COALESCE(request_type, 'unknown'), COALESCE(model_api_provider_name, 'unknown'), COALESCE(model_assign_name, model_name, 'unknown')
		ON CONFLICT(bucket_time, request_type, model_name, provider_name) DO UPDATE SET
			request_count = statistics_model_hourly.request_count + excluded.request_count,
			prompt_tokens = statistics_model_hourly.prompt_tokens + excluded.prompt_tokens,
			completion_tokens = statistics_model_hourly.completion_tokens + excluded.completion_tokens,
			total_tokens = statistics_model_hourly.total_tokens + excluded.total_tokens,
			cost = statistics_model_hourly.cost + excluded.cost,
			time_cost_sum = statistics_model_hourly.time_cost_sum + excluded.time_cost_sum,
			time_cost_sq_sum = statistics_model_hourly.time_cost_sq_sum + excluded.time_cost_sq_sum`
	if err := gdb.Exec(sql).Error; err != nil {
		return err
	}
	gdb.Exec(`INSERT INTO statistics_aggregation_cursors (source_name, last_processed_id, updated_at)
		VALUES ('model_usage', (SELECT COALESCE(MAX(id),0) FROM llm_usage), CURRENT_TIMESTAMP)
		ON CONFLICT(source_name) DO UPDATE SET last_processed_id = excluded.last_processed_id, updated_at = excluded.updated_at`)
	return nil
}
