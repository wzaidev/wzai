package wzai

// 「回复去重键 = Runtime 已知的来源消息 ID」这条规则的回归测试。
//
// 背景（缺陷）：投递去重的键原先取自**模型自己填的 msg_id**。
// planner 不调 reply 工具、直接输出文本时那个参数是空的 ⇒
// 投递器判定「无法识别是否重复」⇒ **完全不去重** ⇒
// 适配器重发 / 重连重放 / 回合重入都会把同一句话再发一遍（用户看到刷屏）。
// 反过来，模型把 msg_id 填错或填成别的消息，去重也一样形同虚设。
//
// 修法：把**去重键**与**引用目标**拆成两件事（见 replyIntent）——
// 去重键取 Runtime 已知的来源消息 ID，模型给的 msg_id 只决定平台引用哪条消息。
//
// 同时钉住一条**不能被顺手削掉的上游语义**：MaiBot 允许对同一条 msg_id
// 补充回复（reference/MaiBot/src/maisaka/builtin_tool/reply.py:497-502
// 查到之前已经回过时只是提醒、并不拦下发送），所以这里保留了显式的
// 「补充回复」出口，并断言它仍然发得出去。

import (
	stdcontext "context"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	message "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/contracts"
)

// srcDedupSender 记录每一次**真实发送**时透传的引用目标（ReplyTo）。
//
// 只记引用目标就够断言两件事：发了几次（切片长度）、引用了哪条消息（切片内容）。
type srcDedupSender struct {
	mu       sync.Mutex
	quoteIDs []string
}

func (s *srcDedupSender) Send(
	_ stdcontext.Context, _ string, _ []message.Component, opts contracts.OutboundOptions,
) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.quoteIDs = append(s.quoteIDs, opts.ReplyTo)
	return "1", nil
}

// quotes 返回已发送回复的引用目标序列（副本，避免测试里改到内部状态）。
func (s *srcDedupSender) quotes() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.quoteIDs...)
}

func (s *srcDedupSender) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.quoteIDs)
}

// newSrcDedupEngine 起一个只挂了发送器的运行时。
//
// 发送器一注入，Runtime 就会建好投递器 ⇒ 走的正是线上那条投递路径，
// 不是另搭一套替身。
func newSrcDedupEngine(t *testing.T, sessionID string) (*ReasoningEngine, *srcDedupSender) {
	t.Helper()
	rt := NewRuntime(RuntimeOptions{SessionID: sessionID, Platform: "test"})
	sender := &srcDedupSender{}
	rt.SetSender(sender)
	return &ReasoningEngine{runtime: rt}, sender
}

// srcDedupPending 按消息 ID 造一批待处理消息（模拟一个回合的输入）。
func srcDedupPending(ids ...string) []*message.SessionMessage {
	out := make([]*message.SessionMessage, 0, len(ids))
	for _, id := range ids {
		out = append(out, &message.SessionMessage{MessageID: id})
	}
	return out
}

// srcDedupRound 是一次「直出文本」投递：一个回合的输入 + 模型给的引用目标。
type srcDedupRound struct {
	// pending 是本回合的待处理消息 ID（空串表示消息没带 ID）。
	pending []string
	// quote 是模型填的 msg_id；直出文本路径上它为空。
	quote string
}

// TestDirectTextReplyIsDedupedBySourceMessage 验证直出文本路径按**来源消息**去重。
//
// 关键断言：去重只认 Runtime 已知的来源消息 ID ——
// 同一条来源消息无论被投递几次、模型把 msg_id 填成什么，都只发一次；
// 换了来源消息才允许再发。
func TestDirectTextReplyIsDedupedBySourceMessage(t *testing.T) {
	cases := []struct {
		name      string
		rounds    []srcDedupRound
		wantSends int
		wantQuote []string
	}{
		{
			// 缺陷现场：直出文本没有 msg_id，老实现这里会发两次。
			name:      "同一条来源消息直出文本两次只发一次",
			rounds:    []srcDedupRound{{pending: []string{"src-1"}}, {pending: []string{"src-1"}}},
			wantSends: 1,
			wantQuote: []string{""},
		},
		{
			// 模型改不了去重结果：同一条来源消息，msg_id 填成别的也照样只发一次。
			name: "同一条来源消息配不同msg_id仍只发一次",
			rounds: []srcDedupRound{
				{pending: []string{"src-1"}, quote: "msg-a"},
				{pending: []string{"src-1"}, quote: "msg-b"},
			},
			wantSends: 1,
			wantQuote: []string{"msg-a"},
		},
		{
			name: "不同来源消息各发一次",
			rounds: []srcDedupRound{
				{pending: []string{"src-1"}},
				{pending: []string{"src-2"}},
			},
			wantSends: 2,
			wantQuote: []string{"", ""},
		},
		{
			// 去抖窗口里攒了多条消息时，触发这次回复的是最新那条。
			name: "一个回合攒多条消息时以最新那条为来源",
			rounds: []srcDedupRound{
				{pending: []string{"src-1", "src-2"}},
				{pending: []string{"src-2"}},
			},
			wantSends: 1,
			wantQuote: []string{""},
		},
		{
			// 空键回退路径：来源消息没带 ID ⇒ 退回用引用目标去重（老行为）。
			name: "来源消息没有ID时回退到引用目标去重",
			rounds: []srcDedupRound{
				{pending: []string{""}, quote: "msg-a"},
				{pending: []string{""}, quote: "msg-a"},
			},
			wantSends: 1,
			wantQuote: []string{"msg-a"},
		},
		{
			// 两个键都拿不到 ⇒ 无法判定是否重复 ⇒ 保守照发（宁可多回，不可漏回）。
			name:      "来源与引用都拿不到ID时不去重",
			rounds:    []srcDedupRound{{}, {}},
			wantSends: 2,
			wantQuote: []string{"", ""},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			engine, sender := newSrcDedupEngine(t, "src-dedup-"+tc.name)

			for _, round := range tc.rounds {
				// 与 RunCycle 一致：来源消息 ID 由 Runtime 从待处理消息里取。
				sourceID := turnSourceMessageID(srcDedupPending(round.pending...))
				engine.sendReply("在的", replyIntent{
					SourceMessageID: sourceID,
					QuoteTarget:     round.quote,
				})
			}

			assert.Equal(t, tc.wantSends, sender.count(), "实际发送次数与预期不符")
			assert.Equal(t, tc.wantQuote, sender.quotes(), "引用目标应按模型给的 msg_id 透传")
		})
	}

	// —— 去重键规则本身的契约（**不依赖投递器的兜底**）——
	//
	// ⚠️ 为什么必须单独钉：投递器自己也有「target 为空 ⇒ 退回 replyTo」的兜底
	// （internal/chat/replyer/dispatcher.go:dispatchKey）⇒ 只看**发送行为**
	// 分不清「适配层回退生效」与「投递层兜底生效」⇒ 两者一起坏也可能照样绿。
	// 所以这里直接断言适配层算出来的键。
	t.Run("去重键规则本身", func(t *testing.T) {
		keyCases := []struct {
			name   string
			intent replyIntent
			want   string
		}{
			{
				name:   "来源消息ID优先",
				intent: replyIntent{SourceMessageID: "src-1", QuoteTarget: "msg-a"},
				want:   "src-1",
			},
			{
				name:   "来源消息没有ID时回退到引用目标",
				intent: replyIntent{QuoteTarget: "msg-a"},
				want:   "msg-a",
			},
			{
				name:   "两个键都空时不去重",
				intent: replyIntent{},
				want:   "",
			},
			{
				name:   "补充回复与常规回复分开记账",
				intent: replyIntent{SourceMessageID: "src-1", Supplementary: true},
				want:   "src-1" + supplementKeySuffix,
			},
		}
		for _, kc := range keyCases {
			t.Run(kc.name, func(t *testing.T) {
				assert.Equal(t, kc.want, kc.intent.dedupKey(), "去重键算错了")
			})
		}
	})
}

// srcSupplementRound 是一次 reply 工具调用（走真实的工具执行路径）。
type srcSupplementRound struct {
	// source 是本回合的来源消息 ID（Runtime 已知）。
	source string
	// quote 是模型填的 msg_id —— 补充回复时它通常指向一条**已经回过**的消息。
	quote string
	// supplement 是模型显式声明的「这是一次补充回复」。
	supplement bool
	// text 是回复正文。
	text string
}

// TestSupplementaryReplyStillWorks 验证「补充回复」这条上游出口没被去重削掉。
//
// 上游语义：MaiBot 允许对同一条 msg_id 再次调用 reply 来补充
// （reply.py:497-502 只是给 replyer 追加「别和上次重复」的提醒，**不拦下发送**）。
// 所以这里断言两条：
//   - 换个回合再引用同一条 msg_id ⇒ 照常发出（去重键是来源消息，不是引用目标）；
//   - 同一条来源消息上显式声明补充 ⇒ 也发得出去，且**引用**仍是模型给的 msg_id；
//     但同一次补充被重放两遍时仍然只发一次（出口不是无脑放行）。
func TestSupplementaryReplyStillWorks(t *testing.T) {
	cases := []struct {
		name      string
		rounds    []srcSupplementRound
		wantSends int
		wantQuote []string
	}{
		{
			// 老实现按目标 msg_id 硬去重 ⇒ 第二次会被判成「该消息已回复过」丢掉。
			name: "换个回合再引用同一条msg_id仍能补充",
			rounds: []srcSupplementRound{
				{source: "src-1", quote: "msg-old", text: "在的"},
				{source: "src-2", quote: "msg-old", text: "刚那句我再补一下"},
			},
			wantSends: 2,
			wantQuote: []string{"msg-old", "msg-old"},
		},
		{
			// 显式出口：同一条来源消息上声明补充 ⇒ 与常规回复分开记账 ⇒ 发得出去。
			name: "显式声明补充时同一条来源消息也能再发一句",
			rounds: []srcSupplementRound{
				{source: "src-1", quote: "msg-old", text: "在的"},
				{source: "src-1", quote: "msg-old", supplement: true, text: "补充一句"},
			},
			wantSends: 2,
			wantQuote: []string{"msg-old", "msg-old"},
		},
		{
			// 补充出口不是「关掉去重」：同一次补充被重放，仍然只发一次。
			name: "同一次补充被重放时仍然只发一次",
			rounds: []srcSupplementRound{
				{source: "src-1", quote: "msg-old", supplement: true, text: "补充一句"},
				{source: "src-1", quote: "msg-old", supplement: true, text: "补充一句"},
			},
			wantSends: 1,
			wantQuote: []string{"msg-old"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			engine, sender := newSrcDedupEngine(t, "src-supp-"+tc.name)

			for i, round := range tc.rounds {
				args := map[string]any{
					"reply_reference": round.text,
					"msg_id":          round.quote,
				}
				if round.supplement {
					args["supplement"] = true
				}
				// 每个回合一份独立的循环守卫，与 RunCycle 的做法一致。
				stop, _, used, err := engine.executeToolCalls(
					stdcontext.Background(),
					[]llmToolCall{{ID: "call-" + strconv.Itoa(i), Name: "reply", Args: args}},
					NewToolLoopGuard(0),
					round.source,
				)
				require.NoError(t, err, "reply 工具执行不应报错")
				require.True(t, stop, "reply 之后应当结束本回合")
				require.Equal(t, []string{"reply"}, used, "reply 应被记入本回合用过的工具")
			}

			assert.Equal(t, tc.wantSends, sender.count(), "实际发送次数与预期不符")
			assert.Equal(t, tc.wantQuote, sender.quotes(), "引用应始终按模型给的 msg_id 透传")
		})
	}
}
