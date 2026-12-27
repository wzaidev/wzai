package heartflow

// 入站消息的「过期」（stale）判定。
//
// 为什么需要：适配器断线重连、消息补发、历史消息回灌都可能把**很早以前**
// 的消息重新送进心流。这类消息一旦被注册进运行时，就可能触发一次
// 「现在突然冒出来」的回复——机器人对着一句几分钟前（甚至几小时前）的
// 旧话作出反应，看起来就像失忆或者乱回话。
//
// 判定口径：
//   - 显式标记：AdditionalConfig["heartflow_stale"] = true；
//   - 时间窗口：消息的接收时间（ReceivedAt，缺失时退回 Timestamp）
//     距今超过 StaleMessageWindow。
//
// 注意：时间戳在未来（时钟漂移）不算过期；完全没有时间信息的也不算过期
// ——无法判定时宁可放行，也不要凭空丢掉一条真实消息。

import (
	"time"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
)

// StaleMessageWindow 是入站消息的过期判定窗口。
//
// 默认 10 分钟：超过这个时间的入站消息不再触发心流回复。
const StaleMessageWindow = 10 * time.Minute

// StaleMarkerKey 是 AdditionalConfig 里显式标记「消息已过期」的键。
//
// 值为 true 时该消息一定被丢弃，与时间窗口无关。
const StaleMarkerKey = "heartflow_stale"

// IsStaleMessage 判断消息是否已经过期（stale）。
//
// now 是当前时间，window 是过期窗口；window <= 0 表示关闭时间窗口判定
// （仍然尊重显式标记）。
func IsStaleMessage(message *datamodel.SessionMessage, now time.Time, window time.Duration) bool {
	if message == nil {
		return false
	}
	// 显式标记优先。
	if message.MessageInfo.AdditionalConfig != nil {
		if flag, ok := message.MessageInfo.AdditionalConfig[StaleMarkerKey].(bool); ok && flag {
			return true
		}
	}
	if window <= 0 {
		return false
	}
	// 优先用接收时间（ReceivedAt）：平台自带的时间戳可能很旧，
	// 但那不代表这条消息现在才到达。
	ref := message.Timestamp
	if message.ReceivedAt != nil && !message.ReceivedAt.IsZero() {
		ref = *message.ReceivedAt
	}
	if ref.IsZero() {
		// 没有任何时间信息：无法判定过期，不丢弃。
		return false
	}
	age := now.Sub(ref)
	if age < 0 {
		// 时间戳在未来（时钟漂移），不当成过期。
		return false
	}
	return age > window
}
