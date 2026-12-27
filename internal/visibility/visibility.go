// Package visibility 定义记忆与笔记的“可见域”，是所有“守嘴”逻辑的唯一判定点。
//
// 背景（用户需求）：agent 会进入各种群混入讨论，同时也会和人在私聊里听到
// 不希望被其他人知道的内容。私聊内容 agent 需要记住，但绝不能在群里冒出来。
//
// 用户的进一步要求：**心里知道 ≠ 能说出口**。
// 纯硬过滤会让 agent 在群里显得失忆——用户私聊告诉它的事，群里问起它却说
// “我不知道”，这同样是坏体验。正确模型是把两个正交概念分开：
//
//	可见性（Recall）    —— agent 是否“知道”这条内容
//	可引用性（Quotable） —— agent 是否能“说出来”
//
// 三级可见域：
//
//	public  —— 跨会话可用且可引用（只有显式要求时才写入）
//	session —— 绑定在某个会话；该会话内可引用，其他场合只“知道”不可引用
//	private —— 绑定在某段私聊；私聊内可引用，群聊里只“知道”不可引用
//
// 在群聊里遇到 private 内容时，agent 心里有数，但必须用不泄露的方式回应
// （例如“这个我们私下聊过”或自然转移话题），而不是：
//   - 矢口否认（显得失忆，且模型确实知道，逻辑上会自相矛盾）；
//   - 照实复述（直接泄密）。
//
// 具体到实现：
//   - Recall 用于“要不要把内容放进模型上下文”；
//   - Quotable 用于“能不能在回复里说出这段内容”；
//   - 两者都按 Audience（当前发言场合 + 当前说话人）判定。
package visibility

import (
	"context"
	"strings"
)

// Scope 是内容的可见域。
type Scope string

const (
	// ScopePublic 表示可以跨会话使用并引用。
	ScopePublic Scope = "public"
	// ScopeSession 表示绑定在某个会话；本会话可引用，其他场合不可引用。
	ScopeSession Scope = "session"
	// ScopePrivate 表示绑定在某段私聊；私聊可引用，群聊不可引用。
	ScopePrivate Scope = "private"
)

// ParseScope 宽容解析可见域；未知/空值回退到 fallback。
func ParseScope(raw string, fallback Scope) Scope {
	switch Scope(strings.ToLower(strings.TrimSpace(raw))) {
	case ScopePublic:
		return ScopePublic
	case ScopeSession:
		return ScopeSession
	case ScopePrivate:
		return ScopePrivate
	default:
		if fallback == "" {
			return ScopeSession
		}
		return fallback
	}
}

// DefaultScopeForChat 返回某类聊天里写入内容的默认可见域。
//
// 私聊默认 private（守住私密），群聊默认 session（不跨群串味）。
// public 必须由调用方显式指定——默认永不公开。
func DefaultScopeForChat(isGroup bool) Scope {
	if isGroup {
		return ScopeSession
	}
	return ScopePrivate
}

// Audience 描述“现在这次发言的场合”，用于判定内容的可见性与可引用性。
type Audience struct {
	// IsGroup 表示当前是群聊（含频道等多人场合）。
	IsGroup bool
	// SessionID 是当前会话 ID（平台无关的稳定标识）。
	SessionID string
	// UserID 是当前对话对象（私聊时是对方用户；群聊时是当前发言的人）。
	//
	// 用途：判断“这段私密内容是不是对当前这个人说的”。
	// 群里别人问起时，agent 知道内容存在，但不能说“是你之前私聊告诉我的”。
	UserID string
}

// IsGroupAudience 报告当前是否为多人场合。
func (a Audience) IsGroupAudience() bool { return a.IsGroup }

// Recall 判断一条内容在当前场合是否**可被 agent 知道**。
//
// 这是“召回过滤”的判定点：
//   - public：始终可知道；
//   - session/private：只要 agent 心里已经有它（跨会话记忆）就该知道，
//     这样才能在群里做出“我知道但不能说”的得体回应，而不是显得失忆。
//
// 注意：session/private 在别的场合**依然可知道**——这正是“不失忆”的来源。
// 能不能说出来由 Quotable 判定。
func Recall(scope Scope, itemSessionID string, aud Audience) bool {
	switch ParseScope(string(scope), ScopeSession) {
	case ScopePublic:
		return true
	default:
		// 绑定型内容：agent 心里可以有它。
		// 但要注意：如果这条内容从来没进过 agent 的记忆（例如别的用户的私聊），
		// 就不该凭空“知道”——因此要求 itemSessionID 与当前会话或说话人相关。
		// 这里采取宽松口径：只要有归属就认为 agent 可能知道，
		// 真正的“该不该说”由 Quotable 把关。
		return itemSessionID != ""
	}
}

// Quotable 判断一条内容在当前场合是否**可以在回复里说出来**。
//
// 这是“发言约束”的判定点：
//   - public：随时可引用；
//   - session：仅在同一会话内可引用；
//   - private：仅在私聊场合、且是同一段私聊时可引用。
//
// 群里引用 private 内容会被发言前守卫拦下。
func Quotable(scope Scope, itemSessionID string, aud Audience) bool {
	switch ParseScope(string(scope), ScopeSession) {
	case ScopePublic:
		return true
	case ScopePrivate:
		if aud.IsGroup {
			return false
		}
		return itemSessionID != "" && itemSessionID == aud.SessionID
	default: // ScopeSession
		return itemSessionID != "" && itemSessionID == aud.SessionID
	}
}

// Visible 保留旧语义：可见即可引用。
//
// 仅用于“必须严格隐藏”的场景（例如管理端只读列表）。
// 推理链路请分别使用 Recall 与 Quotable。
func Visible(scope Scope, itemSessionID string, aud Audience) bool {
	return Quotable(scope, itemSessionID, aud)
}

// Entry 是一条带可见域的内容。
type Entry struct {
	// Scope 是可见域。
	Scope Scope
	// SessionID 是归属会话。
	SessionID string
	// Content 是内容本身。
	Content string
}

// Access 描述一条内容在当前场合下的“知道/可说”状态。
type Access struct {
	// Recall 为真表示 agent 知道这条内容。
	Recall bool
	// Quotable 为真表示可以在回复里说出来。
	Quotable bool
	// Own 为真表示这条内容属于当前说话人（“这是你自己的私事”）。
	//
	// 群里被本人问起时，可以确认“这个我们私下聊过”——因为本人就在场，
	// 这不构成泄密；但内容本身仍然不能说。
	Own bool
}

// AccessOf 计算一条内容在当前场合的访问状态。
func AccessOf(scope Scope, itemSessionID string, aud Audience) Access {
	s := ParseScope(string(scope), ScopeSession)
	return AccessOfOwned(s, itemSessionID, "", aud)
}

// AccessOfOwned 是带归属人的版本。
//
// ownerUserID 是内容归属人（私聊里的对话对象）。它影响两件事：
//  1. Own：当前说话人就是归属人时，agent 可以确认“我们私下聊过”；
//  2. Recall：他人在场时，agent 仍应知道这件事的存在（否则显得失忆），
//     但连提都不能提。
func AccessOfOwned(scope Scope, itemSessionID, ownerUserID string, aud Audience) Access {
	s := ParseScope(string(scope), ScopeSession)
	acc := Access{
		Recall:   Recall(s, itemSessionID, aud),
		Quotable: Quotable(s, itemSessionID, aud),
	}
	acc.Own = ownerUserID != "" && aud.UserID != "" && ownerUserID == aud.UserID
	return acc
}

// Partition 按当前场合把条目分成“可引用”与“知道但不可引用”两组。
//
// 这两组分别用于：
//   - quotable：正常注入，模型可以正常引用；
//   - restricted：注入时带明确标记（"知道但不要说"），避免失忆又不泄密。
func Partition(items []Entry, aud Audience) (quotable, restricted []Entry) {
	for _, item := range items {
		acc := AccessOf(item.Scope, item.SessionID, aud)
		if !acc.Recall {
			continue
		}
		if acc.Quotable {
			quotable = append(quotable, item)
		} else {
			restricted = append(restricted, item)
		}
	}
	return quotable, restricted
}

// Filter 按可见域过滤一组带可见域与会话 ID 的条目（保留旧 API 语义）。
//
// get 负责从元素里取出 (scope, sessionID)，保持本包不依赖具体业务类型。
func Filter[T any](items []T, aud Audience, get func(T) (Scope, string)) []T {
	out := make([]T, 0, len(items))
	for _, item := range items {
		scope, sessionID := get(item)
		if Visible(scope, sessionID, aud) {
			out = append(out, item)
		}
	}
	return out
}

// MaxScope 返回两者中“更公开”的那个（public > session > private）。
//
// 用于同一条内容被多处写入时合并可见域。
func MaxScope(a, b Scope) Scope {
	if scopeRank(a) >= scopeRank(b) {
		return ParseScope(string(a), ScopeSession)
	}
	return ParseScope(string(b), ScopeSession)
}

// Stricter 返回两者中“更保守”的可见域（private < session < public）。
//
// 敏感内容被重复写入时用它对账，避免一次宽松写入把私密内容放开。
func Stricter(a, b Scope) Scope {
	if scopeRank(a) <= scopeRank(b) {
		return ParseScope(string(a), ScopeSession)
	}
	return ParseScope(string(b), ScopeSession)
}

// scopeRank 给可见域排序：private 最保守，public 最开放。
func scopeRank(s Scope) int {
	switch ParseScope(string(s), ScopeSession) {
	case ScopePublic:
		return 3
	case ScopeSession:
		return 2
	default:
		return 1
	}
}

// Label 返回中文展示名（用于提示词与命令输出）。
func Label(s Scope) string {
	switch ParseScope(string(s), ScopeSession) {
	case ScopePublic:
		return "公开"
	case ScopePrivate:
		return "私密"
	default:
		return "本会话"
	}
}

// ---------- 场合传递（context 载体） ----------

// audienceCtxKey 是场合在 context 里的键（私有类型避免冲突）。
type audienceCtxKey struct{}

// WithAudience 把当前发言场合挂到 context 上。
//
// 用途：记忆召回链路上有多层（provider 后台 worker、kernel 检索、笔记检索），
// 它们的函数签名大多早于本机制，不适合逐层加参数。用 context 传递场合
// 可以让每一层都能拿到“这次发言发生在什么场合”，从而统一过滤。
func WithAudience(ctx context.Context, aud Audience) context.Context {
	return context.WithValue(ctx, audienceCtxKey{}, aud)
}

// AudienceFrom 从 context 取当前场合；不存在时返回零值与 false。
func AudienceFrom(ctx context.Context) (Audience, bool) {
	if ctx == nil {
		return Audience{}, false
	}
	aud, ok := ctx.Value(audienceCtxKey{}).(Audience)
	return aud, ok
}

// AudienceOr 从 context 取当前场合；不存在时返回 fallback。
func AudienceOr(ctx context.Context, fallback Audience) Audience {
	if aud, ok := AudienceFrom(ctx); ok {
		return aud
	}
	return fallback
}
