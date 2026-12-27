// 本文件是遥测包的加固回归测试，覆盖：
//   - 平台列表数量与字段长度上限（载荷不能无界增长）；
//   - 采集回调 panic 时不影响调用方；
//   - 远程上报的超时与响应体读取上限；
//   - 并发启动只创建一个任务管理器；
//   - 上报失败不会推进统计游标。
package telemetry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
)

// TestPlatformsAreBounded 验证平台列表数量与字段长度都有上限。
func TestPlatformsAreBounded(t *testing.T) {
	platforms := make([]PlatformInfo, 0, maxPlatforms*4)
	for i := 0; i < maxPlatforms*4; i++ {
		platforms = append(platforms, PlatformInfo{
			Platform: "platform-" + strings.Repeat("x", maxPlatformFieldLength*2),
			Protocol: "protocol",
		})
	}
	service := New(config.TelemetryConfig{Enable: true}, Deps{Platforms: platforms})

	result := service.Platforms()
	require.Len(t, result, maxPlatforms, "平台数量必须被截断")
	for _, item := range result {
		assert.LessOrEqual(t, len(item.Platform), maxPlatformFieldLength, "平台名长度必须受限")
		assert.LessOrEqual(t, len(item.Protocol), maxPlatformFieldLength, "协议名长度必须受限")
	}
}

// TestPlatformsEmptyIsEmptySlice 验证未配置平台时返回空切片而不是 nil。
func TestPlatformsEmptyIsEmptySlice(t *testing.T) {
	service := New(config.TelemetryConfig{Enable: true}, Deps{})
	result := service.Platforms()
	require.NotNil(t, result)
	assert.Empty(t, result)
}

// TestCounterRecoversFromPanic 验证采集回调 panic 时降级为 0 且不影响调用方。
func TestCounterRecoversFromPanic(t *testing.T) {
	assert.Equal(t, int64(0), counter(nil))
	assert.Equal(t, int64(7), counter(func() int64 { return 7 }))
	assert.NotPanics(t, func() {
		assert.Equal(t, int64(0), counter(func() int64 { panic("采集失败") }))
	})
}

// TestBuildStatsPayloadSurvivesCounterPanic 验证统计载荷构建不会因采集异常而失败。
func TestBuildStatsPayloadSurvivesCounterPanic(t *testing.T) {
	service := New(config.TelemetryConfig{Enable: true}, Deps{
		MessageCounter: func() int64 { panic("boom") },
		SessionCounter: func() int64 { panic("boom") },
	})

	require.NotPanics(t, func() {
		payload := service.BuildStatsPayload()
		assert.Equal(t, int64(0), payload.MessageCount)
		assert.Equal(t, int64(0), payload.SessionCount)
	})
}

// TestSendHeartbeatHonoursTimeout 验证远程上报受超时约束。
func TestSendHeartbeatHonoursTimeout(t *testing.T) {
	previous := postTimeout
	postTimeout = 200 * time.Millisecond
	t.Cleanup(func() { postTimeout = previous })

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(time.Second)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	service := newTestService(server.URL)
	start := time.Now()
	err := service.SendHeartbeat(context.Background())
	elapsed := time.Since(start)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, elapsed, 900*time.Millisecond, "上报必须在超时后立刻返回")
}

// TestSendHeartbeatIgnoresOversizedResponse 验证超大响应体不会耗尽内存且不影响上报结果。
func TestSendHeartbeatIgnoresOversizedResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		chunk := strings.Repeat("x", 64*1024)
		for i := 0; i < 64; i++ {
			if _, err := w.Write([]byte(chunk)); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	service := newTestService(server.URL)
	require.NoError(t, service.SendHeartbeat(context.Background()))
}

// TestConcurrentStartCreatesSingleManager 验证并发启动只会创建一个任务管理器。
func TestConcurrentStartCreatesSingleManager(t *testing.T) {
	service := newTestService("http://127.0.0.1:1")

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			service.Start(context.Background())
		}()
	}
	wg.Wait()

	service.mu.RLock()
	manager := service.manager
	service.mu.RUnlock()
	require.NotNil(t, manager)
	assert.Equal(t, 2, manager.Count(), "并发启动不应重复注册任务")
}

// TestSendStatsFailureKeepsCursor 验证上报失败时统计游标不推进。
func TestSendStatsFailureKeepsCursor(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	service := newTestService(server.URL)
	require.Error(t, service.SendStats(context.Background()))

	service.mu.RLock()
	cursor := service.lastStatsEnd
	service.mu.RUnlock()
	assert.True(t, cursor.IsZero(), "上报失败时统计游标不应推进")
}

// TestSendHeartbeatWithoutEndpointFails 验证未配置端点时不会向未知地址发送数据。
func TestSendHeartbeatWithoutEndpointFails(t *testing.T) {
	service := New(config.TelemetryConfig{Enable: true}, Deps{})
	err := service.SendHeartbeat(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "端点")
}
