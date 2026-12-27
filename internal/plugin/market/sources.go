// Package market 的远端信息源与下载源。
//
// 对应 Python 版 src/plugin_market/sources.py 与 src/common/git_source.py：
//   - 信息源（GitHub 仓库 raw 索引 / 自定义 JSON 索引）与下载源分别配置；
//   - 网络错误直接暴露，不自动换源；
//   - 设置文件位于 data/plugins/market/sources.json。
//
// 默认信息源为官方 Mai-with-u/plugin-repo 仓库的 plugin_details.json。
// 索引既可以是 JSON 数组，也可以是 {"plugins": [...]} 对象，条目字段为
// id/name/description/version/repo/release/download_url/tags/permissions。
package market

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	// DefaultIndexFile 是官方插件仓库的索引文件名。
	DefaultIndexFile = "plugin_details.json"
	// DefaultReleasesFile 是官方插件仓库的版本索引文件名。
	DefaultReleasesFile = "plugin_versions.json"
	// OfficialRepository 是官方插件仓库。
	OfficialRepository = "Mai-with-u/plugin-repo"
	// OfficialBranch 是官方插件仓库的默认分支。
	OfficialBranch = "main"

	// DefaultRequestTimeout 是单次上游请求超时（与 Python 版 REQUEST_TIMEOUT 一致）。
	DefaultRequestTimeout = 8 * time.Second
	// DefaultCatalogTTL 是插件清单缓存时间（与 Python 版 CATALOG_TTL 一致）。
	DefaultCatalogTTL = 30 * time.Minute
	// DefaultMarketTTL 是版本索引等高频数据缓存时间（与 Python 版 MARKET_TTL 一致）。
	DefaultMarketTTL = 5 * time.Minute
	// DefaultMaxIndexBytes 是单个索引响应的最大字节数。
	DefaultMaxIndexBytes = 8 << 20
	// DefaultMaxDocumentBytes 是单个文档响应的最大字节数。
	DefaultMaxDocumentBytes = 2 << 20
	// DefaultMaxDownloadBytes 是插件包下载上限（与 Python 版 zip 安装上限一致）。
	DefaultMaxDownloadBytes = 100 << 20
	// UserAgent 是市场请求使用的 User-Agent。
	UserAgent = "wzai/1.0 (+https://github.com/Mai-with-u/MaiBot)"
)

// Source 描述一个远端信息源。
type Source struct {
	// ID 是信息源标识（official / cnb / github / 自定义）。
	ID string `json:"id"`
	// Name 是展示名称。
	Name string `json:"name,omitempty"`
	// Kind 是信息源类型：
	//   - "github"：GitHub 仓库 raw 索引（Repository + Branch + IndexFile）；
	//   - "json"：直接指向 JSON 索引的 URL（IndexURL）；
	//   - "custom"：自定义 JSON 索引，语义同 json，便于外部扩展。
	Kind string `json:"kind"`
	// Repository 是 GitHub 仓库（owner/repo）。
	Repository string `json:"repository,omitempty"`
	// Branch 是索引所在分支，默认 main。
	Branch string `json:"branch,omitempty"`
	// IndexFile 是仓库内的索引文件名，默认 plugin_details.json。
	IndexFile string `json:"index_file,omitempty"`
	// IndexURL 是完整索引地址；为空时由 Repository/Branch/IndexFile 推导。
	IndexURL string `json:"index_url,omitempty"`
	// ReleasesURL 是可选的版本索引地址（plugin_versions.json 风格）。
	ReleasesURL string `json:"releases_url,omitempty"`
	// RawPrefix 是 raw 文件前缀覆盖（例如 CNB 镜像）。
	RawPrefix string `json:"raw_prefix,omitempty"`
	// Priority 决定合并顺序，数值小的先合并。
	Priority int `json:"priority,omitempty"`
	// Enabled 控制是否参与清单合并；缺省为 true。
	Enabled *bool `json:"enabled,omitempty"`
}

// IsEnabled 返回信息源是否启用。
func (s Source) IsEnabled() bool { return s.Enabled == nil || *s.Enabled }

// Sources 是市场信息源配置。
// 对应 Python 版 PluginSourceSettings，但 Go 版支持多个远端信息源定义。
type Sources struct {
	// Version 是配置文件版本。
	Version int `json:"version"`
	// Active 是默认信息源 ID（保留字段，便于前端展示）。
	Active string `json:"active,omitempty"`
	// RequestTimeoutSec 是单次请求超时（秒）。
	RequestTimeoutSec float64 `json:"request_timeout_sec,omitempty"`
	// Sources 是信息源列表。
	Sources []Source `json:"sources"`
}

// DefaultSources 返回官方默认信息源配置。
func DefaultSources() *Sources {
	rawPrefix := "https://raw.githubusercontent.com"
	return &Sources{
		Version:           1,
		Active:            "official",
		RequestTimeoutSec: DefaultRequestTimeout.Seconds(),
		Sources: []Source{{
			ID:          "official",
			Name:        "wzai 官方插件仓库",
			Kind:        "github",
			Repository:  OfficialRepository,
			Branch:      OfficialBranch,
			IndexFile:   DefaultIndexFile,
			ReleasesURL: rawPrefix + "/" + OfficialRepository + "/" + OfficialBranch + "/" + DefaultReleasesFile,
			RawPrefix:   rawPrefix,
			Priority:    0,
		}},
	}
}

// DefaultSourcesPath 返回默认设置文件路径。
func DefaultSourcesPath(rootDir string) string {
	return filepath.Join(rootDir, "data", "plugins", "market", "sources.json")
}

// LoadSources 从 JSON 文件读取信息源配置；文件不存在时返回默认配置。
// 与 Python 版一致：格式错误直接返回错误，不做静默兜底。
func LoadSources(path string) (*Sources, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return DefaultSources(), nil
		}
		return nil, fmt.Errorf("读取插件市场信息源设置失败: %w", err)
	}
	var cfg Sources
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("解析插件市场信息源设置失败: %w", err)
	}
	if len(cfg.Sources) == 0 {
		return nil, fmt.Errorf("插件市场信息源设置不能为空: %s", path)
	}
	for i := range cfg.Sources {
		if strings.TrimSpace(cfg.Sources[i].ID) == "" {
			return nil, fmt.Errorf("插件市场信息源缺少 id: %s", path)
		}
		if strings.TrimSpace(cfg.Sources[i].Kind) == "" {
			return nil, fmt.Errorf("插件市场信息源缺少 kind: %s", path)
		}
	}
	return &cfg, nil
}

// Save 原子写入信息源配置。
func (s *Sources) Save(path string) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化插件市场信息源设置失败: %w", err)
	}
	data = append(data, '\n')
	if err := writeFileAtomic(path, data, 0o644); err != nil {
		return fmt.Errorf("写入插件市场信息源设置失败: %w", err)
	}
	return nil
}

// EnabledSources 返回启用的信息源，按 Priority 升序（稳定）。
func (s *Sources) EnabledSources() []Source {
	out := make([]Source, 0, len(s.Sources))
	for _, src := range s.Sources {
		if src.IsEnabled() {
			out = append(out, src)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Priority < out[j].Priority })
	return out
}

// Timeout 返回配置的请求超时。
func (s *Sources) Timeout() time.Duration {
	if s != nil && s.RequestTimeoutSec > 0 {
		return time.Duration(s.RequestTimeoutSec * float64(time.Second))
	}
	return DefaultRequestTimeout
}

// IndexURLFor 解析信息源的索引地址。
func (s *Sources) IndexURLFor(src Source) (string, error) {
	if strings.TrimSpace(src.IndexURL) != "" {
		return strings.TrimSpace(src.IndexURL), nil
	}
	if strings.TrimSpace(src.Repository) == "" {
		return "", fmt.Errorf("信息源 %s 缺少 index_url 或 repository", src.ID)
	}
	branch := src.Branch
	if branch == "" {
		branch = OfficialBranch
	}
	indexFile := src.IndexFile
	if indexFile == "" {
		indexFile = DefaultIndexFile
	}
	return rawURL(src.RawPrefix, src.Repository, branch, indexFile)
}

// ReleasesURLFor 返回信息源的版本索引地址；未配置时返回空字符串。
func (s *Sources) ReleasesURLFor(src Source) string {
	if strings.TrimSpace(src.ReleasesURL) != "" {
		return strings.TrimSpace(src.ReleasesURL)
	}
	if strings.TrimSpace(src.Repository) == "" || strings.TrimSpace(src.Kind) != "github" {
		return ""
	}
	branch := src.Branch
	if branch == "" {
		branch = OfficialBranch
	}
	resolved, err := rawURL(src.RawPrefix, src.Repository, branch, DefaultReleasesFile)
	if err != nil {
		return ""
	}
	return resolved
}

// rawURL 拼接 raw.githubusercontent.com 风格的文件地址。
// 对应 Python 版 GitSource.raw_url。
func rawURL(rawPrefix, repository, branch, filePath string) (string, error) {
	repo := strings.TrimSpace(repository)
	repo = strings.TrimPrefix(repo, "https://github.com/")
	repo = strings.TrimSuffix(repo, ".git")
	parts := strings.Split(repo, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", fmt.Errorf("无效的 GitHub 仓库: %s", repository)
	}
	for _, part := range strings.Split(filePath, "/") {
		if part == "." || part == ".." {
			return "", fmt.Errorf("无效的索引文件路径: %s", filePath)
		}
	}
	prefix := strings.TrimSuffix(strings.TrimSpace(rawPrefix), "/")
	if prefix == "" {
		prefix = "https://raw.githubusercontent.com"
	}
	escapedFile := strings.ReplaceAll(url.PathEscape(filePath), "%2F", "/")
	return fmt.Sprintf("%s/%s/%s/%s/%s",
		prefix, url.PathEscape(parts[0]), url.PathEscape(parts[1]),
		url.PathEscape(branch), escapedFile), nil
}

// NewHTTPLoader 创建带条件请求的缓存加载器。
//
// 对应 Python 版 sources._fetch_information_file 中的 load()：
//   - prior 非空时发送 If-None-Match / If-Modified-Since；
//   - 304 返回 LoaderResult{NotModified: true}，调用方复用缓存正文；
//   - 其它非 2xx 状态返回 UpstreamError。
func NewHTTPLoader(client *http.Client, rawURL string, timeout time.Duration, maxBytes int64) Loader {
	if client == nil {
		client = &http.Client{}
	}
	if timeout <= 0 {
		timeout = DefaultRequestTimeout
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxIndexBytes
	}
	return func(ctx context.Context, prior Validators) (LoaderResult, error) {
		reqCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()

		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
		if err != nil {
			return LoaderResult{}, fmt.Errorf("创建请求失败: %w", err)
		}
		req.Header.Set("Accept", "application/json, text/plain, */*")
		req.Header.Set("User-Agent", UserAgent)
		if prior.ETag != "" {
			req.Header.Set("If-None-Match", prior.ETag)
		}
		if prior.LastModified != "" {
			req.Header.Set("If-Modified-Since", prior.LastModified)
		}

		resp, err := client.Do(req)
		if err != nil {
			return LoaderResult{}, NewUpstreamError(rawURL, 0, "", err)
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode == http.StatusNotModified {
			return LoaderResult{
				NotModified:  true,
				ETag:         resp.Header.Get("ETag"),
				LastModified: resp.Header.Get("Last-Modified"),
			}, nil
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			return LoaderResult{}, NewUpstreamError(rawURL, resp.StatusCode, strings.TrimSpace(string(body)), nil)
		}

		body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
		if err != nil {
			return LoaderResult{}, NewUpstreamError(rawURL, resp.StatusCode, "", err)
		}
		if int64(len(body)) > maxBytes {
			return LoaderResult{}, wrapMarket(502, "上游响应超过 %d 字节上限: %s", maxBytes, rawURL)
		}
		return LoaderResult{
			Body:         body,
			ETag:         resp.Header.Get("ETag"),
			LastModified: resp.Header.Get("Last-Modified"),
		}, nil
	}
}
