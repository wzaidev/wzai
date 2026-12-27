// 本文件覆盖遥测载荷构建与心跳上报：只允许计数器字段，且心跳可对 httptest.Server 发送。
package telemetry

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
)

// newTestService 构造带固定计数器的遥测服务。
func newTestService(endpoint string) *Service {
	return New(config.TelemetryConfig{Enable: true}, Deps{
		Endpoint:       endpoint,
		ClientUUID:     "0123456789abcdef",
		MessageCounter: func() int64 { return 42 },
		SessionCounter: func() int64 { return 7 },
		Platforms:      []PlatformInfo{{Platform: "qq", Protocol: "napcat"}},
	})
}

// decode 把载荷转成通用 map，便于断言字段集合。
func decode(t *testing.T, payload any) map[string]any {
	t.Helper()
	data, err := json.Marshal(payload)
	require.NoError(t, err)
	var result map[string]any
	require.NoError(t, json.Unmarshal(data, &result))
	return result
}

// assertNoMessageText 递归检查载荷：不允许出现疑似消息文本的字段或长自由文本。
func assertNoMessageText(t *testing.T, value any) {
	t.Helper()
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			lower := strings.ToLower(key)
			for _, forbidden := range []string{"text", "content", "raw", "body", "message_body", "prompt", "completion"} {
				if strings.Contains(lower, forbidden) {
					t.Errorf("遥测载荷出现疑似消息文本字段: %s", key)
				}
			}
			assertNoMessageText(t, child)
		}
	case []any:
		for _, child := range typed {
			assertNoMessageText(t, child)
		}
	case string:
		require.LessOrEqual(t, len(typed), 128, "遥测载荷中的字符串过长，疑似消息内容: %q", typed)
	}
}

// TestBuildHeartbeatPayloadFields 验证心跳载荷字段只有计数器类字段。
func TestBuildHeartbeatPayloadFields(t *testing.T) {
	service := newTestService("http://127.0.0.1:1")
	payload := service.BuildHeartbeatPayload()
	fields := decode(t, payload)
	require.Len(t, fields, 4)
	for _, key := range []string{"os_type", "version", "uptime_seconds", "platforms"} {
		_, ok := fields[key]
		require.True(t, ok, key)
	}
	require.Equal(t, config.ConfigVersion, fields["version"])
	require.Equal(t, []any{map[string]any{"platform": "qq", "protocol": "napcat"}}, fields["platforms"])
	assertNoMessageText(t, fields)
}

// TestBuildStatsPayloadFields 验证统计载荷只包含计数器与固定元信息。
func TestBuildStatsPayloadFields(t *testing.T) {
	service := newTestService("http://127.0.0.1:1")
	payload := service.BuildStatsPayload()
	fields := decode(t, payload)

	allowed := map[string]struct{}{
		"schema_version": {}, "upload_id": {}, "client": {}, "period": {},
		"uptime_seconds": {}, "message_count": {}, "session_count": {}, "platforms": {},
	}
	for key := range fields {
		_, ok := allowed[key]
		require.True(t, ok, "统计载荷出现未预期字段: %s", key)
	}
	require.Equal(t, float64(2), fields["schema_version"])
	require.Equal(t, float64(42), fields["message_count"])
	require.Equal(t, float64(7), fields["session_count"])
	require.Len(t, fields["upload_id"], 64)
	assertNoMessageText(t, fields)
}

// TestSendHeartbeatAgainstServer 验证心跳可发送到 httptest.Server 并带上 Client-UUID。
func TestSendHeartbeatAgainstServer(t *testing.T) {
	var gotPath, gotUUID string
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotUUID = r.Header.Get("Client-UUID")
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	service := newTestService(server.URL)
	require.NoError(t, service.SendHeartbeat(context.Background()))
	require.Equal(t, heartbeatPath, gotPath)
	require.Equal(t, "0123456789abcdef", gotUUID)

	var body map[string]any
	require.NoError(t, json.Unmarshal(gotBody, &body))
	require.Contains(t, body, "os_type")
	require.Contains(t, body, "uptime_seconds")
	require.NotContains(t, body, "message_count", "心跳不包含统计计数")
}

// TestSendStatsAgainstServer 验证统计上报路径、载荷与游标推进。
func TestSendStatsAgainstServer(t *testing.T) {
	var gotPath string
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	service := newTestService(server.URL)
	require.NoError(t, service.SendStats(context.Background()))
	require.Equal(t, statsPath, gotPath)

	var body map[string]any
	require.NoError(t, json.Unmarshal(gotBody, &body))
	require.Equal(t, float64(42), body["message_count"])
	require.Equal(t, float64(7), body["session_count"])

	service.mu.RLock()
	cursor := service.lastStatsEnd
	service.mu.RUnlock()
	require.False(t, cursor.IsZero(), "成功上报后应推进统计游标")
}

// TestSendReportsHTTPError 验证非 2xx 返回错误（由任务记录日志）。
func TestSendReportsHTTPError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	service := newTestService(server.URL)
	require.Error(t, service.SendHeartbeat(context.Background()))

	forbidden := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer forbidden.Close()
	service = newTestService(forbidden.URL)
	err := service.SendHeartbeat(context.Background())
	require.Error(t, err)
	require.Contains(t, err.Error(), "403")
}

// TestStartRegistersTwoTasks 验证启用时注册两个任务、未启用时不注册。
func TestStartRegistersTwoTasks(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	service := newTestService("http://127.0.0.1:1")
	service.Start(ctx)
	service.mu.RLock()
	manager := service.manager
	service.mu.RUnlock()
	require.NotNil(t, manager)
	require.Equal(t, 2, manager.Count())

	service.Stop(ctx)
	require.Zero(t, manager.Count())

	disabled := New(config.TelemetryConfig{Enable: false}, Deps{Endpoint: "http://127.0.0.1:1"})
	disabled.Start(ctx)
	require.Nil(t, disabled.manager)
}

// TestClampPeriodStart 验证统计回看窗口被限制为 14 天。
func TestClampPeriodStart(t *testing.T) {
	end := time.Now()
	start, truncated := clampPeriodStart(end.Add(-30*24*time.Hour), end, maxLookback)
	require.True(t, truncated)
	require.WithinDuration(t, end.Add(-maxLookback), start, time.Second)

	requested := end.Add(-time.Hour)
	start, truncated = clampPeriodStart(requested, end, maxLookback)
	require.False(t, truncated)
	require.Equal(t, requested, start)
}
