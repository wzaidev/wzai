// Package telemetry 提供遥测心跳与统计上传的接口定义。
//
// 对应 Python 版：
//   - src/services/telemetry_platform_service.py  采集接入类型
//   - src/services/telemetry_stats_service.py      构建统计上传载荷
package telemetry

import (
	"context"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/db"
)

// 日志器。
var log = logger.Get("telemetry")

// AdapterInfo 是一个接入适配器的信息。
type AdapterInfo struct {
	Platform string `json:"platform"`
	Protocol string `json:"protocol"`
}

// CollectAdapters 采集当前注册的接入适配器。
// 对应 Python 版 collect_telemetry_adapters。
// Go 版返回空列表，实际采集由 platformio 层实现。
func CollectAdapters(ctx context.Context) []AdapterInfo {
	return nil
}

// StatsPayload 是遥测统计上传载荷，对应 Python 版 build_telemetry_stats_payload。
type StatsPayload struct {
	SchemaVersion int       `json:"schema_version"`
	PeriodStart   time.Time `json:"period_start"`
	PeriodEnd     time.Time `json:"period_end"`
	Seconds       int       `json:"seconds"`
}

// BuildStatsPayload 构建统计上传载荷。
func BuildStatsPayload(ctx context.Context, periodStart, periodEnd time.Time) *StatsPayload {
	return &StatsPayload{
		SchemaVersion: 2,
		PeriodStart:   periodStart,
		PeriodEnd:     periodEnd,
		Seconds:       int(periodEnd.Sub(periodStart).Seconds()),
	}
}

// CollectOnlineTimeSince 获取指定时间后的在线区间。
//
// 查询条件是「结束时间 >= since」，所以会取到**跨越** since 的区间
// （比如 10:00 开始、11:00 结束，而 since = 10:30）。
// 这类区间必须把起点裁剪到 since，否则统计出来的在线时长会把
// since 之前的时间也算进去，累计值会偏大。
func CollectOnlineTimeSince(ctx context.Context, since time.Time) ([][2]time.Time, error) {
	gdb, err := db.Get()
	if err != nil {
		return nil, err
	}
	var records []db.OnlineTime
	if err := gdb.WithContext(ctx).Where("end_timestamp >= ?", since).Find(&records).Error; err != nil {
		return nil, err
	}
	out := make([][2]time.Time, 0, len(records))
	for _, r := range records {
		start := r.StartTimestamp
		if start.Before(since) {
			start = since
		}
		if !r.EndTimestamp.After(start) {
			// 区间完全落在 since 之前（理论上已被查询条件排除），跳过。
			continue
		}
		out = append(out, [2]time.Time{start, r.EndTimestamp})
	}
	return out, nil
}
