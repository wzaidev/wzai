// Package drivers 提供平台 IO 的具体驱动实现。
//
// 对应 Python：src/platform_io/drivers/*：
//   - LegacyDriver：通过 WebSocket 连接 maim_message 兼容适配器（旧协议）；
//   - PluginDriver：插件提供的进程内回调驱动（新协议）。
package drivers

import (
	"context"
	"fmt"
	"sync"
	"time"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/platformio"
)

// LegacyConfig 是 LegacyDriver 的连接配置。
type LegacyConfig struct {
	// Host 是适配器 WebSocket 服务地址（不含协议）。
	Host string
	// Port 是适配器 WebSocket 服务端口。
	Port int
	// Token 是鉴权 token（maim_message 的 ?token= 查询参数）。
	Token string
	// UseTLS 是否使用 wss。
	UseTLS bool
	// Platform 是该驱动所属平台名。
	Platform string
	// AccountID 是机器人账号 ID（self_id）。
	AccountID string
	// ReconnectInitial / ReconnectMax 是重连退避区间。
	ReconnectInitial time.Duration
	ReconnectMax     time.Duration
}

// LegacyDriver 通过 WebSocket 连接外部适配器收发消息。
//
// 对应 Python：drivers/legacy_driver.py。
// 入站：接收 maim_message JSON → 转 datamodel.SessionMessage → 回调 OnMessage。
// 出站：把组件序列化为 maim_message JSON 发送。
type LegacyDriver struct {
	cfg LegacyConfig
	log *logger.Logger

	mu        sync.Mutex
	conn      *wsConn
	healthy   bool
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	OnMessage func(ctx context.Context, msg *datamodel.SessionMessage)
}

// NewLegacyDriver 创建旧协议驱动。
func NewLegacyDriver(cfg LegacyConfig) *LegacyDriver {
	if cfg.ReconnectInitial <= 0 {
		cfg.ReconnectInitial = time.Second
	}
	if cfg.ReconnectMax <= 0 {
		cfg.ReconnectMax = 30 * time.Second
	}
	return &LegacyDriver{cfg: cfg, log: logger.Get("legacy_driver")}
}

// Descriptor 返回驱动描述。
func (d *LegacyDriver) Descriptor() platformio.DriverDescriptor {
	accountID := d.cfg.AccountID
	scope := ""
	return platformio.MustRouteKeyDesc(d.cfg.Platform, &accountID, &scope, platformio.DriverKindLegacy, "legacy:"+d.cfg.Platform)
}

// Healthy 返回连接是否可用。
func (d *LegacyDriver) Healthy() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.healthy
}

// Start 建立连接并进入接收循环（自动重连）。
func (d *LegacyDriver) Start(ctx context.Context) error {
	runCtx, cancel := context.WithCancel(ctx)
	d.mu.Lock()
	if d.cancel != nil {
		d.mu.Unlock()
		cancel()
		return nil
	}
	d.cancel = cancel
	d.mu.Unlock()

	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		backoff := d.cfg.ReconnectInitial
		for {
			if runCtx.Err() != nil {
				return
			}
			if err := d.connectAndServe(runCtx); err != nil && runCtx.Err() == nil {
				d.log.Warnf("适配器连接断开，%s 后重连: %v", backoff, err)
			}
			select {
			case <-runCtx.Done():
				return
			case <-time.After(backoff):
			}
			backoff *= 2
			if backoff > d.cfg.ReconnectMax {
				backoff = d.cfg.ReconnectMax
			}
		}
	}()
	return nil
}

// Stop 关闭连接并退出接收循环。
func (d *LegacyDriver) Stop(_ context.Context) error {
	d.mu.Lock()
	cancel := d.cancel
	d.cancel = nil
	conn := d.conn
	d.conn = nil
	d.healthy = false
	d.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if conn != nil {
		conn.Close()
	}
	d.wg.Wait()
	return nil
}

// SendOutbound 发送一条出站消息。
//
// 失败时返回**结构化**的投递错误（contracts.DeliveryError）：
//   - 没有连接 ⇒ 请求根本没发出去 ⇒ 确定未送达（可换绑定重发）；
//   - 写入失败 ⇒ 帧没完整交给适配器 ⇒ 确定未送达。
func (d *LegacyDriver) SendOutbound(_ context.Context, sessionID string, components []datamodel.Component, opts platformio.OutboundOptions) (string, error) {
	d.mu.Lock()
	conn := d.conn
	d.mu.Unlock()
	if conn == nil {
		return "", driverDeliveryError(
			driverOutcomeNotSent("适配器未连接，无法发送", true),
			fmtErrf("适配器未连接，无法发送到 %s", sessionID),
		)
	}
	payload := buildOutboundPayload(sessionID, components, opts)
	externalID, err := conn.WriteJSON(payload)
	if err != nil {
		return "", driverDeliveryError(
			driverOutcomeNotSent("向适配器写入消息失败", true),
			err,
		)
	}
	return externalID, nil
}

// connectAndServe 建立一次连接并消费消息直到断开。
func (d *LegacyDriver) connectAndServe(ctx context.Context) error {
	scheme := "ws"
	if d.cfg.UseTLS {
		scheme = "wss"
	}
	url := fmt.Sprintf("%s://%s:%d/ws?token=%s", scheme, d.cfg.Host, d.cfg.Port, d.cfg.Token)
	conn, err := dialWebSocket(ctx, url)
	if err != nil {
		return err
	}
	d.mu.Lock()
	d.conn = conn
	d.healthy = true
	d.mu.Unlock()
	d.log.Infof("已连接适配器: %s:%d (platform=%s)", d.cfg.Host, d.cfg.Port, d.cfg.Platform)

	defer func() {
		conn.Close()
		d.mu.Lock()
		d.conn = nil
		d.healthy = false
		d.mu.Unlock()
	}()

	return readLoop(ctx, conn, func(payload []byte) {
		msg, err := parseInboundPayload(payload, d.cfg.Platform)
		if err != nil {
			d.log.Warnf("解析适配器消息失败: %v", err)
			return
		}
		if d.OnMessage != nil {
			d.OnMessage(ctx, msg)
		}
	})
}
