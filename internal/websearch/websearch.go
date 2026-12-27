// Package websearch 提供联网搜索与网页读取的适配器抽象。
//
// 对应 Python 版 src/web_search/*：
//   - models.py  定义 SearchHit / SearchResult / PageResult / WebSearchError
//   - config.py  定义 WebServiceConfig / WebRuntimeConfig
//   - service.py 定义 WebSearchService（选择适配器、校验、限时限长）
//   - adapters/* 实现 DeepSeek / Tavily / AnySearch / Exa / Firecrawl / StepSearch
//   - provider.py 向工具注册表提供 web_search / web_fetch 工具
//
// Go 版只内置 DuckDuckGo HTML 适配器和 SearXNG 兼容适配器，
// 因为这两者无需 API Key 即可用于测试与自建部署。
package websearch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// ErrWebSearch 是可安全返回给模型的联网错误，不含密钥或上游响应体。
// 对应 Python 版的 WebSearchError。
var ErrWebSearch = errors.New("web_search")

// SearchHit 是一条搜索命中结果，对应 Python 版 SearchHit。
type SearchHit struct {
	Title       string `json:"title"`
	URL         string `json:"url"`
	Snippet     string `json:"snippet"`
	Summary     string `json:"summary,omitempty"`
	PublishedAt string `json:"published_at,omitempty"`
}

// SearchResult 是一次搜索的统一结果，对应 Python 版 SearchResult。
type SearchResult struct {
	Query       string      `json:"query"`
	Results     []SearchHit `json:"results"`
	ContentKind string      `json:"content_kind"`
}

// PageResult 是一次网页读取的统一结果，对应 Python 版 PageResult。
type PageResult struct {
	URL         string `json:"url"`
	Title       string `json:"title"`
	Content     string `json:"content"`
	ContentKind string `json:"content_kind"`
}

// ServiceConfig 是一个联网服务实例的配置，对应 Python 版 WebServiceConfig。
type ServiceConfig struct {
	Adapter    string  `json:"adapter"`
	BaseURL    string  `json:"base_url"`
	APIKey     string  `json:"api_key"`
	Timeout    float64 `json:"timeout"`
	MaxResults int     `json:"max_results,omitempty"`
}

// RuntimeConfig 是功能分配生成的调用快照，对应 Python 版 WebRuntimeConfig。
type RuntimeConfig struct {
	Enabled      bool                     `json:"enabled"`
	Search       string                   `json:"search"`
	Fetch        string                   `json:"fetch"`
	PreviewChars int                      `json:"preview_chars"`
	Services     map[string]ServiceConfig `json:"services"`
}

// ValidateURL 只接受无嵌入凭据的 HTTP(S) URL；对应 Python 版 validate_url。
func ValidateURL(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" || len(raw) > 8192 {
		return "", fmt.Errorf("%w: url 必须是非空字符串且不超过 8192 个字符", ErrWebSearch)
	}
	raw = strings.TrimSpace(raw)
	parts, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("%w: url 解析失败", ErrWebSearch)
	}
	if (parts.Scheme != "http" && parts.Scheme != "https") || parts.Hostname() == "" || parts.User != nil {
		return "", fmt.Errorf("%w: url 必须是无用户名和密码的 HTTP(S) 地址", ErrWebSearch)
	}
	return raw, nil
}

// Adapter 是联网服务适配器接口，对应 Python 版各 adapter 的公共能力。
type Adapter interface {
	// Search 执行一次搜索。
	Search(ctx context.Context, query string, maxResults int) (*SearchResult, error)
	// Fetch 读取一个网页的正文。
	Fetch(ctx context.Context, pageURL string) (*PageResult, error)
}

// NewAdapter 按 adapter 名称选择适配器实例。
func NewAdapter(cfg ServiceConfig) (Adapter, error) {
	switch cfg.Adapter {
	case "duckduckgo", "":
		return NewDuckDuckGoAdapter(cfg), nil
	case "searxng":
		return NewSearXNGAdapter(cfg), nil
	default:
		return nil, fmt.Errorf("%w: 不支持的适配器: %s", ErrWebSearch, cfg.Adapter)
	}
}

// Service 是联网服务调用入口，对应 Python 版 WebSearchService。
type Service struct {
	cfg RuntimeConfig
}

// NewService 创建联网服务。
func NewService(cfg RuntimeConfig) *Service {
	return &Service{cfg: cfg}
}

// ExecuteSearch 执行 web_search 工具调用。
func (s *Service) ExecuteSearch(ctx context.Context, query string, maxResults int) (*SearchResult, error) {
	if !s.cfg.Enabled {
		return nil, fmt.Errorf("%w: 统一联网功能未启用", ErrWebSearch)
	}
	name := s.cfg.Search
	if name == "" {
		return nil, fmt.Errorf("%w: 当前操作未配置联网服务", ErrWebSearch)
	}
	svc, ok := s.cfg.Services[name]
	if !ok {
		return nil, fmt.Errorf("%w: 联网服务 %s 不存在", ErrWebSearch, name)
	}
	adapter, err := NewAdapter(svc)
	if err != nil {
		return nil, err
	}
	query = strings.TrimSpace(query)
	if query == "" || len(query) > 1000 {
		return nil, fmt.Errorf("%w: query 必须是非空字符串且不超过 1000 个字符", ErrWebSearch)
	}
	if maxResults < 1 || maxResults > 20 {
		maxResults = 5
	}
	result, err := adapter.Search(ctx, query, maxResults)
	if err != nil {
		return nil, err
	}
	// 校验返回字段，对应 Python 版 service.py 中的字段校验。
	for _, item := range result.Results {
		if _, err := ValidateURL(item.URL); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// ExecuteFetch 执行 web_fetch 工具调用。
func (s *Service) ExecuteFetch(ctx context.Context, pageURL string) (*PageResult, error) {
	if !s.cfg.Enabled {
		return nil, fmt.Errorf("%w: 统一联网功能未启用", ErrWebSearch)
	}
	name := s.cfg.Fetch
	if name == "" {
		return nil, fmt.Errorf("%w: 当前操作未配置联网服务", ErrWebSearch)
	}
	svc, ok := s.cfg.Services[name]
	if !ok {
		return nil, fmt.Errorf("%w: 联网服务 %s 不存在", ErrWebSearch, name)
	}
	adapter, err := NewAdapter(svc)
	if err != nil {
		return nil, err
	}
	validURL, err := ValidateURL(pageURL)
	if err != nil {
		return nil, err
	}
	page, err := adapter.Fetch(ctx, validURL)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(page.Content) == "" {
		return nil, fmt.Errorf("%w: 网页读取服务没有返回有效正文", ErrWebSearch)
	}
	return page, nil
}

// Preview 返回预览内容，截断到 previewChars。
func Preview(content string, previewChars int) string {
	if previewChars <= 0 {
		previewChars = 4000
	}
	runes := []rune(content)
	if len(runes) <= previewChars {
		return content
	}
	return string(runes[:previewChars])
}

// searxngResult 是 SearXNG JSON 响应的结构。
type searxngResponse struct {
	Results []struct {
		Title   string `json:"title"`
		URL     string `json:"url"`
		Content string `json:"content"`
	} `json:"results"`
}

// ParseSearXNGJSON 解析 SearXNG JSON 搜索响应。
func ParseSearXNGJSON(data string) ([]SearchHit, error) {
	data = strings.TrimSpace(data)
	if data == "" {
		return nil, nil
	}
	var resp searxngResponse
	if err := json.Unmarshal([]byte(data), &resp); err != nil {
		return nil, err
	}
	hits := make([]SearchHit, 0, len(resp.Results))
	for _, r := range resp.Results {
		hits = append(hits, SearchHit{Title: r.Title, URL: r.URL, Snippet: r.Content})
	}
	return hits, nil
}
