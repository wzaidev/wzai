// Package botaccount 持久化并缓存适配器确认的 Bot 平台身份。
//
// 对应 Python 版 src/services/bot_account_service.py：
//   - 维护数据库身份事实及内存快照
//   - is_bot_self 判断账号是否属于当前 wzai 实例
package botaccount

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/db"
	"gorm.io/gorm"
)

// 日志器。
var log = logger.Get("bot_account_service")

// WebUIBotUserID 是 WebUI 平台的 Bot 用户 ID。
const WebUIBotUserID = "self"

// normalizePlatform 规范化平台名。
func normalizePlatform(platform string) string {
	return strings.ToLower(strings.TrimSpace(platform))
}

// normalizeAccountID 规范化账号。
func normalizeAccountID(accountID string) string {
	return strings.TrimSpace(accountID)
}

// Service 维护数据库身份事实及内存快照。
type Service struct {
	mu          sync.RWMutex
	cfg         *config.Config
	enabled     map[string]map[string]struct{}
	disabled    map[string]map[string]struct{}
	observed    map[string]struct{}
	volatile    map[string]map[string]struct{}
	initialized bool
}

// NewService 创建 Bot 账号服务。
func NewService(cfg *config.Config) *Service {
	return &Service{
		cfg:      cfg,
		enabled:  map[string]map[string]struct{}{},
		disabled: map[string]map[string]struct{}{},
		observed: map[string]struct{}{},
		volatile: map[string]map[string]struct{}{},
	}
}

// ensureInitialized 从数据库加载身份快照。
func (s *Service) ensureInitialized() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.initialized {
		return
	}
	gdb, err := db.Get()
	if err != nil {
		log.Warnf("加载 Bot 账号失败：数据库不可用: %v", err)
		return
	}
	var accounts []db.BotPlatformAccount
	if err := gdb.Find(&accounts).Error; err != nil {
		// 查询失败时**不能**标记为已初始化：
		// 否则一次临时的数据库抖动就会把快照永久固化成「空」，
		// 之后 IsBotSelf 认不出自己的账号，bot 会把自己的消息当成别人的。
		// 保持未初始化状态，下次调用会重试。
		log.Warnf("加载 Bot 账号失败：%v", err)
		return
	}
	s.enabled = map[string]map[string]struct{}{}
	s.disabled = map[string]map[string]struct{}{}
	s.observed = map[string]struct{}{}
	for _, acc := range accounts {
		platform := normalizePlatform(acc.Platform)
		accountID := normalizeAccountID(acc.AccountID)
		if platform == "" || accountID == "" {
			continue
		}
		s.observed[platform] = struct{}{}
		if acc.Disabled {
			if s.disabled[platform] == nil {
				s.disabled[platform] = map[string]struct{}{}
			}
			s.disabled[platform][accountID] = struct{}{}
		} else {
			if s.enabled[platform] == nil {
				s.enabled[platform] = map[string]struct{}{}
			}
			s.enabled[platform][accountID] = struct{}{}
		}
	}
	s.initialized = true
}

// GetBotAccounts 返回平台下全部已确认身份。
func (s *Service) GetBotAccounts(platform string) map[string]struct{} {
	p := normalizePlatform(platform)
	if p == "" {
		return nil
	}
	if p == "internal" || p == "webui" {
		return map[string]struct{}{WebUIBotUserID: {}}
	}
	s.ensureInitialized()
	s.mu.RLock()
	defer s.mu.RUnlock()
	accounts := map[string]struct{}{}
	for id := range s.enabled[p] {
		accounts[id] = struct{}{}
	}
	for id := range s.volatile[p] {
		accounts[id] = struct{}{}
	}
	if _, ok := s.observed[p]; ok {
		return accounts
	}
	// 无事实记录时使用配置。
	for id := range s.configuredAccounts()[p] {
		accounts[id] = struct{}{}
	}
	return accounts
}

// IsBotSelf 判断账号是否属于当前 wzai 实例。
func (s *Service) IsBotSelf(platform, userID string) bool {
	accountID := normalizeAccountID(userID)
	if accountID == "" {
		return false
	}
	_, ok := s.GetBotAccounts(platform)[accountID]
	return ok
}

// configuredAccounts 从配置读取备用账号。
func (s *Service) configuredAccounts() map[string]map[string]struct{} {
	if s.cfg == nil {
		return nil
	}
	out := map[string]map[string]struct{}{}
	qq := normalizeAccountID(s.cfg.Bot.QQAccount)
	if qq != "" && qq != "0" {
		primary := normalizePlatform(s.cfg.Bot.Platform)
		if primary == "" {
			primary = "qq"
		}
		if out[primary] == nil {
			out[primary] = map[string]struct{}{}
		}
		out[primary][qq] = struct{}{}
	}
	for _, entry := range s.cfg.Bot.Platforms {
		parts := strings.SplitN(entry, ":", 2)
		if len(parts) != 2 {
			continue
		}
		p := normalizePlatform(parts[0])
		a := normalizeAccountID(parts[1])
		if p != "" && a != "" {
			if out[p] == nil {
				out[p] = map[string]struct{}{}
			}
			out[p][a] = struct{}{}
		}
	}
	return out
}

// RecordAdapterAccount 记录适配器上报账号。
type AdapterAccountIdentity struct {
	Platform    string
	AccountID   string
	AdapterID   string
	PluginID    string
	GatewayName string
}

// RecordResult 是账号上报结果。
type RecordResult struct {
	Persisted bool
	Enabled   bool
}

// RecordAdapterAccount 记录适配器上报账号，对应 Python 版 record_adapter_account。
func (s *Service) RecordAdapterAccount(ctx context.Context, identity AdapterAccountIdentity, source string) (*RecordResult, error) {
	platform := normalizePlatform(identity.Platform)
	accountID := normalizeAccountID(identity.AccountID)
	if platform == "" || accountID == "" {
		return nil, fmt.Errorf("适配器上报的 platform 和 account_id 不能为空")
	}
	s.ensureInitialized()
	gdb, err := db.Get()
	if err != nil {
		// 写库失败时保留临时身份。
		s.mu.Lock()
		s.observed[platform] = struct{}{}
		if s.volatile[platform] == nil {
			s.volatile[platform] = map[string]struct{}{}
		}
		s.volatile[platform][accountID] = struct{}{}
		s.mu.Unlock()
		return &RecordResult{Persisted: false, Enabled: true}, nil
	}
	now := time.Now()
	var acc db.BotPlatformAccount
	result := gdb.WithContext(ctx).Where("platform = ? AND account_id = ?", platform, accountID).First(&acc)
	if result.Error != nil {
		if !db.IsNotFound(result.Error) {
			return nil, result.Error
		}
		acc = db.BotPlatformAccount{
			Platform:    platform,
			AccountID:   accountID,
			FirstSeenAt: now,
		}
	}
	acc.LastSeenAt = now
	acc.LastSource = source
	adapterID := identity.AdapterID
	pluginID := identity.PluginID
	gatewayName := identity.GatewayName
	acc.LastAdapterID = &adapterID
	acc.LastPluginID = &pluginID
	acc.LastGatewayName = &gatewayName
	if result.Error == nil {
		if err := gdb.Save(&acc).Error; err != nil {
			return nil, err
		}
	} else {
		if err := gdb.Create(&acc).Error; err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.observed[platform] = struct{}{}
	if s.volatile[platform] != nil {
		delete(s.volatile[platform], accountID)
	}
	if acc.Disabled {
		if s.enabled[platform] != nil {
			delete(s.enabled[platform], accountID)
		}
		if s.disabled[platform] == nil {
			s.disabled[platform] = map[string]struct{}{}
		}
		s.disabled[platform][accountID] = struct{}{}
	} else {
		if s.disabled[platform] != nil {
			delete(s.disabled[platform], accountID)
		}
		if s.enabled[platform] == nil {
			s.enabled[platform] = map[string]struct{}{}
		}
		s.enabled[platform][accountID] = struct{}{}
	}
	return &RecordResult{Persisted: true, Enabled: !acc.Disabled}, nil
}

// ListAccounts 列出持久化账号。
func (s *Service) ListAccounts(ctx context.Context) ([]db.BotPlatformAccount, error) {
	gdb, err := db.Get()
	if err != nil {
		return nil, err
	}
	var accounts []db.BotPlatformAccount
	if err := gdb.WithContext(ctx).Order("platform, account_id").Find(&accounts).Error; err != nil {
		return nil, err
	}
	return accounts, nil
}

// SetDisabled 软禁用或恢复账号。
func (s *Service) SetDisabled(ctx context.Context, platform, accountID string, disabled bool) error {
	p := normalizePlatform(platform)
	a := normalizeAccountID(accountID)
	gdb, err := db.Get()
	if err != nil {
		return err
	}
	var acc db.BotPlatformAccount
	if err := gdb.WithContext(ctx).Where("platform = ? AND account_id = ?", p, a).First(&acc).Error; err != nil {
		return fmt.Errorf("Bot 平台账号不存在: %w", err)
	}
	acc.Disabled = disabled
	if disabled {
		now := time.Now()
		acc.DisabledAt = &now
	} else {
		acc.DisabledAt = nil
	}
	if err := gdb.Save(&acc).Error; err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.observed[p] = struct{}{}
	if disabled {
		if s.enabled[p] != nil {
			delete(s.enabled[p], a)
		}
		if s.disabled[p] == nil {
			s.disabled[p] = map[string]struct{}{}
		}
		s.disabled[p][a] = struct{}{}
	} else {
		if s.disabled[p] != nil {
			delete(s.disabled[p], a)
		}
		if s.enabled[p] == nil {
			s.enabled[p] = map[string]struct{}{}
		}
		s.enabled[p][a] = struct{}{}
	}
	return nil
}

// DeleteByID 按主键删除账号。
func (s *Service) DeleteByID(ctx context.Context, recordID uint) error {
	gdb, err := db.Get()
	if err != nil {
		return err
	}
	var acc db.BotPlatformAccount
	if err := gdb.WithContext(ctx).First(&acc, recordID).Error; err != nil {
		return fmt.Errorf("Bot 平台账号不存在: id=%d", recordID)
	}
	if err := gdb.Delete(&acc).Error; err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := normalizePlatform(acc.Platform)
	a := normalizeAccountID(acc.AccountID)
	if s.enabled[p] != nil {
		delete(s.enabled[p], a)
	}
	if s.disabled[p] != nil {
		delete(s.disabled[p], a)
	}
	if s.volatile[p] != nil {
		delete(s.volatile[p], a)
	}
	return nil
}

// ResetCacheForTest 仅供测试重置缓存。
func (s *Service) ResetCacheForTest() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.initialized = false
	s.enabled = map[string]map[string]struct{}{}
	s.disabled = map[string]map[string]struct{}{}
	s.observed = map[string]struct{}{}
	s.volatile = map[string]map[string]struct{}{}
}

// ensure gorm import is used.
var _ = gorm.ErrRecordNotFound
