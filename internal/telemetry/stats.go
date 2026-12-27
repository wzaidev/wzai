// 本文件对应 Python 版 src/services/telemetry_stats_service.py 的载荷构建职责。
// 与 Python 版不同：Go 版只上传计数器（运行秒数、消息数、会话数、版本、平台列表），
// 不含任何消息文本、模型用量明细或任务配置，避免隐私外泄。
package telemetry

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"
)

// HeartbeatPayload 是心跳载荷，对应 Python 版 _send_heartbeat 的请求体。
type HeartbeatPayload struct {
	OsType        string         `json:"os_type"`
	Version       string         `json:"version"`
	UptimeSeconds int64          `json:"uptime_seconds"`
	Platforms     []PlatformInfo `json:"platforms"`
}

// ClientInfo 是上报的客户端信息。
type ClientInfo struct {
	OsType  string `json:"os_type"`
	Version string `json:"version"`
}

// Period 是统计周期（对应 Python 版 payload.period）。
type Period struct {
	Start     time.Time `json:"start"`
	End       time.Time `json:"end"`
	Seconds   int64     `json:"seconds"`
	Truncated bool      `json:"truncated"`
}

// StatsPayload 是统计上传载荷（schema_version 与 Python 版一致为 2）。
type StatsPayload struct {
	SchemaVersion int            `json:"schema_version"`
	UploadID      string         `json:"upload_id"`
	Client        ClientInfo     `json:"client"`
	Period        Period         `json:"period"`
	UptimeSeconds int64          `json:"uptime_seconds"`
	MessageCount  int64          `json:"message_count"`
	SessionCount  int64          `json:"session_count"`
	Platforms     []PlatformInfo `json:"platforms"`
}

// BuildHeartbeatPayload 构建心跳载荷。
func (s *Service) BuildHeartbeatPayload() HeartbeatPayload {
	return HeartbeatPayload{
		OsType:        osType(),
		Version:       s.version(),
		UptimeSeconds: s.uptimeSeconds(),
		Platforms:     s.Platforms(),
	}
}

// BuildStatsPayload 构建统计载荷：只包含计数器与固定元信息。
func (s *Service) BuildStatsPayload() StatsPayload {
	end := time.Now()
	s.mu.RLock()
	start := s.lastStatsEnd
	s.mu.RUnlock()
	if start.IsZero() {
		start = s.start
	}
	start, truncated := clampPeriodStart(start, end, maxLookback)
	return StatsPayload{
		SchemaVersion: 2,
		UploadID:      buildUploadID(s.clientUUID(), start, end),
		Client:        ClientInfo{OsType: osType(), Version: s.version()},
		Period: Period{
			Start:     start,
			End:       end,
			Seconds:   int64(end.Sub(start).Seconds()),
			Truncated: truncated,
		},
		UptimeSeconds: s.uptimeSeconds(),
		MessageCount:  counter(s.deps.MessageCounter),
		SessionCount:  counter(s.deps.SessionCounter),
		Platforms:     s.Platforms(),
	}
}

// uptimeSeconds 返回进程运行秒数（不小于 0）。
func (s *Service) uptimeSeconds() int64 {
	seconds := int64(time.Since(s.start).Seconds())
	if seconds < 0 {
		return 0
	}
	return seconds
}

// buildUploadID 生成幂等上传 ID，对应 Python 版 _build_upload_id。
func buildUploadID(clientUUID string, start, end time.Time) string {
	raw := fmt.Sprintf("%s:%s:%s", clientUUID, start.Format(time.RFC3339Nano), end.Format(time.RFC3339Nano))
	digest := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(digest[:])
}

// clampPeriodStart 限制统计回看窗口，对应 Python 版 clamp_period_start。
func clampPeriodStart(requested, periodEnd time.Time, maxLookback time.Duration) (time.Time, bool) {
	minimum := periodEnd.Add(-maxLookback)
	if requested.Before(minimum) {
		return minimum, true
	}
	return requested, false
}
