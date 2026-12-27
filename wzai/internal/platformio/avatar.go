package platformio

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// avatarEntry 是头像缓存条目。
type avatarEntry struct {
	data      []byte
	fetchedAt time.Time
}

// AvatarProvider 提供机器人头像获取与缓存。
//
// 对应 Python：platform_io/avatar.py。
// 平台适配器可以通过 /avatar 接口上报头像 URL；这里统一抓取并缓存。
type AvatarProvider struct {
	mu     sync.RWMutex
	cache  map[string]avatarEntry
	ttl    time.Duration
	client *http.Client
}

// NewAvatarProvider 创建头像提供者。
func NewAvatarProvider() *AvatarProvider {
	return &AvatarProvider{
		cache:  map[string]avatarEntry{},
		ttl:    6 * time.Hour,
		client: &http.Client{Timeout: 15 * time.Second},
	}
}

// Get 返回平台账号头像；未命中缓存时抓取。
func (p *AvatarProvider) Get(ctx context.Context, platform, accountID, url string) ([]byte, error) {
	if url == "" {
		return nil, fmt.Errorf("平台 %s 账号 %s 未提供头像 URL", platform, accountID)
	}
	key := lowerTrim(platform) + ":" + accountID

	p.mu.RLock()
	entry, ok := p.cache[key]
	p.mu.RUnlock()
	if ok && time.Since(entry.fetchedAt) < p.ttl {
		return entry.data, nil
	}

	data, err := p.fetch(ctx, url)
	if err != nil {
		// 抓取失败时回退到过期缓存（比完全失败好）。
		if ok {
			return entry.data, nil
		}
		return nil, err
	}
	p.mu.Lock()
	p.cache[key] = avatarEntry{data: data, fetchedAt: time.Now()}
	p.mu.Unlock()
	return data, nil
}

// Invalidate 清除指定账号的头像缓存。
func (p *AvatarProvider) Invalidate(platform, accountID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.cache, lowerTrim(platform)+":"+accountID)
}

func (p *AvatarProvider) fetch(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("构造头像请求失败: %w", err)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("抓取头像失败: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("抓取头像失败: HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("读取头像数据失败: %w", err)
	}
	return data, nil
}

// policyDoc 是策略持久化的 JSON 结构。
type policyDoc struct {
	Defaults  map[string]PolicyAction `json:"defaults"`
	Overrides map[string]policyEntry  `json:"overrides"`
}

type policyEntry struct {
	Action PolicyAction `json:"action"`
	Paused bool         `json:"paused"`
}

func encodePolicyJSON(defaults map[string]PolicyAction, overrides map[string]chatOverride) ([]byte, error) {
	doc := policyDoc{Defaults: defaults, Overrides: map[string]policyEntry{}}
	for k, v := range overrides {
		doc.Overrides[k] = policyEntry{Action: v.Action, Paused: v.Paused}
	}
	return json.MarshalIndent(doc, "", "  ")
}

func decodePolicyJSON(data []byte, p *AdapterPolicy) error {
	var doc policyDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("解析策略文件失败: %w", err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for chatType, action := range doc.Defaults {
		p.defaults[normalizeChatType(chatType)] = action
	}
	for k, v := range doc.Overrides {
		p.overrides[k] = chatOverride{Action: v.Action, Paused: v.Paused, UpdatedAt: time.Now()}
	}
	return nil
}
