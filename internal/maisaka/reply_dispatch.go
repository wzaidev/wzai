package maisaka

// 把 contracts.Sender 适配成 replyer.ReplySender。
//
// 为什么要这一层：回复的**发送决策**（同一条消息只回一次、会话关了就不发）
// 属于 replyer 包的职责 —— 那边的 `ReplyDispatcher` 已经把这两条规则
// 实现并用测试钉住了。但真正发送要走 contracts.Sender（带 components
// 与 outbound options）。
//
// 这里**只做形状适配，不含任何策略**：策略留在 dispatcher 里，
// 这样「发不发」和「怎么发」是分开的，两边都能各自被测试覆盖。
//
// 但「**哪个 Runtime 事实填进 dispatcher 的哪个参数**」属于适配层的职责，
// 而且它一旦填错就是用户可见的事故 —— 见 replyIntent 的注释。

import (
	stdcontext "context"
	"strings"

	"github.com/maibot/maibot/internal/chat/replyer"
	message "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/contracts"
	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/services/replydedup"
	"gorm.io/gorm"
)

// replyIntent 描述一次回复投递的两个**互相独立**的身份。
//
// ⚠️ 把这两件事分开是「直出文本重复发送」这个缺陷的修法。
// 老实现只有一个 replyTo，它**既当平台引用目标、又当去重键**，
// 而它来自**模型自己填的 msg_id 参数**，于是三条路都是漏的：
//
//   - planner 不调 reply 工具、直接输出文本时 replyTo 为空
//     ⇒ 去重键为空 ⇒ 投递器判定「无法判断是否重复」⇒ **完全不去重**
//     ⇒ 适配器重发 / 重连重放 / 回合重入都会把同一句话**再发一遍**；
//   - 模型把 msg_id 填错、填空或填成别的消息 ⇒ 去重形同虚设；
//   - 反过来，同一条来源消息被模型用两个不同 msg_id 引用
//     ⇒ 被判成两条不同消息 ⇒ 用户收到两遍。
//
// 结论：**去重键必须来自 Runtime 已知的事实**（本回合是哪条消息触发的），
// 不能来自模型的自述；模型给的 msg_id 只配决定「引用哪条消息」。
type replyIntent struct {
	// SourceMessageID 是本回合的来源消息 ID —— **去重键**。
	//
	// 由 turnSourceMessageID 从待处理消息里取出，模型改不了。
	// 空串表示 Runtime 也拿不到（消息没带 ID），此时投递器按既有规则
	// 回退到 QuoteTarget；两者都为空才不去重（宁可多回一次，不可漏回）。
	SourceMessageID string
	// QuoteTarget 是模型给的 msg_id —— **只决定平台上引用了哪条消息**，
	// 不参与「是不是重复」的判定。
	QuoteTarget string
	// Supplementary 标记这是一次**补充回复**：对已经回过的目标再追加一句。
	//
	// 这是刻意保留的上游出口。MaiBot 允许模型对同一条 msg_id 反复调用 reply
	// 来补充（reference/MaiBot/src/maisaka/builtin_tool/reply.py:497-502：
	// 查到之前已经回过时**并不拦下**，只是把「你已经回复过这条消息，
	// 这次是补充，别和上次重复」的提醒塞进 replyer 提示词 ——
	// _with_duplicate_target_reply_reminder，reply.py:352-366）。
	// Go 侧原先按目标 msg_id 硬去重，等于把这条上游能力裁掉了。
	//
	// 置位后去重键带上固定后缀 ⇒ 与同一条来源消息的常规回复**分开记账**：
	// 补充发得出去，而「同一次补充被重放两遍」仍然只发一次（不是无脑放行）。
	Supplementary bool
}

// supplementKeySuffix 是补充回复的去重键后缀。
//
// 用 \x00 分隔：消息 ID 里不会出现这个字节，所以不会和别的键撞上。
const supplementKeySuffix = "\x00supplement"

// dedupKey 算出交给投递器的去重键（Dispatch 的 targetMessageID 参数）。
//
// 规则按优先级：
//  1. **来源消息 ID**（Runtime 已知的事实，模型改不了）；
//  2. 拿不到时回退到**引用目标**（模型给的 msg_id）—— 老行为，
//     至少还能挡住「同一条引用目标重复投递」；
//  3. 两者都空 ⇒ 返回空串，投递器据此判定「无法识别是否重复」⇒ 不去重
//     （宁可多回一次，也不要把不同消息误判成重复而漏回）；
//  4. 补充回复 ⇒ 追加后缀，与常规回复分开记账（见 Supplementary）。
func (i replyIntent) dedupKey() string {
	key := strings.TrimSpace(i.SourceMessageID)
	if key == "" {
		key = strings.TrimSpace(i.QuoteTarget)
	}
	if key == "" {
		return ""
	}
	if i.Supplementary {
		return key + supplementKeySuffix
	}
	return key
}

// turnSourceMessageID 取本回合的来源消息 ID（去重键）。
//
// 一个回合可能攒了多条待处理消息（去抖窗口内先后到达），真正触发这次回复的是
// **最新**那条 ⇒ 从后往前找第一条带 ID 的消息。
// 全都拿不到 ID 时返回空串，交给 replyIntent 的回退规则处理。
func turnSourceMessageID(pending []*message.SessionMessage) string {
	for i := len(pending) - 1; i >= 0; i-- {
		if pending[i] == nil {
			continue
		}
		if id := strings.TrimSpace(pending[i].MessageID); id != "" {
			return id
		}
	}
	return ""
}

// senderAdapter 把 contracts.Sender 适配成 replyer.ReplySender。
type senderAdapter struct {
	sender contracts.Sender
}

// SendReply 发送一条纯文本回复。
//
// 发送器为空时返回 nil（不是错误）：没有发送器不是「发送失败」，
// 而是没有可用的投递通道 —— 上层已经会记录「发送器未注入」的告警。
func (a senderAdapter) SendReply(
	ctx stdcontext.Context, sessionID, text, replyTo string,
) error {
	if a.sender == nil {
		return nil
	}
	components := []message.Component{&message.TextComponent{Text: text}}
	opts := contracts.OutboundOptions{ReplyTo: replyTo}
	_, err := a.sender.Send(ctx, sessionID, components, opts)
	return err
}

// newReplyDispatcher 用给定的发送器创建回复投递器。
//
// 数据库可用时接入跨重启持久化去重；不可用时显式记录“退回内存”，
// 不静默宣称具备跨重启语义。
func newReplyDispatcher(sender contracts.Sender) *replyer.ReplyDispatcher {
	gdb, err := db.Get()
	return newReplyDispatcherWithDedupDB(sender, gdb, err)
}

// newReplyDispatcherWithDedupDB 把数据库可用性收敛到可测试的装配点。
func newReplyDispatcherWithDedupDB(
	sender contracts.Sender,
	gdb *gorm.DB,
	dbErr error,
) *replyer.ReplyDispatcher {
	dispatcher := replyer.NewReplyDispatcher(senderAdapter{sender: sender})
	if dbErr != nil || gdb == nil {
		logger.Get("maisaka.replyer").Warnf(
			"回复去重退回内存（不跨重启）：数据库不可用: %v", dbErr)
		return dispatcher
	}
	return replyer.NewReplyDispatcherWithStore(
		senderAdapter{sender: sender},
		replydedup.New(gdb),
	)
}
