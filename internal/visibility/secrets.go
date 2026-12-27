package visibility

// 本文件实现“泄露防护网”（pre-reply guard 的数据面）。
//
// 为什么需要这一层：可见域过滤解决的是“内容有没有被召回/注入”，
// 但模型仍可能把知道的内容改写后说出来。这里做第二道防线：
// 把写进 private 可见域的原文登记为“敏感片段”，在群聊发言前检查
// 回复正文是否包含这些片段；命中就拦截。
//
// 能力边界（诚实说明）：本守卫只能拦住**原样引用/大段照抄**。
// 模型如果把私密信息换一种说法讲出来，本守卫拦不住——那需要语义级
// 审核（例如额外的守卫模型）。所以它定位是“低成本高确定性的兜底”，
// 不是完整的内容泄露审查。

import (
	"strings"
	"sync"
)

// minSecretLength 是登记敏感片段的最小长度（按字符数）。
//
// 太短的片段（例如“好的”“嗯”）会造成大量误报，不予登记。
// 6 个中文字符已经能承载有意义的私密信息（例如“他被裁了”）。
const minSecretLength = 6

// maxSecretCount 是登记表上限（防止无限增长）。
const maxSecretCount = 500

// SecretRegistry 记录敏感片段并提供检测能力。
//
// 线程安全；零值不可用，请用 NewSecretRegistry。
type SecretRegistry struct {
	mu      sync.RWMutex
	secrets []string
	seen    map[string]struct{}
}

// NewSecretRegistry 创建登记表。
func NewSecretRegistry() *SecretRegistry {
	return &SecretRegistry{seen: make(map[string]struct{})}
}

// Register 登记一段私密内容。
//
// 短于 minSecretLength 的内容被忽略（误报太多）。
// 重复内容不会重复登记。
func (r *SecretRegistry) Register(text string) bool {
	if r == nil {
		return false
	}
	text = normalizeSecret(text)
	if len([]rune(text)) < minSecretLength {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.seen[text]; ok {
		return false
	}
	if len(r.secrets) >= maxSecretCount {
		// 淘汰最早登记的一条（保持有界）。
		r.secrets = r.secrets[1:]
	}
	r.seen[text] = struct{}{}
	r.secrets = append(r.secrets, text)
	return true
}

// Detect 检查 text 是否包含已登记的敏感片段。
//
// 返回命中的片段（截断展示）与是否命中。
func (r *SecretRegistry) Detect(text string) (string, bool) {
	if r == nil {
		return "", false
	}
	normalized := normalizeSecret(text)
	if normalized == "" {
		return "", false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, secret := range r.secrets {
		if strings.Contains(normalized, secret) {
			return truncateSecret(secret), true
		}
	}
	return "", false
}

// Len 返回登记的敏感片段数量。
func (r *SecretRegistry) Len() int {
	if r == nil {
		return 0
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.secrets)
}

// List 返回当前登记的敏感片段（副本）。
func (r *SecretRegistry) List() []string {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, len(r.secrets))
	copy(out, r.secrets)
	return out
}

// Reset 清空登记表。
func (r *SecretRegistry) Reset() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.secrets = nil
	r.seen = make(map[string]struct{})
}

// normalizeSecret 规范化文本用于比对：去空白、统一小写。
//
// 这样模型只是多加了空格或改了大小写也照样会被拦。
func normalizeSecret(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

// truncateSecret 截断命中片段用于日志与提示。
func truncateSecret(s string) string {
	runes := []rune(s)
	if len(runes) <= 40 {
		return s
	}
	return string(runes[:40]) + "..."
}
