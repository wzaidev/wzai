// 本文件对应 Python 版 src/common/remote.py：
// 心跳任务、统计上传任务与 HTTP 上报。Go 版复用 internal/common/async.Manager 调度两个周期任务。
package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/common/async"
	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/config"
)

// 与 Python 版 remote.py 对齐的常量。
var (
	// heartbeatInterval 对应 TelemetryHeartBeatTask.HEARTBEAT_INTERVAL = 600 秒。
	heartbeatInterval = 600 * time.Second
	// statsInterval 对应 TelemetryStatsUploadTask.STATS_UPLOAD_INTERVAL = 11451 秒。
	statsInterval = 11451 * time.Second
	// maxLookback 对应 MAX_LOOKBACK_SECONDS = 14 天。
	maxLookback = 14 * 24 * time.Hour
	// postTimeout 对应心跳请求 ClientTimeout(total=5)。
	postTimeout = 5 * time.Second
	// statsPostTimeout 对应统计请求 ClientTimeout(total=15)。
	statsPostTimeout = 15 * time.Second
)

// maxTelemetryResponseBytes 限制遥测响应体的读取上限，
// 避免异常服务端返回超大响应耗尽内存。
const maxTelemetryResponseBytes = 64 << 10

// 上报路径，对应 Python 版 /stat/client_heartbeat 与 /stat/client_statistics。
const (
	heartbeatPath = "/stat/client_heartbeat"
	statsPath     = "/stat/client_statistics"
)

// Deps 是遥测服务的外部依赖。
type Deps struct {
	// Endpoint 是遥测服务器基地址，例如 http://hyybuth.xyz:10058。
	Endpoint string
	// ClientUUID 是客户端 UUID（对应 local_storage 的 mmc_uuid）。
	ClientUUID string
	// MessageCounter 返回累计消息数。
	MessageCounter func() int64
	// SessionCounter 返回累计会话数。
	SessionCounter func() int64
	// Platforms 是当前接入平台列表。
	Platforms []PlatformInfo
	// Version 覆盖版本号（默认使用 config.ConfigVersion）。
	Version string
}

// Service 是遥测服务，对应 Python 版 TelemetryHeartBeatTask + TelemetryStatsUploadTask。
type Service struct {
	cfg    config.TelemetryConfig
	deps   Deps
	log    *logger.Logger
	client *http.Client
	start  time.Time

	mu           sync.RWMutex
	manager      *async.Manager
	lastStatsEnd time.Time
}

// New 创建遥测服务；是否真正上报由 cfg.Enable 决定。
func New(cfg config.TelemetryConfig, deps Deps) *Service {
	return &Service{
		cfg:    cfg,
		deps:   deps,
		log:    logger.Get("telemetry"),
		client: &http.Client{},
		start:  time.Now(),
	}
}

// Start 启动两个周期任务（未启用时为空操作）。
func (s *Service) Start(ctx context.Context) {
	if !s.cfg.Enable {
		s.log.Info("遥测未启用（telemetry.enable=false），不启动上报任务")
		return
	}
	// 整个创建过程持锁：避免并发 Start 重复创建任务管理器，
	// 也避免与并发 Stop 交叉导致任务注册到已关闭的管理器。
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.manager != nil {
		return
	}
	manager := async.NewManager()
	manager.Add(ctx, &heartbeatTask{svc: s})
	manager.Add(ctx, &statsTask{svc: s})
	s.manager = manager
	s.log.Infof("遥测已启动：心跳 %s / 统计 %s", heartbeatInterval, statsInterval)
}

// Stop 停止遥测任务。
func (s *Service) Stop(ctx context.Context) {
	s.mu.Lock()
	manager := s.manager
	s.manager = nil
	s.mu.Unlock()
	if manager != nil {
		manager.StopAll()
	}
}

// heartbeatTask 是心跳任务，对应 TelemetryHeartBeatTask。
type heartbeatTask struct{ svc *Service }

// Name 与 Python 版任务名保持一致。
func (t *heartbeatTask) Name() string { return "Telemetry Heart Beat Task" }

// Interval 返回心跳间隔。
func (t *heartbeatTask) Interval() time.Duration { return heartbeatInterval }

// Run 执行一次心跳；未启用时直接返回。
func (t *heartbeatTask) Run(ctx context.Context) error {
	if !t.svc.cfg.Enable {
		return nil
	}
	return t.svc.SendHeartbeat(ctx)
}

// statsTask 是统计上传任务，对应 TelemetryStatsUploadTask。
type statsTask struct{ svc *Service }

// Name 与 Python 版任务名保持一致。
func (t *statsTask) Name() string { return "Telemetry Stats Upload Task" }

// Interval 返回统计上传间隔。
func (t *statsTask) Interval() time.Duration { return statsInterval }

// Run 执行一次统计上传；未启用时直接返回。
func (t *statsTask) Run(ctx context.Context) error {
	if !t.svc.cfg.Enable {
		return nil
	}
	return t.svc.SendStats(ctx)
}

// SendHeartbeat 立即发送一次心跳（对应 TelemetryHeartBeatTask._send_heartbeat）。
func (s *Service) SendHeartbeat(ctx context.Context) error {
	return s.post(ctx, heartbeatPath, "HeartbeatClient", s.BuildHeartbeatPayload(), postTimeout)
}

// SendStats 立即发送一次统计（对应 TelemetryStatsUploadTask.run 的上报部分）。
func (s *Service) SendStats(ctx context.Context) error {
	payload := s.BuildStatsPayload()
	if err := s.post(ctx, statsPath, "TelemetryStatsClient", payload, statsPostTimeout); err != nil {
		return err
	}
	s.mu.Lock()
	s.lastStatsEnd = payload.Period.End
	s.mu.Unlock()
	return nil
}

// post 以 JSON 上报载荷；错误只记录并由调用方（任务）写入日志，不影响主流程。
func (s *Service) post(ctx context.Context, path, agent string, payload any, timeout time.Duration) error {
	endpoint := strings.TrimRight(strings.TrimSpace(s.deps.Endpoint), "/")
	if endpoint == "" {
		return errors.New("遥测端点未配置（deps.Endpoint 为空）")
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("序列化遥测载荷失败: %w", err)
	}
	requestCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(requestCtx, http.MethodPost, endpoint+path, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("构造遥测请求失败: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Client-UUID", s.clientUUID())
	request.Header.Set("User-Agent", fmt.Sprintf("%s/%s", agent, shortID(s.clientUUID())))
	response, err := s.client.Do(request)
	if err != nil {
		return fmt.Errorf("遥测请求失败: %w", err)
	}
	defer func() {
		// 限制读取的响应体大小，避免异常服务端返回超大响应耗尽内存。
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxTelemetryResponseBytes))
		_ = response.Body.Close()
	}()
	if response.StatusCode == http.StatusForbidden {
		// 对应 Python 版 403：UUID 无效或未注册。
		return errors.New("遥测上报被拒绝（403）：客户端 UUID 无效或未注册")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("遥测上报失败: HTTP %d", response.StatusCode)
	}
	s.log.Debugf("遥测上报成功: %s -> %d", path, response.StatusCode)
	return nil
}

// osType 映射操作系统名称，对应 Python 版 _get_sys_info。
func osType() string {
	switch runtime.GOOS {
	case "windows":
		return "Windows"
	case "linux":
		return "Linux"
	case "darwin":
		return "macOS"
	default:
		return "Unknown"
	}
}

// version 返回上报的版本号。
func (s *Service) version() string {
	if strings.TrimSpace(s.deps.Version) != "" {
		return s.deps.Version
	}
	return config.ConfigVersion
}

// clientUUID 返回客户端 UUID（未配置时使用 unknown）。
func (s *Service) clientUUID() string {
	if strings.TrimSpace(s.deps.ClientUUID) != "" {
		return s.deps.ClientUUID
	}
	return "unknown"
}

// counter 安全调用计数器函数。
//
// 采集回调 panic 时降级为 0，保证遥测采集失败不会影响调用方。
func counter(fn func() int64) (value int64) {
	if fn == nil {
		return 0
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			value = 0
		}
	}()
	return fn()
}

// shortID 返回 UUID 前 8 个字符，用于 User-Agent。
func shortID(value string) string {
	runes := []rune(value)
	if len(runes) <= 8 {
		return string(runes)
	}
	return string(runes[:8])
}
