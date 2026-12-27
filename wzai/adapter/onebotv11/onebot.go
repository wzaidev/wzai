// Package adapteronebot provides the OneBot v11 adapter — a port of
// mioku-adapter-onebotv11 with both forward (client) and reverse (server)
// WebSocket transports.
package adapteronebot

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/wzai/wzai/core"
)

// Protocol names accepted in instance config.
const (
	ProtocolWS        = "ws"         // forward: wzai dials the OneBot implementation
	ProtocolWSReverse = "ws-reverse" // reverse: the OneBot implementation dials wzai
)

// InstanceConfig is one OneBot instance from config.
type InstanceConfig struct {
	Name                 string            `json:"name"`
	Protocol             string            `json:"protocol"`
	Host                 string            `json:"host"`
	Port                 int               `json:"port"`
	Path                 string            `json:"path,omitempty"`
	Token                string            `json:"token"`
	Reconnect            bool              `json:"reconnect"`
	ReconnectInterval    int               `json:"reconnect_interval"` // ms
	MaxReconnectAttempts int               `json:"max_reconnect_attempts"`
	Headers              map[string]string `json:"headers,omitempty"`
}

func init() {
	core.RegisterAdapter(core.AdapterDefinition{
		Name:       "onebotv11",
		Version:    "1.1.0",
		APIVersion: 1,
		Schema: &core.AdapterSchema{
			InstanceDefault: map[string]any{
				"protocol":           ProtocolWS,
				"host":               "127.0.0.1",
				"port":               3001,
				"reconnect":          true,
				"reconnect_interval": 3000,
			},
			InstanceFields: []core.AdapterField{
				{Key: "protocol", Label: "协议", Type: "select", Options: []string{ProtocolWS, ProtocolWSReverse}, Default: ProtocolWS,
					Description: "ws = 主动连接 OneBot 实现；ws-reverse = 由 OneBot 实现反向连接到本程序"},
				{Key: "host", Label: "主机", Type: "text", Required: true, Placeholder: "127.0.0.1",
					Description: "ws 模式下是 OneBot 实现地址；ws-reverse 模式下是本程序监听地址"},
				{Key: "port", Label: "端口", Type: "number", Required: true, Default: 3001},
				{Key: "path", Label: "路径", Type: "text", Description: "ws-reverse 监听路径，默认 /"},
				{Key: "token", Label: "Token", Type: "secret", Description: "OneBot 实现的 access-token，可为空"},
				{Key: "reconnect", Label: "自动重连", Type: "switch", Default: true},
				{Key: "reconnect_interval", Label: "重连间隔 (毫秒)", Type: "number", Default: 3000},
				{Key: "max_reconnect_attempts", Label: "最大重连次数", Type: "number", Description: "0 表示不限"},
			},
		},
		ValidateConfig: func(raw map[string]any) error {
			insts, ok := raw["instances"].([]any)
			if !ok || len(insts) == 0 {
				return fmt.Errorf("onebotv11: config.adapters.onebotv11.instances is required")
			}
			for i, v := range insts {
				m, ok := v.(map[string]any)
				if !ok {
					return fmt.Errorf("onebotv11: instances[%d] must be an object", i)
				}
				proto, _ := m["protocol"].(string)
				switch proto {
				case "", ProtocolWS, ProtocolWSReverse:
				default:
					return fmt.Errorf("onebotv11: instances[%d].protocol must be %q or %q",
						i, ProtocolWS, ProtocolWSReverse)
				}
				if port, ok := m["port"].(int); ok && (port <= 0 || port > 65535) {
					return fmt.Errorf("onebotv11: instances[%d].port out of range", i)
				}
			}
			return nil
		},
		Create: func(ctx core.AdapterCreateContext) (core.Adapter, error) {
			raw, _ := json.Marshal(ctx.Config)
			var cfg struct {
				Instances []InstanceConfig `json:"instances"`
			}
			if err := json.Unmarshal(raw, &cfg); err != nil {
				return nil, fmt.Errorf("onebotv11: bad config: %w", err)
			}
			for i := range cfg.Instances {
				inst := &cfg.Instances[i]
				if inst.Protocol == "" {
					inst.Protocol = ProtocolWS
				}
				if inst.Port == 0 {
					inst.Port = 3001
				}
				if inst.Name == "" {
					inst.Name = fmt.Sprintf("%s:%d", inst.Host, inst.Port)
				}
				if inst.ReconnectInterval <= 0 {
					inst.ReconnectInterval = 3000
				}
			}
			return &Adapter{instances: cfg.Instances, logger: ctx.Logger}, nil
		},
	})
}

// Adapter owns all configured OneBot instances.
type Adapter struct {
	instances []InstanceConfig
	logger    *slog.Logger

	mu       sync.Mutex
	conns    []*conn
	servers  []*reverseServer
	stopped  bool
	starting sync.WaitGroup
}

func (a *Adapter) Name() string { return "onebotv11" }

func (a *Adapter) Start(actx *core.AdapterContext) error {
	// OneBot mirrors outbound messages back as events; drop those.
	actx.SetSuppressSelf(true)
	for _, inst := range a.instances {
		inst := inst
		if inst.Protocol == ProtocolWSReverse {
			srv := newReverseServer(inst, a.logger, actx, a)
			a.mu.Lock()
			a.servers = append(a.servers, srv)
			a.mu.Unlock()
			a.starting.Add(1)
			go func() {
				defer a.starting.Done()
				if err := srv.start(); err != nil {
					a.logger.Error("onebot reverse server failed", "instance", inst.Name, "err", err)
				}
			}()
			continue
		}
		c := newConn(inst, a.logger, actx)
		a.mu.Lock()
		a.conns = append(a.conns, c)
		a.mu.Unlock()
		go c.run()
	}
	return nil
}

// WaitReady blocks until reverse listeners finished binding. Implements an
// optional startup hook used by the runtime.
func (a *Adapter) WaitReady() { a.starting.Wait() }

func (a *Adapter) Stop(reason string) error {
	a.mu.Lock()
	a.stopped = true
	conns := a.conns
	servers := a.servers
	a.conns, a.servers = nil, nil
	a.mu.Unlock()
	for _, c := range conns {
		c.close(reason)
	}
	for _, s := range servers {
		s.stop(reason)
	}
	return nil
}

// Instances reports configured instances and their live state.
func (a *Adapter) Instances() []core.AdapterInstanceInfo {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]core.AdapterInstanceInfo, 0, len(a.instances))
	for i, inst := range a.instances {
		info := core.AdapterInstanceInfo{
			Name:     inst.Name,
			Protocol: inst.Protocol,
			URL:      fmt.Sprintf("ws://%s:%d", inst.Host, inst.Port),
		}
		switch inst.Protocol {
		case ProtocolWSReverse:
			for _, s := range a.servers {
				if s.cfg.Name == inst.Name {
					info.Online = s.isUp()
					s.mu.Lock()
					if s.bot != nil {
						info.BotID = s.bot.ID
						info.Nickname = s.bot.Nickname
					}
					s.mu.Unlock()
				}
			}
		default:
			if i < len(a.conns) {
				c := a.conns[i]
				c.mu.Lock()
				if c.bot != nil {
					info.BotID = c.bot.ID
					info.Nickname = c.bot.Nickname
					info.Online = c.bot.Online
				}
				c.mu.Unlock()
			}
		}
		out = append(out, info)
	}
	return out
}

// ---------- forward (client) transport ----------

// conn is a single forward OneBot ws connection.
type conn struct {
	cfg    InstanceConfig
	logger *slog.Logger
	actx   *core.AdapterContext

	mu    sync.Mutex
	ws    *websocket.Conn
	bot   *core.Bot
	unreg func()

	pendingMu sync.Mutex
	pending   map[string]chan apiResp

	echoSeq atomic.Uint64
	done    chan struct{}
	once    sync.Once
}

type apiResp struct {
	status  string
	retcode int
	data    json.RawMessage
}

func newConn(cfg InstanceConfig, logger *slog.Logger, actx *core.AdapterContext) *conn {
	if cfg.ReconnectInterval <= 0 {
		cfg.ReconnectInterval = 3000
	}
	return &conn{cfg: cfg, logger: logger, actx: actx, pending: map[string]chan apiResp{}, done: make(chan struct{})}
}

func (c *conn) run() {
	attempts := 0
	for {
		select {
		case <-c.done:
			return
		default:
		}
		err := c.connect()
		if err != nil {
			c.logger.Error("onebot connect failed", "instance", c.cfg.Name, "err", err)
		}
		select {
		case <-c.done:
			return
		default:
		}
		if !c.cfg.Reconnect {
			return
		}
		attempts++
		if c.cfg.MaxReconnectAttempts > 0 && attempts >= c.cfg.MaxReconnectAttempts {
			c.logger.Error("onebot max reconnect attempts reached", "instance", c.cfg.Name)
			return
		}
		select {
		case <-c.done:
			return
		case <-time.After(time.Duration(c.cfg.ReconnectInterval) * time.Millisecond):
		}
	}
}

func (c *conn) connect() error {
	url := fmt.Sprintf("ws://%s:%d%s", c.cfg.Host, c.cfg.Port, normalizePath(c.cfg.Path))
	header := mapToHeader(c.cfg.Headers)
	if c.cfg.Token != "" {
		header.Set("Authorization", "Bearer "+c.cfg.Token)
	}
	ws, _, err := websocket.DefaultDialer.DialContext(context.Background(), url, header)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.ws = ws
	c.mu.Unlock()
	c.logger.Info("onebot connected", "instance", c.cfg.Name, "url", url)

	// Start the reader before any API call so echo responses are delivered.
	readErr := make(chan error, 1)
	go c.readLoop(ws, readErr)

	var login struct {
		UserID   int64  `json:"user_id"`
		Nickname string `json:"nickname"`
	}
	if err := c.call(context.Background(), "get_login_info", nil, &login); err != nil {
		c.logger.Warn("get_login_info failed", "instance", c.cfg.Name, "err", err)
	}

	bot := c.newBot(login.UserID, login.Nickname)
	c.mu.Lock()
	c.bot = bot
	c.mu.Unlock()
	c.unreg = c.actx.RegisterBot(bot)
	c.registerCapabilities(bot)
	c.logger.Info("onebot bot ready", "instance", c.cfg.Name, "bot", bot.ID, "nickname", bot.Nickname)

	err = <-readErr
	c.actx.EmitBotDisconnected(bot, "connection closed")
	c.mu.Lock()
	c.ws = nil
	c.bot = nil
	unreg := c.unreg
	c.unreg = nil
	c.mu.Unlock()
	if unreg != nil {
		unreg()
	}
	// fail outstanding calls so callers don't hang for the full timeout
	c.failPending(err)
	return err
}

func (c *conn) readLoop(ws *websocket.Conn, out chan<- error) {
	for {
		_, raw, err := ws.ReadMessage()
		if err != nil {
			out <- err
			return
		}
		c.handleRaw(raw)
	}
}

// newBot binds send functions for a freshly connected account.
func (c *conn) newBot(uid int64, nickname string) *core.Bot {
	bot := &core.Bot{
		ID:       strconv.FormatInt(uid, 10),
		Adapter:  "onebotv11",
		Nickname: nickname,
		Online:   true,
	}
	bot.SendMessage = func(target core.MessageTarget, m *core.Message) (*core.SentMessage, error) {
		params := map[string]any{"message": toOnebotMessage(m)}
		action := "send_msg"
		switch target.Type {
		case "group":
			action = "send_group_msg"
			params["group_id"] = atoi(target.GroupID)
		case "private":
			action = "send_private_msg"
			params["user_id"] = atoi(target.UserID)
		default:
			if target.GroupID != "" {
				action = "send_group_msg"
				params["group_id"] = atoi(target.GroupID)
			} else {
				action = "send_private_msg"
				params["user_id"] = atoi(target.UserID)
			}
		}
		var out struct {
			MessageID int64 `json:"message_id"`
		}
		if err := c.call(context.Background(), action, params, &out); err != nil {
			return nil, err
		}
		return &core.SentMessage{MessageID: strconv.FormatInt(out.MessageID, 10)}, nil
	}
	bot.SendAPI = func(action string, params map[string]any, out any) error {
		return c.call(context.Background(), action, params, out)
	}
	return bot
}

func (c *conn) close(reason string) {
	c.once.Do(func() {
		close(c.done)
		c.mu.Lock()
		if c.ws != nil {
			_ = c.ws.Close()
		}
		c.mu.Unlock()
	})
}

// handleRaw routes a raw ws message: API echo response or event.
func (c *conn) handleRaw(raw []byte) {
	var probe struct {
		Echo string `json:"echo"`
	}
	if json.Unmarshal(raw, &probe) != nil {
		return
	}
	if probe.Echo != "" {
		var resp struct {
			Status  string          `json:"status"`
			Retcode int             `json:"retcode"`
			Data    json.RawMessage `json:"data"`
			Echo    string          `json:"echo"`
		}
		if json.Unmarshal(raw, &resp) != nil {
			return
		}
		c.pendingMu.Lock()
		ch := c.pending[resp.Echo]
		delete(c.pending, resp.Echo)
		c.pendingMu.Unlock()
		if ch != nil {
			ch <- apiResp{status: resp.Status, retcode: resp.Retcode, data: resp.Data}
		}
		return
	}
	c.dispatchEvent(raw)
}

func (c *conn) call(ctx context.Context, action string, params map[string]any, out any) error {
	c.mu.Lock()
	ws := c.ws
	c.mu.Unlock()
	if ws == nil {
		return fmt.Errorf("onebot not connected")
	}
	echo := fmt.Sprintf("wz%d", c.echoSeq.Add(1))
	ch := make(chan apiResp, 1)
	c.pendingMu.Lock()
	c.pending[echo] = ch
	c.pendingMu.Unlock()
	defer func() {
		c.pendingMu.Lock()
		delete(c.pending, echo)
		c.pendingMu.Unlock()
	}()

	if err := ws.WriteJSON(map[string]any{"action": action, "params": params, "echo": echo}); err != nil {
		return err
	}
	select {
	case resp := <-ch:
		if resp.retcode != 0 && resp.status != "ok" {
			return fmt.Errorf("onebot api %s failed: status=%s retcode=%d", action, resp.status, resp.retcode)
		}
		if out != nil && len(resp.data) > 0 {
			return json.Unmarshal(resp.data, out)
		}
		return nil
	case <-time.After(30 * time.Second):
		return fmt.Errorf("onebot api %s timeout", action)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// failPending releases all in-flight API calls after the socket dies.
func (c *conn) failPending(cause error) {
	c.pendingMu.Lock()
	pending := c.pending
	c.pending = map[string]chan apiResp{}
	c.pendingMu.Unlock()
	for _, ch := range pending {
		select {
		case ch <- apiResp{status: "failed", retcode: -1}:
		default:
		}
	}
}

// ---------- reverse (server) transport ----------

// reverseServer accepts OneBot implementations connecting back to wzai.
type reverseServer struct {
	cfg    InstanceConfig
	logger *slog.Logger
	actx   *core.AdapterContext
	owner  *Adapter

	mu       sync.Mutex
	bot      *core.Bot
	isOnline bool
	conns    map[*wsConn]struct{}

	srv      *http.Server
	stopping chan struct{}
	once     sync.Once
}

// wsConn is a reverse-connected OneBot session.
type wsConn struct {
	ws     *websocket.Conn
	writeM sync.Mutex

	pendingMu sync.Mutex
	pending   map[string]chan apiResp
	echoSeq   atomic.Uint64
	done      chan struct{}
	once      sync.Once
}

func (w *wsConn) call(ctx context.Context, action string, params map[string]any, out any) error {
	echo := fmt.Sprintf("wzr%d", w.echoSeq.Add(1))
	ch := make(chan apiResp, 1)
	w.pendingMu.Lock()
	w.pending[echo] = ch
	w.pendingMu.Unlock()
	defer func() {
		w.pendingMu.Lock()
		delete(w.pending, echo)
		w.pendingMu.Unlock()
	}()

	w.writeM.Lock()
	err := w.ws.WriteJSON(map[string]any{"action": action, "params": params, "echo": echo})
	w.writeM.Unlock()
	if err != nil {
		return err
	}
	select {
	case resp := <-ch:
		if resp.retcode != 0 && resp.status != "ok" {
			return fmt.Errorf("onebot api %s failed: status=%s retcode=%d", action, resp.status, resp.retcode)
		}
		if out != nil && len(resp.data) > 0 {
			return json.Unmarshal(resp.data, out)
		}
		return nil
	case <-time.After(30 * time.Second):
		return fmt.Errorf("onebot api %s timeout", action)
	case <-ctx.Done():
		return ctx.Err()
	case <-w.done:
		return fmt.Errorf("onebot connection closed")
	}
}

func (w *wsConn) close() {
	w.once.Do(func() {
		close(w.done)
		_ = w.ws.Close()
	})
}

func newReverseServer(cfg InstanceConfig, logger *slog.Logger, actx *core.AdapterContext, owner *Adapter) *reverseServer {
	return &reverseServer{
		cfg: cfg, logger: logger, actx: actx, owner: owner,
		conns:    map[*wsConn]struct{}{},
		stopping: make(chan struct{}),
	}
}

// isUp reports whether a reverse-connected account is currently online.
func (s *reverseServer) isUp() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.isOnline
}

func (s *reverseServer) start() error {
	path := normalizePath(s.cfg.Path)
	mux := http.NewServeMux()
	mux.HandleFunc(path, s.handleWS)
	s.srv = &http.Server{
		Addr:              fmt.Sprintf("%s:%d", s.cfg.Host, s.cfg.Port),
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	ln, err := newListener(s.srv.Addr)
	if err != nil {
		return err
	}
	s.logger.Info("onebot reverse server listening", "instance", s.cfg.Name, "addr", s.srv.Addr, "path", path)
	go func() {
		if err := s.srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			select {
			case <-s.stopping:
			default:
				s.logger.Error("onebot reverse server error", "instance", s.cfg.Name, "err", err)
			}
		}
	}()
	return nil
}

var wsUpgrader = websocket.Upgrader{
	ReadBufferSize:  4096,
	WriteBufferSize: 4096,
	CheckOrigin:     func(*http.Request) bool { return true },
}

func (s *reverseServer) handleWS(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	select {
	case <-s.stopping:
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	default:
	}
	ws, err := wsUpgrader.Upgrade(w, r, nil)
	if err != nil {
		s.logger.Warn("onebot reverse upgrade failed", "err", err)
		return
	}
	s.handleConn(ws)
}

func (s *reverseServer) authorized(r *http.Request) bool {
	if s.cfg.Token == "" {
		return true
	}
	hdr := r.Header.Get("Authorization")
	token := strings.TrimSpace(strings.TrimPrefix(hdr, "Bearer"))
	if token == "" {
		token = r.URL.Query().Get("access_token")
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(s.cfg.Token)) == 1
}

// handleConn serves one reverse-connected account until it disconnects.
func (s *reverseServer) handleConn(ws *websocket.Conn) {
	wc := &wsConn{ws: ws, pending: map[string]chan apiResp{}, done: make(chan struct{})}
	s.mu.Lock()
	s.conns[wc] = struct{}{}
	s.mu.Unlock()
	defer func() {
		wc.close()
		s.mu.Lock()
		delete(s.conns, wc)
		bot := s.bot
		s.bot = nil
		s.isOnline = false
		s.mu.Unlock()
		if bot != nil {
			s.actx.EmitBotDisconnected(bot, "connection closed")
		}
	}()

	var login struct {
		UserID   int64  `json:"user_id"`
		Nickname string `json:"nickname"`
	}
	if err := wc.call(context.Background(), "get_login_info", nil, &login); err != nil {
		s.logger.Warn("reverse get_login_info failed", "err", err)
	}

	bot := &core.Bot{
		ID:       strconv.FormatInt(login.UserID, 10),
		Adapter:  "onebotv11",
		Nickname: login.Nickname,
		Online:   true,
	}
	bot.SendMessage = func(target core.MessageTarget, m *core.Message) (*core.SentMessage, error) {
		params := map[string]any{"message": toOnebotMessage(m)}
		action := "send_msg"
		switch target.Type {
		case "group":
			action = "send_group_msg"
			params["group_id"] = atoi(target.GroupID)
		case "private":
			action = "send_private_msg"
			params["user_id"] = atoi(target.UserID)
		default:
			if target.GroupID != "" {
				action = "send_group_msg"
				params["group_id"] = atoi(target.GroupID)
			} else {
				action = "send_private_msg"
				params["user_id"] = atoi(target.UserID)
			}
		}
		var out struct {
			MessageID int64 `json:"message_id"`
		}
		if err := wc.call(context.Background(), action, params, &out); err != nil {
			return nil, err
		}
		return &core.SentMessage{MessageID: strconv.FormatInt(out.MessageID, 10)}, nil
	}
	bot.SendAPI = func(action string, params map[string]any, out any) error {
		return wc.call(context.Background(), action, params, out)
	}

	s.mu.Lock()
	s.bot = bot
	s.isOnline = true
	s.mu.Unlock()
	unreg := s.actx.RegisterBot(bot)
	defer unreg()
	registerCapabilitiesFor(s.actx, bot, wc.call)

	for {
		_, raw, err := ws.ReadMessage()
		if err != nil {
			return
		}
		var probe struct {
			Echo string `json:"echo"`
		}
		if json.Unmarshal(raw, &probe) != nil {
			continue
		}
		if probe.Echo != "" {
			var resp struct {
				Status  string          `json:"status"`
				Retcode int             `json:"retcode"`
				Data    json.RawMessage `json:"data"`
				Echo    string          `json:"echo"`
			}
			if json.Unmarshal(raw, &resp) != nil {
				continue
			}
			wc.pendingMu.Lock()
			ch := wc.pending[resp.Echo]
			delete(wc.pending, resp.Echo)
			wc.pendingMu.Unlock()
			if ch != nil {
				ch <- apiResp{status: resp.Status, retcode: resp.Retcode, data: resp.Data}
			}
			continue
		}
		// Reverse connections deliver events with self_id identifying the account.
		if ev := parseOnebotEvent(raw, bot); ev != nil {
			s.actx.Dispatch(ev)
		}
	}
}

func (s *reverseServer) stop(reason string) {
	s.once.Do(func() {
		close(s.stopping)
		if s.srv != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = s.srv.Shutdown(ctx)
		}
		s.mu.Lock()
		conns := make([]*wsConn, 0, len(s.conns))
		for c := range s.conns {
			conns = append(conns, c)
		}
		s.mu.Unlock()
		for _, c := range conns {
			c.close()
		}
	})
}

// ---------- helpers ----------

func mapToHeader(m map[string]string) http.Header {
	h := http.Header{}
	for k, v := range m {
		h.Set(k, v)
	}
	return h
}

func normalizePath(p string) string {
	if p == "" {
		return "/"
	}
	if !strings.HasPrefix(p, "/") {
		return "/" + p
	}
	return p
}
