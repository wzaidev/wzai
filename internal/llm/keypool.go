package llm

import (
	"fmt"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/config"
)

// KeyPool 是单个 API 提供方的多密钥池。
//
// 设计要点：
//   - 轮询（round-robin）选择可用密钥；pending 冷却中的密钥自动跳过；
//   - 429/401/402/403/529 等密钥级错误冷却对应密钥（优先用 Retry-After，否则用默认冷却）；
//   - 所有密钥都在冷却时返回最早恢复时间，不阻塞忙等；
//   - 成功调用清理失败计数与冷却；
//   - 不向外部暴露密钥明文（Snapshot 仅含数量/状态）。
type KeyPool struct {
	mu       sync.Mutex
	keys     []string
	states   []keyState
	next     int
	cooldown time.Duration
	nowFn    func() time.Time
}

type keyState struct {
	cooldownUntil time.Time
	failures      int
	lastFailure   time.Time
}

// NewKeyPool 依据密钥列表与默认冷却时间创建密钥池。
func NewKeyPool(keys []string, cooldown time.Duration) *KeyPool {
	if cooldown <= 0 {
		cooldown = 60 * time.Second
	}
	cp := make([]string, 0, len(keys))
	for _, k := range keys {
		if k == "" {
			continue
		}
		cp = append(cp, k)
	}
	if len(cp) == 0 {
		// 无鉴权提供方也保留一个占位槽，避免空池导致请求路径分叉。
		cp = append(cp, "")
	}
	return &KeyPool{
		keys:     cp,
		states:   make([]keyState, len(cp)),
		cooldown: cooldown,
		nowFn:    time.Now,
	}
}

func newProviderKeyPool(p config.APIProvider) *KeyPool {
	keys := p.MergedAPIKeys()
	if len(keys) == 0 {
		keys = []string{""}
	}
	cd := time.Duration(p.KeyCooldown) * time.Second
	if cd <= 0 {
		cd = 60 * time.Second
	}
	return NewKeyPool(keys, cd)
}

func (p *KeyPool) now() time.Time {
	if p.nowFn != nil {
		return p.nowFn()
	}
	return time.Now()
}

// Count 返回密钥数量。
func (p *KeyPool) Count() int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.keys)
}

// DefaultCooldown 返回默认冷却时长。
func (p *KeyPool) DefaultCooldown() time.Duration {
	if p == nil {
		return 60 * time.Second
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cooldown
}

// Acquire 轮询获取一个当前可用的密钥。
//
// ok=false 表示全部密钥都在冷却中；retryAfter 是最早恢复的剩余时间。
// 返回的 key 仅用于本次请求的鉴权头/查询参数，调用方不得记录。
func (p *KeyPool) Acquire() (index int, key string, retryAfter time.Duration, ok bool) {
	if p == nil {
		return -1, "", 0, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	n := len(p.keys)
	if n == 0 {
		return -1, "", 0, false
	}
	now := p.now()
	var minRemaining time.Duration
	var haveMin bool
	for i := 0; i < n; i++ {
		idx := (p.next + i) % n
		until := p.states[idx].cooldownUntil
		if until.IsZero() || !now.Before(until) {
			p.next = (idx + 1) % n
			return idx, p.keys[idx], 0, true
		}
		rem := until.Sub(now)
		if !haveMin || rem < minRemaining {
			minRemaining = rem
			haveMin = true
		}
	}
	if minRemaining < 0 {
		minRemaining = 0
	}
	// 单密钥（旧配置兼容）：冷却期内仍允许按 Manager 的重试节奏再次尝试，
	// 保持旧的指数退避重试行为；多密钥全冷却时返回最早恢复时间避免忙等。
	if n == 1 {
		p.next = 0
		return 0, p.keys[0], minRemaining, true
	}
	return -1, "", minRemaining, false
}

// MarkSuccess 记录某密钥调用成功，清除失败计数与冷却。
func (p *KeyPool) MarkSuccess(index int) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if index < 0 || index >= len(p.states) {
		return
	}
	p.states[index] = keyState{}
}

// MarkFailure 按给定冷却时长（<=0 用默认冷却）冷却某密钥。
func (p *KeyPool) MarkFailure(index int, cooldown time.Duration) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if index < 0 || index >= len(p.states) {
		return
	}
	if cooldown <= 0 {
		cooldown = p.cooldown
	}
	now := p.now()
	st := &p.states[index]
	st.failures++
	st.lastFailure = now
	st.cooldownUntil = now.Add(cooldown)
}

// Snapshot 返回不含密钥明文的状态快照。
func (p *KeyPool) Snapshot() map[string]any {
	if p == nil {
		return map[string]any{"count": 0, "available": 0, "cooling": 0, "keys": []map[string]any{}}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	available, cooling := 0, 0
	keys := make([]map[string]any, 0, len(p.keys))
	for i := range p.keys {
		st := p.states[i]
		isCooling := !st.cooldownUntil.IsZero() && now.Before(st.cooldownUntil)
		if isCooling {
			cooling++
		} else {
			available++
		}
		entry := map[string]any{
			"index":          i,
			"cooling":        isCooling,
			"failures":       st.failures,
			"remaining_secs": 0.0,
		}
		if isCooling {
			entry["remaining_secs"] = st.cooldownUntil.Sub(now).Seconds()
		}
		keys = append(keys, entry)
	}
	return map[string]any{
		"count":     len(p.keys),
		"available": available,
		"cooling":   cooling,
		"keys":      keys,
	}
}

// String 仅输出数量，避免误把密钥打印到日志。
func (p *KeyPool) String() string {
	if p == nil {
		return "KeyPool(0)"
	}
	return fmt.Sprintf("KeyPool(keys=%d)", p.Count())
}
