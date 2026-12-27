// Package market 的服务入口。
//
// 对应 Python 版 src/plugin_market/service.py：
//   - New/Start/Stop 管理信息源、缓存与本地存储的生命周期；
//   - Search / Get 提供只读查询；
//   - Install / Uninstall / CheckUpdates 见 releases.go；
//   - Feedback / Stats 提供本地互动统计。
//
// 与 Python 版一致：网络错误直接暴露，不自动换源。
package market

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	pluginruntime "github.com/maibot/maibot/internal/plugin/runtime"
)

const (
	// DefaultHostVersion 是 manifest 兼容校验使用的默认 Host 版本。
	DefaultHostVersion = "1.0.0"
	// DefaultSDKVersion 是 manifest 兼容校验使用的默认 SDK 版本。
	DefaultSDKVersion = pluginruntime.ProtocolVersion
	// DefaultMaxCacheEntries 是缓存条目上限。
	DefaultMaxCacheEntries = 256
)

// Options 是市场服务配置。
type Options struct {
	// Sources 直接注入信息源配置（测试或上层配置中心使用）。
	// 为空时从 SourcesPath（默认 data/plugins/market/sources.json）读取。
	Sources *Sources
	// SourcesPath 是信息源配置文件路径。
	SourcesPath string
	// DataDir 是市场本地数据目录（缓存、统计、反馈）。
	DataDir string
	// CacheDir 是索引磁盘缓存目录。
	CacheDir string
	// PluginsDir 是插件安装目录；默认 <root>/data/plugins，与 runtime 加载目录一致。
	PluginsDir string
	// HTTPClient 是上游请求客户端；为空时使用默认客户端。
	HTTPClient *http.Client
	// RequestTimeout 是单次上游请求超时。
	RequestTimeout time.Duration
	// CatalogTTL 是清单缓存时间。
	CatalogTTL time.Duration
	// MaxDownloadBytes 是插件包下载上限。
	MaxDownloadBytes int64
	// MaxCacheEntries 是缓存条目上限。
	MaxCacheEntries int
	// HostVersion / SDKVersion 用于安装时的 manifest 兼容校验。
	HostVersion string
	SDKVersion  string
	// Now 替换时间源（测试用）。
	Now func() time.Time
}

// MarketStats 是市场统计结果。
type MarketStats struct {
	// Plugins 是清单中的插件数量。
	Plugins int `json:"plugins"`
	// Installed 是已安装插件数量。
	Installed int `json:"installed"`
	// Installs 是本地累计安装次数。
	Installs int `json:"installs"`
	// Feedback 是本地反馈数量。
	Feedback int `json:"feedback"`
	// InstallsByPlugin 是每个插件的安装次数。
	InstallsByPlugin map[string]int `json:"installs_by_plugin"`
	// Categories 是分类（标签）计数。
	Categories map[string]int `json:"categories"`
	// GeneratedAt 是统计生成时间。
	GeneratedAt string `json:"generated_at"`
}

// Service 是插件市场服务。
type Service struct {
	rootDir     string
	pluginsDir  string
	dataDir     string
	cacheDir    string
	sourcesPath string

	client           *http.Client
	timeout          time.Duration
	catalogTTL       time.Duration
	maxDownloadBytes int64
	hostVersion      string
	sdkVersion       string
	now              func() time.Time

	sourcesInjected bool

	mu         sync.RWMutex
	sources    *Sources
	cache      *Cache
	engagement *EngagementStore
	feedback   *FeedbackStore
	initErr    error
	started    bool
	stopped    bool
}

// New 创建插件市场服务。
//
// rootDir 是实例根目录；插件安装到 <rootDir>/data/plugins（runtime 加载目录），
// 市场自身数据位于 <rootDir>/data/plugins/market。
func New(rootDir string, opts Options) *Service {
	service := &Service{now: time.Now}
	if opts.Now != nil {
		service.now = opts.Now
	}
	service.sourcesInjected = opts.Sources != nil
	service.initErr = service.init(rootDir, opts)
	return service
}

// init 解析目录并打开各存储。
func (s *Service) init(rootDir string, opts Options) error {
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return fmt.Errorf("解析实例目录失败: %w", err)
	}
	s.rootDir = absRoot

	s.dataDir = opts.DataDir
	if s.dataDir == "" {
		s.dataDir = filepath.Join(absRoot, "data", "plugins", "market")
	}
	s.cacheDir = opts.CacheDir
	if s.cacheDir == "" {
		s.cacheDir = filepath.Join(s.dataDir, "cache")
	}
	s.pluginsDir = opts.PluginsDir
	if s.pluginsDir == "" {
		s.pluginsDir = filepath.Join(absRoot, "data", "plugins")
	}
	s.sourcesPath = opts.SourcesPath
	if s.sourcesPath == "" {
		s.sourcesPath = DefaultSourcesPath(absRoot)
	}

	s.client = opts.HTTPClient
	if s.client == nil {
		s.client = &http.Client{}
	}
	s.timeout = opts.RequestTimeout
	s.catalogTTL = opts.CatalogTTL
	if s.catalogTTL <= 0 {
		s.catalogTTL = DefaultCatalogTTL
	}
	s.maxDownloadBytes = opts.MaxDownloadBytes
	if s.maxDownloadBytes <= 0 {
		s.maxDownloadBytes = DefaultMaxDownloadBytes
	}
	s.hostVersion = opts.HostVersion
	if s.hostVersion == "" {
		s.hostVersion = DefaultHostVersion
	}
	s.sdkVersion = opts.SDKVersion
	if s.sdkVersion == "" {
		s.sdkVersion = DefaultSDKVersion
	}

	if err := os.MkdirAll(s.dataDir, 0o755); err != nil {
		return fmt.Errorf("创建插件市场数据目录失败: %w", err)
	}
	if err := os.MkdirAll(s.pluginsDir, 0o755); err != nil {
		return fmt.Errorf("创建插件安装目录失败: %w", err)
	}

	if opts.Sources != nil {
		s.sources = opts.Sources
	} else {
		sources, err := LoadSources(s.sourcesPath)
		if err != nil {
			return err
		}
		s.sources = sources
	}
	if s.timeout <= 0 {
		s.timeout = s.sources.Timeout()
	}
	if s.timeout <= 0 {
		s.timeout = DefaultRequestTimeout
	}

	cache, err := NewCache(s.cacheDir, opts.MaxCacheEntries)
	if err != nil {
		return err
	}
	s.cache = cache

	engagement, err := NewEngagementStore(filepath.Join(s.dataDir, "engagement.json"))
	if err != nil {
		return err
	}
	s.engagement = engagement

	feedback, err := NewFeedbackStore(filepath.Join(s.dataDir, "feedback.json"))
	if err != nil {
		return err
	}
	s.feedback = feedback
	return nil
}

// Start 启动服务。
// 若使用默认信息源配置且 sources.json 不存在，会写入默认配置便于用户修改。
func (s *Service) Start(ctx context.Context) error {
	if err := s.ensure(); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return nil
	}
	s.started = true
	injected := s.sourcesInjected
	sourcesPath := s.sourcesPath
	sources := s.sources
	s.mu.Unlock()

	if !injected && sourcesPath != "" {
		if _, err := os.Stat(sourcesPath); os.IsNotExist(err) {
			if err := sources.Save(sourcesPath); err != nil {
				return err
			}
		}
	}
	return nil
}

// Stop 停止服务；后续调用会返回错误。
func (s *Service) Stop(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	s.mu.Lock()
	s.stopped = true
	s.mu.Unlock()
	return nil
}

// ensure 检查初始化错误与停止状态。
func (s *Service) ensure() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.initErr != nil {
		return s.initErr
	}
	if s.stopped {
		return fmt.Errorf("插件市场服务已停止")
	}
	return nil
}

// Refresh 强制刷新清单与版本索引缓存。
func (s *Service) Refresh(ctx context.Context) error {
	if err := s.ensure(); err != nil {
		return err
	}
	s.cache.Invalidate("index:")
	s.cache.Invalidate("releases:")
	_, err := s.loadCatalog(ctx, true)
	return err
}

// loadCatalog 拉取所有启用的信息源并合并成清单。
// 对应 Python 版 service._snapshot。
func (s *Service) loadCatalog(ctx context.Context, force bool) ([]CatalogEntry, error) {
	if err := s.ensure(); err != nil {
		return nil, err
	}
	sources := s.sources.EnabledSources()
	if len(sources) == 0 {
		return nil, ErrBadGateway("插件市场未配置任何启用的信息源")
	}

	lists := make([][]CatalogEntry, 0, len(sources))
	for _, source := range sources {
		indexURL, err := s.sources.IndexURLFor(source)
		if err != nil {
			return nil, ErrBadGateway(err.Error())
		}
		loader := NewHTTPLoader(s.client, indexURL, s.timeout, DefaultMaxIndexBytes)
		cached, err := s.cache.Get(ctx, "index:"+indexURL, s.catalogTTL, force, loader)
		if err != nil {
			return nil, err
		}
		entries, err := ParseIndex(cached.Body)
		if err != nil {
			return nil, ErrBadGateway(fmt.Sprintf("信息源 %s: %v", source.ID, err))
		}
		for i := range entries {
			entries[i].Sources = unionStrings(entries[i].Sources, []string{source.ID})
		}

		// 可选版本索引：提供 latest / 指定 tag 的发布列表。
		if releasesURL := s.sources.ReleasesURLFor(source); releasesURL != "" {
			releasesLoader := NewHTTPLoader(s.client, releasesURL, s.timeout, DefaultMaxIndexBytes)
			releasesCached, err := s.cache.Get(ctx, "releases:"+releasesURL, DefaultMarketTTL, force, releasesLoader)
			if err != nil {
				return nil, err
			}
			index, err := ParseReleaseIndex(releasesCached.Body)
			if err != nil {
				return nil, ErrBadGateway(fmt.Sprintf("信息源 %s: %v", source.ID, err))
			}
			entries = AttachReleases(entries, index)
		}
		lists = append(lists, entries)
	}
	return MergeCatalogs(lists...), nil
}

// Search 搜索插件并分页返回。
// 对应 Python 版 service.search，Go 版默认按名称排序。
func (s *Service) Search(ctx context.Context, query string, page, size int) (*SearchResult, error) {
	entries, err := s.loadCatalog(ctx, false)
	if err != nil {
		return nil, err
	}
	result, err := SearchCatalog(entries, query, page, size, SortByName)
	if err != nil {
		return nil, err
	}
	for i := range result.Items {
		s.applyStats(&result.Items[i])
	}
	return result, nil
}

// Get 按 ID / 名称 / 仓库地址解析单个插件。
// 对应 Python 版 service._resolve：精确匹配优先，模糊匹配必须唯一。
func (s *Service) Get(ctx context.Context, pluginID string) (*CatalogEntry, error) {
	reference := strings.TrimSpace(pluginID)
	if reference == "" {
		return nil, ErrBadRequest("plugin_id 不能为空")
	}
	entries, err := s.loadCatalog(ctx, false)
	if err != nil {
		return nil, err
	}
	entry, err := resolveEntry(entries, reference)
	if err != nil {
		return nil, err
	}
	s.applyStats(entry)
	return entry, nil
}

// Feedback 为插件写入一条本地反馈。
// rating 为 0 表示不评分；rating 与 comment 至少提供一个。
func (s *Service) Feedback(ctx context.Context, pluginID string, rating int, comment string) (*Feedback, error) {
	if err := s.ensure(); err != nil {
		return nil, err
	}
	entry, err := s.Get(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	var ratingPtr *int
	if rating != 0 {
		value := rating
		ratingPtr = &value
	}
	return s.feedback.Add(FeedbackInput{
		PluginID: entry.ID,
		UserID:   "local",
		Rating:   ratingPtr,
		Comment:  comment,
	})
}

// Stats 返回市场统计。
func (s *Service) Stats(ctx context.Context) (*MarketStats, error) {
	entries, err := s.loadCatalog(ctx, false)
	if err != nil {
		return nil, err
	}
	installed, err := s.InstalledPlugins()
	if err != nil {
		return nil, err
	}

	installsByPlugin := map[string]int{}
	categories := map[string]int{}
	for _, entry := range entries {
		installsByPlugin[entry.ID] = s.engagement.Count(entry.ID)
		for _, tag := range entry.Tags {
			if tag != "" {
				categories[tag]++
			}
		}
	}
	for _, plugin := range installed {
		if _, ok := installsByPlugin[plugin.ID]; !ok {
			installsByPlugin[plugin.ID] = s.engagement.Count(plugin.ID)
		}
	}

	return &MarketStats{
		Plugins:          len(entries),
		Installed:        len(installed),
		Installs:         s.engagement.Total(),
		Feedback:         s.feedback.Total(),
		InstallsByPlugin: installsByPlugin,
		Categories:       categories,
		GeneratedAt:      s.now().UTC().Format(time.RFC3339),
	}, nil
}

// applyStats 把本地安装次数合并进条目统计。
func (s *Service) applyStats(entry *CatalogEntry) {
	entry.Stats = EntryStats{
		Installs:  s.engagement.Count(entry.ID),
		Downloads: entry.Downloads,
		UpdatedAt: entry.UpdatedAt,
	}
}

// resolveEntry 解析插件引用：先精确匹配 id/name/repo，再按关键词模糊匹配。
func resolveEntry(entries []CatalogEntry, reference string) (*CatalogEntry, error) {
	normalized := strings.ToLower(reference)
	exact := make([]CatalogEntry, 0, 1)
	for _, entry := range entries {
		if strings.ToLower(entry.ID) == normalized ||
			strings.ToLower(entry.Name) == normalized ||
			strings.ToLower(strings.TrimSuffix(entry.Repo, ".git")) == normalized {
			exact = append(exact, entry)
		}
	}
	matches := exact
	if len(matches) == 0 {
		matches = FilterEntries(entries, reference)
	}
	if len(matches) == 1 {
		result := matches[0]
		return &result, nil
	}
	candidates := make([]string, 0, 5)
	for i, match := range matches {
		if i >= 5 {
			break
		}
		candidates = append(candidates, match.ID)
	}
	message := fmt.Sprintf("未找到插件或匹配多个插件，请指定准确 ID。候选：%s", strings.Join(candidates, ", "))
	if len(matches) == 0 {
		return nil, ErrNotFound(message)
	}
	return nil, ErrConflict(message)
}
