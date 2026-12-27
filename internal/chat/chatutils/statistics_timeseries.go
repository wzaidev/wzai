package chatutils

import (
	"math"
	"time"
)

// StatisticsUsageRecord 是统计图表使用的一条模型用量记录。
//
// 对应 Python statistics_service.StatisticsUsageRow 的字段子集。
type StatisticsUsageRecord struct {
	Timestamp        time.Time
	Cost             float64
	PromptTokens     int
	CompletionTokens int
	ModelAssignName  string
	ModelName        string
	RequestType      string
}

// StatisticsMessageRow 是统计图表使用的一条消息记录。
//
// 对应 Python statistics_service.StatisticsMessageRow 的字段子集。
type StatisticsMessageRow struct {
	StatisticsTime time.Time
	Platform       string
	UserID         string
	UserNickname   string
	GroupID        string
	GroupName      string
}

// OnlineInterval 是在线时间区间。
type OnlineInterval struct {
	Start time.Time
	End   time.Time
}

// TimeSeriesWindows 是一次统计的时间桶定义。
type TimeSeriesWindows struct {
	start           time.Time
	hours           int
	intervalMinutes int
	size            int
	seconds         int
	startTimestamp  float64
}

func newTimeSeriesWindow(start time.Time, hours, intervalMinutes int) TimeSeriesWindows {
	size := hours*60/intervalMinutes + 1
	return TimeSeriesWindows{
		start:           start,
		hours:           hours,
		intervalMinutes: intervalMinutes,
		size:            size,
		seconds:         intervalMinutes * 60,
		startTimestamp:  float64(start.UnixNano()) / 1e9,
	}
}

func (w TimeSeriesWindows) index(elapsedSeconds float64) int {
	return int(math.Floor(elapsedSeconds / float64(w.seconds)))
}

func (w TimeSeriesWindows) labels(format string) []string {
	out := make([]string, 0, w.size)
	for i := 0; i < w.size; i++ {
		out = append(out, w.start.Add(time.Duration(i*w.intervalMinutes)*time.Minute).Format(format))
	}
	return out
}

type chartSeries struct {
	window   TimeSeriesWindows
	costs    []float64
	byModel  map[string][]float64
	byModule map[string][]float64
	byChat   map[string][]int
}

func newChartSeries(w TimeSeriesWindows) *chartSeries {
	return &chartSeries{
		window:   w,
		costs:    make([]float64, w.size),
		byModel:  make(map[string][]float64),
		byModule: make(map[string][]float64),
		byChat:   make(map[string][]int),
	}
}

func (c *chartSeries) result() map[string]any {
	return map[string]any{
		"time_labels":     c.window.labels("15:04"),
		"total_cost_data": c.costs,
		"cost_by_model":   c.byModel,
		"cost_by_module":  c.byModule,
		"message_by_chat": c.byChat,
	}
}

type metricsSeries struct {
	window      TimeSeriesWindows
	costs       []float64
	tokens      []int
	messages    []int
	replies     []int
	onlineHours []float64
}

func newMetricsSeries(w TimeSeriesWindows) *metricsSeries {
	return &metricsSeries{
		window:      w,
		costs:       make([]float64, w.size),
		tokens:      make([]int, w.size),
		messages:    make([]int, w.size),
		replies:     make([]int, w.size),
		onlineHours: make([]float64, w.size),
	}
}

func (m *metricsSeries) result() map[string]any {
	format := "01-02"
	if m.window.intervalMinutes == 60 {
		format = "15:04"
	}
	costPer100Messages := make([]float64, m.window.size)
	costPerHour := make([]float64, m.window.size)
	tokensPerHour := make([]float64, m.window.size)
	costPer100Replies := make([]float64, m.window.size)
	for i := 0; i < m.window.size; i++ {
		if m.messages[i] > 0 {
			costPer100Messages[i] = m.costs[i] / float64(m.messages[i]) * 100
		}
		if m.onlineHours[i] > 0 {
			costPerHour[i] = m.costs[i] / m.onlineHours[i]
			tokensPerHour[i] = float64(m.tokens[i]) / m.onlineHours[i]
		}
		if m.replies[i] > 0 {
			costPer100Replies[i] = m.costs[i] / float64(m.replies[i]) * 100
		}
	}
	return map[string]any{
		"time_labels":           m.window.labels(format),
		"cost_per_100_messages": costPer100Messages,
		"cost_per_hour":         costPerHour,
		"tokens_per_hour":       tokensPerHour,
		"cost_per_100_replies":  costPer100Replies,
	}
}

// CollectTimeSeries 一次遍历生成报表图表和指标趋势。
//
// 对应 Python：statistics_timeseries.collect_time_series。
// 图表窗口：6/12/24/48 小时，分别按 10/15/15/30 分钟分桶；
// 趋势窗口：24 小时按小时、7 天与 30 天按天分桶。
func CollectTimeSeries(
	now time.Time,
	chartNow time.Time,
	usage []StatisticsUsageRecord,
	messages []StatisticsMessageRow,
	onlineIntervals []OnlineInterval,
	isBotSelf func(platform, userID string) bool,
) (map[string]map[string]any, map[string]map[string]any) {
	charts := map[string]*chartSeries{
		"6h":  newChartSeries(newTimeSeriesWindow(chartNow.Add(-6*time.Hour), 6, 10)),
		"12h": newChartSeries(newTimeSeriesWindow(chartNow.Add(-12*time.Hour), 12, 15)),
		"24h": newChartSeries(newTimeSeriesWindow(chartNow.Add(-24*time.Hour), 24, 15)),
		"48h": newChartSeries(newTimeSeriesWindow(chartNow.Add(-48*time.Hour), 48, 30)),
	}
	metrics := map[string]*metricsSeries{
		"24h": newMetricsSeries(newTimeSeriesWindow(now.Add(-24*time.Hour), 24, 60)),
		"7d":  newMetricsSeries(newTimeSeriesWindow(now.Add(-168*time.Hour), 168, 1440)),
		"30d": newMetricsSeries(newTimeSeriesWindow(now.Add(-720*time.Hour), 720, 1440)),
	}

	for _, record := range usage {
		cost := record.Cost
		tokens := record.PromptTokens + record.CompletionTokens
		model := record.ModelAssignName
		if model == "" {
			model = record.ModelName
		}
		if model == "" {
			model = "unknown"
		}
		requestType := record.RequestType
		if requestType == "" {
			requestType = "unknown"
		}
		module := requestType
		if idx := indexByte(requestType, '.'); idx >= 0 {
			module = requestType[:idx]
		}

		for _, chart := range charts {
			elapsed := float64(record.Timestamp.UnixNano())/1e9 - chart.window.startTimestamp
			index := chart.window.index(elapsed)
			if index < 0 || index >= chart.window.size {
				continue
			}
			chart.costs[index] += cost
			for _, item := range []struct {
				breakdown map[string][]float64
				name      string
			}{
				{chart.byModel, model},
				{chart.byModule, module},
			} {
				if _, ok := item.breakdown[item.name]; !ok {
					item.breakdown[item.name] = make([]float64, chart.window.size)
				}
				item.breakdown[item.name][index] += cost
			}
		}

		for _, series := range metrics {
			elapsed := float64(record.Timestamp.UnixNano())/1e9 - series.window.startTimestamp
			index := series.window.index(elapsed)
			if index < 0 || index >= series.window.size {
				continue
			}
			series.costs[index] += cost
			series.tokens[index] += tokens
		}
	}

	for _, message := range messages {
		timestamp := float64(message.StatisticsTime.UnixNano()) / 1e9
		chatName := ""
		if message.GroupID != "" {
			chatName = message.GroupName
			if chatName == "" {
				chatName = "群" + message.GroupID
			}
		} else if message.UserID != "" {
			chatName = message.UserNickname
			if chatName == "" {
				chatName = "用户" + message.UserID
			}
		}
		if chatName != "" {
			for _, chart := range charts {
				index := chart.window.index(timestamp - chart.window.startTimestamp)
				if index < 0 || index >= chart.window.size {
					continue
				}
				if _, ok := chart.byChat[chatName]; !ok {
					chart.byChat[chatName] = make([]int, chart.window.size)
				}
				chart.byChat[chatName][index]++
			}
		}

		// 趋势仍按机器人发送的消息计回复数。
		reply := false
		replyResolved := false
		for _, series := range metrics {
			index := series.window.index(timestamp - series.window.startTimestamp)
			if index < 0 || index >= series.window.size {
				continue
			}
			series.messages[index]++
			if !replyResolved {
				if isBotSelf != nil {
					reply = isBotSelf(message.Platform, message.UserID)
				}
				replyResolved = true
			}
			if reply {
				series.replies[index]++
			}
		}
	}

	for _, interval := range onlineIntervals {
		for _, series := range metrics {
			step := time.Duration(series.window.intervalMinutes) * time.Minute
			for index := 0; index < series.window.size; index++ {
				bucketStart := series.window.start.Add(time.Duration(index) * step)
				overlapStart := interval.Start
				if bucketStart.After(overlapStart) {
					overlapStart = bucketStart
				}
				bucketEnd := bucketStart.Add(step)
				overlapEnd := interval.End
				if bucketEnd.Before(overlapEnd) {
					overlapEnd = bucketEnd
				}
				if overlapEnd.After(overlapStart) {
					series.onlineHours[index] += overlapEnd.Sub(overlapStart).Seconds() / 3600.0
				}
			}
		}
	}

	chartResult := make(map[string]map[string]any, len(charts))
	for key, chart := range charts {
		chartResult[key] = chart.result()
	}
	metricsResult := make(map[string]map[string]any, len(metrics))
	for key, series := range metrics {
		metricsResult[key] = series.result()
	}
	return chartResult, metricsResult
}

func indexByte(s string, b byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == b {
			return i
		}
	}
	return -1
}
