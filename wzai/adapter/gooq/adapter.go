// Package adaptergooq provides the built-in QQ protocol adapter backed by
// github.com/wzaidev/gooq. It runs gooq's pure-protocol PC client in-process,
// one independent session per configured instance. Signing is fail-closed: a
// sign service URL and (for gooq-v1 / legacy formats) a bearer token are
// required. No QQ desktop process or cgo is involved.
package adaptergooq

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/wzai/wzai/core"
)

const (
	adapterName = "gooq"
	version     = "1.0.0"

	defaultSignTokenEnv = "GOOQ_SIGN_TOKEN"

	profileLinux39038 = "linux"
	profileLinux46494 = "linux-46494"
	profileLinux54395 = "linux-54395"
	profileMac52892   = "mac"
	profileMac52194   = "mac-52194"

	formatGooqV1   = "gooq-v1"
	formatCompatV2 = "compat-v2"
	formatLegacy   = "legacy"
)

var (
	validProfiles = map[string]struct{}{
		"linux":           {},
		"linux-39038":     {},
		profileLinux46494: {},
		profileLinux54395: {},
		"mac":             {},
		"mac-52892":       {},
		profileMac52194:   {},
	}
	validFormats = map[string]struct{}{
		formatGooqV1:   {},
		formatCompatV2: {},
		formatLegacy:   {},
	}
)

// InstanceConfig is one QQ account owned by the gooq adapter. It mirrors the
// relevant flags of gooq's cmd/gooq client plus per-instance persistence.
type InstanceConfig struct {
	Name          string `json:"name"`
	Uin           int64  `json:"uin"`
	App           string `json:"app"`
	SessionPath   string `json:"session_path"`
	DeviceName    string `json:"device_name"`
	SignURL       string `json:"sign_url"`
	SignToken     string `json:"sign_token"`
	SignTokenFile string `json:"sign_token_file"`
	SignTokenEnv  string `json:"sign_token_env"`
	SignFormat    string `json:"sign_format"`
	Preload       bool   `json:"preload"`

	SessionRenewal             bool  `json:"session_renewal"`
	RenewalIntervalSeconds     int64 `json:"renewal_interval_seconds"`
	RenewalJitterSeconds       int64 `json:"renewal_jitter_seconds"`
	RenewalDrainTimeoutSeconds int64 `json:"renewal_drain_timeout_seconds"`
	RenewalTimeoutSeconds      int64 `json:"renewal_timeout_seconds"`
	VerificationTimeoutSeconds int64 `json:"verification_timeout_seconds"`

	// Reconnect retries the login flow after a session ends; default true.
	Reconnect                *bool `json:"reconnect"`
	ReconnectIntervalSeconds int64 `json:"reconnect_interval_seconds"`
}

func (c InstanceConfig) reconnectEnabled() bool {
	return c.Reconnect == nil || *c.Reconnect
}

func (c InstanceConfig) reconnectInterval() int64 {
	if c.ReconnectIntervalSeconds <= 0 {
		return 3
	}
	return c.ReconnectIntervalSeconds
}

func init() {
	core.RegisterAdapter(core.AdapterDefinition{
		Name:       adapterName,
		Version:    version,
		APIVersion: 1,
		Schema: &core.AdapterSchema{
			InstanceDefault: map[string]any{
				"app":                        profileLinux39038,
				"sign_format":                formatGooqV1,
				"sign_token_env":             defaultSignTokenEnv,
				"preload":                    false,
				"session_renewal":            false,
				"reconnect":                  true,
				"reconnect_interval_seconds": 3,
			},
			InstanceFields: []core.AdapterField{
				{Key: "name", Label: "实例名称", Type: "text", Required: true,
					Placeholder: "qq-main", Description: "实例唯一名称，同时用于默认 session 目录 data/gooq/<name>/"},
				{Key: "uin", Label: "QQ 号", Type: "number", Required: true,
					Description: "机器人 QQ 号（已有 session 时必须与 session 内账号一致）"},
				{Key: "app", Label: "PC Profile", Type: "select", Required: true,
					Options: []string{profileLinux39038, "linux-39038", profileLinux46494, profileLinux54395, "mac", "mac-52892", profileMac52194},
					Default: profileLinux39038, Description: "gooq PC 协议身份（默认 linux=3.2.19-39038）"},
				{Key: "session_path", Label: "Session 路径", Type: "text",
					Placeholder: "gooq/qq-main/session.json",
					Description: "留空使用 data/gooq/<name>/session.json；相对路径基于部署 data 目录，也可写绝对路径"},
				{Key: "device_name", Label: "设备名", Type: "text",
					Description: "仅新建 session 时使用；已有 session 不会被改名"},
				{Key: "sign_url", Label: "签名服务地址", Type: "text", Required: true,
					Placeholder: "http://127.0.0.1:8080",
					Description: "gooq signer HTTP 地址；未配置签名服务时登录会失败（fail-closed）"},
				{Key: "sign_token", Label: "签名 Token", Type: "secret",
					Description: "签名服务 Bearer Token；留空时读取 sign_token_file 或环境变量"},
				{Key: "sign_token_file", Label: "Token 文件", Type: "text",
					Description: "保存 Bearer Token 的文件路径（仅当未填写 sign_token 时使用）"},
				{Key: "sign_token_env", Label: "Token 环境变量", Type: "text", Default: defaultSignTokenEnv,
					Description: "未填写 token 或 token 文件时读取的环境变量名"},
				{Key: "sign_format", Label: "签名接口格式", Type: "select",
					Options: []string{formatGooqV1, formatCompatV2, formatLegacy}, Default: formatGooqV1,
					Description: "gooq-v1（默认）、compat-v2 或 legacy"},
				{Key: "preload", Label: "登录后预加载联系人", Type: "switch", Default: false},
				{Key: "session_renewal", Label: "会话自动续期", Type: "switch", Default: false,
					Description: "opt-in 凭证续期与异常设备验证"},
				{Key: "renewal_interval_seconds", Label: "续期间隔 (秒)", Type: "number",
					Description: "默认 7200；仅开启会话自动续期时生效"},
				{Key: "renewal_jitter_seconds", Label: "续期提前抖动 (秒)", Type: "number",
					Description: "默认 600"},
				{Key: "renewal_drain_timeout_seconds", Label: "活跃操作排空超时 (秒)", Type: "number",
					Description: "默认 30"},
				{Key: "renewal_timeout_seconds", Label: "续期操作超时 (秒)", Type: "number",
					Description: "默认 90"},
				{Key: "verification_timeout_seconds", Label: "异常设备验证超时 (秒)", Type: "number",
					Description: "默认 180"},
				{Key: "reconnect", Label: "断线后重试登录", Type: "switch", Default: true},
				{Key: "reconnect_interval_seconds", Label: "重试间隔 (秒)", Type: "number", Default: 3},
			},
		},
		ValidateConfig: func(raw map[string]any) error {
			_, err := parseConfig(raw)
			return err
		},
		Create: func(ctx core.AdapterCreateContext) (core.Adapter, error) {
			instances, err := parseConfig(ctx.Config)
			if err != nil {
				return nil, err
			}
			cwd, _ := os.Getwd()
			return &Adapter{
				instances: instances,
				logger:    ctx.Logger,
				baseDir:   cwd,
			}, nil
		},
	})
}

// parseConfig decodes, defaults and validates config.adapters.gooq.
func parseConfig(raw map[string]any) ([]InstanceConfig, error) {
	if len(raw) == 0 {
		return nil, errors.New("gooq: config.adapters.gooq.instances is required")
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("gooq: bad config: %w", err)
	}
	var cfg struct {
		Instances []InstanceConfig `json:"instances"`
	}
	if err := json.Unmarshal(encoded, &cfg); err != nil {
		return nil, fmt.Errorf("gooq: bad config: %w", err)
	}
	if len(cfg.Instances) == 0 {
		return nil, errors.New("gooq: config.adapters.gooq.instances is required")
	}
	seen := map[string]int{}
	for i := range cfg.Instances {
		normalizeInstance(&cfg.Instances[i])
		if err := validateInstance(cfg.Instances[i], i, seen); err != nil {
			return nil, err
		}
	}
	return cfg.Instances, nil
}

func normalizeInstance(c *InstanceConfig) {
	c.Name = strings.TrimSpace(c.Name)
	c.SignURL = strings.TrimSpace(c.SignURL)
	c.SignToken = strings.TrimSpace(c.SignToken)
	c.SignTokenFile = strings.TrimSpace(c.SignTokenFile)
	c.SignTokenEnv = strings.TrimSpace(c.SignTokenEnv)
	c.SessionPath = strings.TrimSpace(c.SessionPath)
	c.DeviceName = strings.TrimSpace(c.DeviceName)
	c.App = strings.ToLower(strings.TrimSpace(c.App))
	c.SignFormat = strings.ToLower(strings.TrimSpace(c.SignFormat))
	if c.App == "" {
		c.App = profileLinux39038
	}
	if c.SignFormat == "" {
		c.SignFormat = formatGooqV1
	}
	if c.SignTokenEnv == "" {
		c.SignTokenEnv = defaultSignTokenEnv
	}
	if c.ReconnectIntervalSeconds <= 0 {
		c.ReconnectIntervalSeconds = 3
	}
	if c.RenewalIntervalSeconds < 0 || c.RenewalJitterSeconds < 0 ||
		c.RenewalDrainTimeoutSeconds < 0 || c.RenewalTimeoutSeconds < 0 ||
		c.VerificationTimeoutSeconds < 0 || c.ReconnectIntervalSeconds < 0 {
		// Negative values are rejected in validateInstance; normalization keeps
		// only non-negative defaults for omitted fields.
	}
}

func validateInstance(c InstanceConfig, index int, seen map[string]int) error {
	prefix := fmt.Sprintf("gooq: instances[%d]", index)
	if c.Name == "" {
		return fmt.Errorf("%s.name is required", prefix)
	}
	if err := validateInstanceName(c.Name); err != nil {
		return fmt.Errorf("%s.name: %w", prefix, err)
	}
	if prev, ok := seen[c.Name]; ok {
		return fmt.Errorf("%s.name %q duplicates instances[%d]", prefix, c.Name, prev)
	}
	seen[c.Name] = index
	if c.Uin <= 0 {
		return fmt.Errorf("%s.uin must be a positive QQ number", prefix)
	}
	if _, ok := validProfiles[c.App]; !ok {
		return fmt.Errorf("%s.app %q is not a supported gooq PC profile", prefix, c.App)
	}
	if c.SignURL == "" {
		return fmt.Errorf("%s.sign_url is required (gooq signing is fail-closed)", prefix)
	}
	u, err := url.Parse(c.SignURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("%s.sign_url must be a valid http(s) URL", prefix)
	}
	if _, ok := validFormats[c.SignFormat]; !ok {
		return fmt.Errorf("%s.sign_format must be gooq-v1, compat-v2, or legacy", prefix)
	}
	if c.SessionPath != "" {
		if strings.ContainsRune(c.SessionPath, '\x00') {
			return fmt.Errorf("%s.session_path contains NUL", prefix)
		}
		if !filepath.IsAbs(c.SessionPath) {
			clean := filepath.Clean(c.SessionPath)
			if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
				return fmt.Errorf("%s.session_path must stay inside the deployment data directory", prefix)
			}
		}
	}
	if c.RenewalIntervalSeconds < 0 || c.RenewalJitterSeconds < 0 ||
		c.RenewalDrainTimeoutSeconds < 0 || c.RenewalTimeoutSeconds < 0 ||
		c.VerificationTimeoutSeconds < 0 || c.ReconnectIntervalSeconds < 0 {
		return fmt.Errorf("%s duration/interval fields must not be negative", prefix)
	}
	// Token resolution is validated at Start/login time so a token can come
	// from sign_token, sign_token_file, or an environment variable injected
	// only into the running service. Signing itself remains fail-closed in
	// buildSigner/preflight.
	return nil
}

func validateInstanceName(name string) error {
	if name == "." || name == ".." {
		return errors.New("must not be . or ..")
	}
	if strings.ContainsAny(name, `/\\:*?"<>|`) {
		return errors.New("must not contain path separators or reserved filename characters")
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return errors.New("must not contain control characters")
		}
	}
	return nil
}

// Adapter owns every configured gooq instance.
type Adapter struct {
	instances []InstanceConfig
	logger    *slog.Logger
	baseDir   string
	factory   clientFactory

	mu      sync.Mutex
	conns   []*gooqConn
	started bool
	stopped bool
}

func (a *Adapter) Name() string { return adapterName }

func (a *Adapter) log() *slog.Logger {
	if a.logger != nil {
		return a.logger
	}
	return slog.Default()
}

func (a *Adapter) dataDir() string {
	base := a.baseDir
	if base == "" {
		var err error
		base, err = os.Getwd()
		if err != nil || base == "" {
			return "data"
		}
	}
	return filepath.Join(base, "data")
}

// resolveSessionPath turns per-instance config into a concrete path. Relative
// explicit paths are resolved against the deployment data directory; the empty
// default is data/gooq/<instance>/session.json.
func (a *Adapter) resolveSessionPath(cfg InstanceConfig) string {
	if p := strings.TrimSpace(cfg.SessionPath); p != "" {
		if filepath.IsAbs(p) {
			return filepath.Clean(p)
		}
		return filepath.Join(a.dataDir(), filepath.Clean(p))
	}
	return filepath.Join(a.dataDir(), "gooq", cfg.Name, "session.json")
}

func (a *Adapter) Start(actx *core.AdapterContext) error {
	if actx == nil {
		return errors.New("gooq: nil adapter context")
	}
	if len(a.instances) == 0 {
		return errors.New("gooq: no instances configured")
	}
	a.mu.Lock()
	if a.started && !a.stopped {
		a.mu.Unlock()
		return errors.New("gooq: adapter already started")
	}
	// Validate every instance synchronously before launching any goroutine so
	// a missing signer/token or unusable session cannot yield a half-started
	// adapter. Login itself runs in each connection goroutine.
	a.mu.Unlock()
	seen := map[string]int{}
	for i := range a.instances {
		cfg := a.instances[i]
		normalizeInstance(&cfg)
		if err := validateInstance(cfg, i, seen); err != nil {
			return err
		}
		if err := a.preflight(cfg); err != nil {
			return fmt.Errorf("gooq: instance %s preflight failed: %w", cfg.Name, err)
		}
		a.instances[i] = cfg
	}

	actx.SetSuppressSelf(true)
	conns := make([]*gooqConn, 0, len(a.instances))
	for i := range a.instances {
		cfg := a.instances[i]
		c := newGooqConn(cfg, a, actx)
		conns = append(conns, c)
		_ = i
	}
	a.mu.Lock()
	a.conns = conns
	a.started = true
	a.stopped = false
	a.mu.Unlock()
	for _, c := range conns {
		go c.run()
	}
	return nil
}

// preflight checks everything that can be validated before network login:
// profile/appinfo, session readability and account binding, signer/token
// presence, and the appinfo sidecar binding.
func (a *Adapter) preflight(cfg InstanceConfig) error {
	info, err := appInfoForProfile(cfg.App)
	if err != nil {
		return err
	}
	path := a.resolveSessionPath(cfg)
	session, err := loadSession(path, cfg.DeviceName)
	if err != nil {
		return fmt.Errorf("load session %s: %w", path, err)
	}
	expectedUIN := cfg.Uin
	if expectedUIN == 0 {
		expectedUIN = session.UIN
	}
	if expectedUIN == 0 {
		return errors.New("uin is required for a fresh session")
	}
	if err := session.ValidateExpectedUIN(expectedUIN); err != nil {
		return fmt.Errorf("session account mismatch: %w", err)
	}
	token, err := resolveSignToken(cfg)
	if err != nil {
		return err
	}
	if _, err := buildSigner(cfg, info, session, expectedUIN, token); err != nil {
		return fmt.Errorf("signer: %w", err)
	}
	bound, err := loadBoundAppInfo(appInfoSidecarPath(path))
	if err != nil {
		return fmt.Errorf("load appinfo sidecar: %w", err)
	}
	if err := validateBoundAppInfo(bound, info); err != nil {
		return err
	}
	return nil
}

// Stop cancels every instance and performs a bounded cleanup. It is idempotent.
func (a *Adapter) Stop(reason string) error {
	a.mu.Lock()
	a.stopped = true
	conns := append([]*gooqConn(nil), a.conns...)
	a.mu.Unlock()
	for _, c := range conns {
		c.stop(reason)
	}
	return nil
}

// Instances reports configured accounts and their live connection state for
// the WebUI/API. While a fresh session is waiting for QR confirmation, URL
// carries the latest QR code URL so it can be retrieved from the instance list.
func (a *Adapter) Instances() []core.AdapterInstanceInfo {
	a.mu.Lock()
	conns := append([]*gooqConn(nil), a.conns...)
	instances := append([]InstanceConfig(nil), a.instances...)
	a.mu.Unlock()
	out := make([]core.AdapterInstanceInfo, 0, len(instances))
	for i, cfg := range instances {
		info := core.AdapterInstanceInfo{
			Name:     cfg.Name,
			Uin:      cfg.Uin,
			Protocol: cfg.App,
		}
		if i < len(conns) {
			c := conns[i]
			c.mu.Lock()
			online := c.online
			bot := c.bot
			qrURL := c.qrURL
			c.mu.Unlock()
			info.Online = online
			if bot != nil {
				info.BotID = bot.ID
				info.Nickname = bot.Nickname
			}
			if qrURL != "" && !online {
				info.URL = qrURL
			}
		}
		out = append(out, info)
	}
	return out
}

// LastQRCode returns the latest QR code URL for an instance, if any.
func (a *Adapter) LastQRCode(instance string) string {
	a.mu.Lock()
	conns := append([]*gooqConn(nil), a.conns...)
	instances := append([]InstanceConfig(nil), a.instances...)
	a.mu.Unlock()
	for i, cfg := range instances {
		if cfg.Name != instance || i >= len(conns) {
			continue
		}
		conns[i].mu.Lock()
		defer conns[i].mu.Unlock()
		return conns[i].qrURL
	}
	return ""
}
