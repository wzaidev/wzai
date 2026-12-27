package maisaka

// 本文件实现“发言前的守嘴检查”（pre-reply guard）。
//
// 可见域过滤保证“私密内容不会被召回/注入到群聊上下文”，但这是第一道防线。
// 第二道防线在真正发送前：如果模型仍然把私密内容（可能来自更早的上下文、
// 或被用户直接复述）写进回复，这里拦截并替换为安全表述。
//
// 设计取舍（诚实说明）：
//   - 本守卫只检测**原样引用**（含大小写/空白归一后的包含关系）；
//     模型换一种说法讲出私密信息，本守卫拦不住。
//   - 拦截后不删除回复，而是替换为一句安全的兜底话术，
//     避免用户看到“机器人突然不说话”的怪异体验。
//   - 私聊场合不做任何拦截：私聊里谈私密内容是正常的。

import (
	"strings"

	"github.com/maibot/maibot/internal/visibility"
)

// DiscretionGuard 是发言前的守嘴检查器。
type DiscretionGuard struct {
	// registry 是敏感片段登记表（记录 private 可见域写下的原文）。
	registry *visibility.SecretRegistry
	// onBlock 是拦截时的回调（用于记录审计日志）。
	onBlock func(reason string)
}

// NewDiscretionGuard 创建守嘴检查器。
func NewDiscretionGuard(registry *visibility.SecretRegistry, onBlock func(string)) *DiscretionGuard {
	return &DiscretionGuard{registry: registry, onBlock: onBlock}
}

// BlockedNotice 是拦截后替换的兜底话术。
const BlockedNotice = "（这段内容我不太方便在群里展开，我们私下说。）"

// Check 检查一次回复是否可以发送。
//
// 返回 (放行的文本, 是否被拦截)。
//   - 群聊场合且回复里出现已登记的私密片段 → 拦截并返回兜底话术；
//   - 其余情况原样放行。
func (g *DiscretionGuard) Check(isGroup bool, text string) (string, bool) {
	if g == nil || !isGroup {
		return text, false
	}
	secret, hit := g.registry.Detect(text)
	if !hit {
		return text, false
	}
	if g.onBlock != nil {
		g.onBlock("回复包含受限内容片段: " + secret)
	}
	return BlockedNotice, true
}

// RegisterSecret 登记一段私密内容（写入 private 可见域时调用）。
//
// 返回是否真的登记了（过短的内容会被忽略）。
func (g *DiscretionGuard) RegisterSecret(text string) bool {
	if g == nil {
		return false
	}
	return g.registry.Register(text)
}

// StripRestricted 把私密内容从注入文本里剔除（第二道保险）。
//
// 用于记忆注入块：即使可见域过滤因为旧数据（没有 scope 字段）失效，
// 也能通过“登记过的私密片段”把内容从注入文本里删掉。
func (g *DiscretionGuard) StripRestricted(text string) string {
	if g == nil || text == "" {
		return text
	}
	out := text
	for _, secret := range g.registry.List() {
		if secret == "" {
			continue
		}
		out = strings.ReplaceAll(out, secret, "（已隐藏的私密内容）")
	}
	return out
}
