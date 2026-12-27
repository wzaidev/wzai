// Package news 提供首页资讯数据服务。
//
// 对应 Python 版 src/services/news_service.py：
//   - 拉取、短期缓存资讯
//   - 进程内缓存避免每次打远程接口
package news

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// NewsItem 是一条资讯，对应 Python 版 NewsItem。
type NewsItem struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Summary     string `json:"summary"`
	Content     string `json:"content"`
	URL         string `json:"url"`
	Source      string `json:"source"`
	PublishedAt string `json:"published_at"`
	Pinned      bool   `json:"pinned"`
}

// NewsResponse 是资讯响应，对应 Python 版 NewsResponse。
type NewsResponse struct {
	Items     []NewsItem `json:"items"`
	Total     int        `json:"total"`
	UpdatedAt string     `json:"updated_at"`
}

// DefaultSourceURL 是默认资讯源地址。
const DefaultSourceURL = "http://hyybuth.xyz:10059/news"

// DefaultCacheTTL 是默认缓存时长。
const DefaultCacheTTL = 120 * time.Second

// Service 是资讯服务。
type Service struct {
	mu         sync.Mutex
	sourceURL  string
	timeout    time.Duration
	cacheTTL   time.Duration
	cache      *NewsResponse
	cacheTime  time.Time
	httpClient *http.Client
}

// NewService 创建资讯服务。
func NewService(sourceURL string) *Service {
	if sourceURL == "" {
		sourceURL = DefaultSourceURL
	}
	return &Service{
		sourceURL:  strings.TrimRight(sourceURL, "/"),
		timeout:    8 * time.Second,
		cacheTTL:   DefaultCacheTTL,
		httpClient: &http.Client{Timeout: 8 * time.Second},
	}
}

// Fetch 获取资讯（带缓存），对应 Python 版 fetch_news。
func (s *Service) Fetch(ctx context.Context, force bool) (*NewsResponse, error) {
	s.mu.Lock()
	cached := s.cache
	cacheTime := s.cacheTime
	s.mu.Unlock()
	if !force && cached != nil && time.Since(cacheTime) < s.cacheTTL {
		return cached, nil
	}
	resp, err := s.request(ctx)
	if err != nil {
		// 回源失败时保留上一份可用数据。
		if cached != nil {
			return cached, nil
		}
		return nil, err
	}
	s.mu.Lock()
	s.cache = resp
	s.cacheTime = time.Now()
	s.mu.Unlock()
	return resp, nil
}

// request 请求资讯源。
func (s *Service) request(ctx context.Context) (*NewsResponse, error) {
	url := s.sourceURL + "?limit=20"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("构造请求失败: %w", err)
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("资讯服务请求失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("资讯服务返回 HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1*1024*1024))
	if err != nil {
		return nil, fmt.Errorf("读取响应失败: %w", err)
	}
	var raw struct {
		Items     []json.RawMessage `json:"items"`
		Total     int               `json:"total"`
		UpdatedAt string            `json:"updated_at"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("解析 JSON 失败: %w", err)
	}
	var items []NewsItem
	for _, rawItem := range raw.Items {
		var item NewsItem
		if err := json.Unmarshal(rawItem, &item); err != nil {
			continue
		}
		if strings.TrimSpace(item.Title) == "" {
			continue
		}
		items = append(items, item)
	}
	return &NewsResponse{Items: items, Total: raw.Total, UpdatedAt: raw.UpdatedAt}, nil
}

// ParseItems 从 JSON 载荷解析资讯项，对应 Python 版 _parse_items。
func ParseItems(payload []byte) (*NewsResponse, error) {
	var raw struct {
		Items     []NewsItem `json:"items"`
		Total     int        `json:"total"`
		UpdatedAt string     `json:"updated_at"`
	}
	if err := json.Unmarshal(payload, &raw); err != nil {
		return nil, fmt.Errorf("解析失败: %w", err)
	}
	if raw.Items == nil {
		return nil, fmt.Errorf("资讯服务返回格式无效：缺少 items 列表")
	}
	var items []NewsItem
	for _, item := range raw.Items {
		if strings.TrimSpace(item.Title) == "" {
			continue
		}
		items = append(items, item)
	}
	return &NewsResponse{Items: items, Total: raw.Total, UpdatedAt: raw.UpdatedAt}, nil
}
