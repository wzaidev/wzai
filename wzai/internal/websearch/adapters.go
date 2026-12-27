package websearch

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// HTTPAdapter 是带大小限制的 HTTP 请求基类，对应 Python 版 adapters/http.py。
type HTTPAdapter struct {
	Config ServiceConfig
	Client *http.Client
}

// NewHTTPAdapter 创建 HTTP 适配器。
func NewHTTPAdapter(cfg ServiceConfig) *HTTPAdapter {
	timeout := time.Duration(cfg.Timeout * float64(time.Second))
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	return &HTTPAdapter{
		Config: cfg,
		Client: &http.Client{Timeout: timeout},
	}
}

// AuthHeaders 返回鉴权头。
func (a *HTTPAdapter) AuthHeaders() map[string]string {
	if strings.TrimSpace(a.Config.APIKey) == "" {
		return map[string]string{}
	}
	return map[string]string{"Authorization": "Bearer " + a.Config.APIKey}
}

// Get 发起 GET 请求并返回响应体字节，带 8 MiB 上限。
func (a *HTTPAdapter) Get(ctx context.Context, endpoint string, headers map[string]string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: 构造请求失败", ErrWebSearch)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := a.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: 联网服务连接失败", ErrWebSearch)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%w: 联网服务返回 HTTP %d", ErrWebSearch, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
	if err != nil {
		return nil, fmt.Errorf("%w: 读取响应失败", ErrWebSearch)
	}
	return data, nil
}

// Post 发起 POST 请求（JSON body），带 8 MiB 上限。
func (a *HTTPAdapter) Post(ctx context.Context, endpoint string, body string, headers map[string]string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("%w: 构造请求失败", ErrWebSearch)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := a.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: 联网服务连接失败", ErrWebSearch)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%w: 联网服务返回 HTTP %d", ErrWebSearch, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
	if err != nil {
		return nil, fmt.Errorf("%w: 读取响应失败", ErrWebSearch)
	}
	return data, nil
}

// DuckDuckGoAdapter 是 DuckDuckGo HTML 搜索适配器。
// DuckDuckGo 的 HTML 端点 https://html.duckduckgo.com/html/ 无需 API Key，
// 便于测试与自建部署。网页读取复用通用 HTML 抓取。
type DuckDuckGoAdapter struct {
	*HTTPAdapter
}

// NewDuckDuckGoAdapter 创建 DuckDuckGo 适配器。
func NewDuckDuckGoAdapter(cfg ServiceConfig) *DuckDuckGoAdapter {
	return &DuckDuckGoAdapter{HTTPAdapter: NewHTTPAdapter(cfg)}
}

// Search 实现 Adapter.Search。
func (a *DuckDuckGoAdapter) Search(ctx context.Context, query string, maxResults int) (*SearchResult, error) {
	endpoint := a.Config.BaseURL
	if endpoint == "" {
		endpoint = "https://html.duckduckgo.com/html/"
	}
	form := url.Values{}
	form.Set("q", query)
	form.Set("kp", "-2") // 不开启安全搜索
	headers := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
	data, err := a.Post(ctx, endpoint, form.Encode(), headers)
	if err != nil {
		return nil, err
	}
	hits := ParseDuckDuckGoHTML(string(data))
	if len(hits) > maxResults {
		hits = hits[:maxResults]
	}
	return &SearchResult{Query: query, Results: hits, ContentKind: "search_results"}, nil
}

// Fetch 实现 Adapter.Fetch，读取网页原始 HTML 并去除标签。
func (a *DuckDuckGoAdapter) Fetch(ctx context.Context, pageURL string) (*PageResult, error) {
	headers := a.AuthHeaders()
	data, err := a.Get(ctx, pageURL, headers)
	if err != nil {
		return nil, err
	}
	title, content := ExtractTextFromHTML(string(data))
	return &PageResult{URL: pageURL, Title: title, Content: content, ContentKind: "page_text"}, nil
}

// SearXNGAdapter 是 SearXNG 兼容适配器。
// SearXNG 实例的 /search 端点支持 format=json 输出，无需 API Key。
type SearXNGAdapter struct {
	*HTTPAdapter
}

// NewSearXNGAdapter 创建 SearXNG 适配器。
func NewSearXNGAdapter(cfg ServiceConfig) *SearXNGAdapter {
	return &SearXNGAdapter{HTTPAdapter: NewHTTPAdapter(cfg)}
}

// Search 实现 Adapter.Search。
func (a *SearXNGAdapter) Search(ctx context.Context, query string, maxResults int) (*SearchResult, error) {
	base := strings.TrimRight(a.Config.BaseURL, "/")
	if base == "" {
		return nil, fmt.Errorf("%w: SearXNG 适配器需要配置 base_url", ErrWebSearch)
	}
	u, err := url.Parse(base + "/search")
	if err != nil {
		return nil, fmt.Errorf("%w: SearXNG base_url 无效", ErrWebSearch)
	}
	q := u.Query()
	q.Set("q", query)
	q.Set("format", "json")
	q.Set("categories", "general")
	u.RawQuery = q.Encode()
	data, err := a.Get(ctx, u.String(), nil)
	if err != nil {
		return nil, err
	}
	hits, err := ParseSearXNGJSON(string(data))
	if err != nil {
		return nil, err
	}
	if len(hits) > maxResults {
		hits = hits[:maxResults]
	}
	return &SearchResult{Query: query, Results: hits, ContentKind: "search_results"}, nil
}

// Fetch 实现 Adapter.Fetch。
func (a *SearXNGAdapter) Fetch(ctx context.Context, pageURL string) (*PageResult, error) {
	data, err := a.Get(ctx, pageURL, nil)
	if err != nil {
		return nil, err
	}
	title, content := ExtractTextFromHTML(string(data))
	return &PageResult{URL: pageURL, Title: title, Content: content, ContentKind: "page_text"}, nil
}

// htmlTagPattern 匹配 HTML 标签。
var htmlTagPattern = regexp.MustCompile(`<[^>]+>`)

// htmlEntityPattern 匹配常见 HTML 实体。
var htmlEntityPatterns = map[*regexp.Regexp]string{
	regexp.MustCompile(`&nbsp;`):  " ",
	regexp.MustCompile(`&amp;`):   "&",
	regexp.MustCompile(`&lt;`):    "<",
	regexp.MustCompile(`&gt;`):    ">",
	regexp.MustCompile(`&quot;`):  "\"",
	regexp.MustCompile(`&#39;`):   "'",
	regexp.MustCompile(`&ldquo;`): "“",
	regexp.MustCompile(`&rdquo;`): "”",
}

// scriptStylePattern 匹配 script/style 块。
// Go regexp 不支持 \1 反向引用，用两个独立模式替代。
var scriptPattern = regexp.MustCompile(`(?is)<script[^>]*>.*?</script>`)
var stylePattern = regexp.MustCompile(`(?is)<style[^>]*>.*?</style>`)

// titlePattern 匹配 title 标签。
var titlePattern = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)

// ExtractTextFromHTML 从 HTML 中提取 title 与正文文本。
func ExtractTextFromHTML(html string) (title string, content string) {
	cleaned := scriptPattern.ReplaceAllString(html, "")
	cleaned = stylePattern.ReplaceAllString(cleaned, "")
	if m := titlePattern.FindStringSubmatch(cleaned); len(m) >= 2 {
		title = DecodeEntities(strings.TrimSpace(m[1]))
	}
	// 移除 head 部分（包含 title）。
	cleaned = titlePattern.ReplaceAllString(cleaned, "")
	content = htmlTagPattern.ReplaceAllString(cleaned, "")
	content = DecodeEntities(content)
	// 压缩空白。
	content = strings.Join(strings.Fields(content), " ")
	return title, content
}

// DecodeEntities 解码常见 HTML 实体。
func DecodeEntities(s string) string {
	for re, rep := range htmlEntityPatterns {
		s = re.ReplaceAllString(s, rep)
	}
	return s
}

// resultLinkPattern 匹配 DuckDuckGo HTML 结果中的 result__a 链接。
var resultLinkPattern = regexp.MustCompile(`(?is)<a[^>]+class="result__a"[^>]*href="([^"]+)"[^>]*>(.*?)</a>`)

// resultSnippetPattern 匹配结果摘要。
var resultSnippetPattern = regexp.MustCompile(`(?is)<a[^>]+class="result__snippet"[^>]*>(.*?)</a>`)

// ParseDuckDuckGoHTML 解析 DuckDuckGo HTML 搜索结果页。
func ParseDuckDuckGoHTML(html string) []SearchHit {
	var hits []SearchHit
	linkMatches := resultLinkPattern.FindAllStringSubmatch(html, -1)
	snippetMatches := resultSnippetPattern.FindAllStringSubmatch(html, -1)
	for i, m := range linkMatches {
		if len(m) < 3 {
			continue
		}
		rawURL := m[1]
		// DuckDuckGo 使用 //duckduckgo.com/l/?uddg=... 重定向。
		if decoded := extractDuckDuckGoRedirect(rawURL); decoded != "" {
			rawURL = decoded
		}
		title := DecodeEntities(strings.TrimSpace(htmlTagPattern.ReplaceAllString(m[2], "")))
		snippet := ""
		if i < len(snippetMatches) && len(snippetMatches[i]) >= 2 {
			snippet = DecodeEntities(strings.TrimSpace(htmlTagPattern.ReplaceAllString(snippetMatches[i][1], "")))
		}
		hits = append(hits, SearchHit{Title: title, URL: rawURL, Snippet: snippet})
	}
	return hits
}

// uddgPattern 匹配 DuckDuckGo 重定向参数。
var uddgPattern = regexp.MustCompile(`uddg=([^&]+)`)

// extractDuckDuckGoRedirect 从 DuckDuckGo 重定向链接中提取真实 URL。
func extractDuckDuckGoRedirect(rawURL string) string {
	if !strings.Contains(rawURL, "uddg=") {
		return ""
	}
	m := uddgPattern.FindStringSubmatch(rawURL)
	if len(m) < 2 {
		return ""
	}
	decoded, err := url.QueryUnescape(m[1])
	if err != nil {
		return ""
	}
	return decoded
}
