package visibility

// 两轴模型（Recall 知道 / Quotable 可说）的正交性测试。
//
// 设计要点：这两条轴必须相互独立——纯硬过滤会让 agent 在群里显得失忆，
// 只做“可说”判定又会让私密内容漏嘴。因此测试必须逐例显式断言两个轴，
// 让表格本身记录下四种组合里哪些真的会出现。

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// twoAxisCase 描述一条内容在某个场合下的两轴期望值。
type twoAxisCase struct {
	name     string   // 用例名
	scope    Scope    // 内容可见域
	itemSess string   // 内容绑定会话（空=无归属）
	aud      Audience // 当前场合
	wantRec  bool     // 期望 Recall
	wantQuo  bool     // 期望 Quotable
}

// TestRecallAndQuotableAreIndependent 逐例断言 Recall 与 Quotable。
//
// 表格覆盖 public/session/private 三种可见域、群聊/私聊两类场合、
// 同会话/异会话/空会话三种归属，用来证明两轴不是同一个谓词。
func TestRecallAndQuotableAreIndependent(t *testing.T) {
	group := Audience{IsGroup: true, SessionID: "group-1", UserID: "u-bob"}
	dmAlice := Audience{IsGroup: false, SessionID: "dm-alice", UserID: "u-alice"}

	cases := []twoAxisCase{
		// public：处处可知道、处处可引用。
		{"public/群聊", ScopePublic, "s1", group, true, true},
		{"public/私聊", ScopePublic, "s1", dmAlice, true, true},
		{"public/空归属", ScopePublic, "", group, true, true},

		// session：本会话既可知道也可引用。
		{"session/同会话群聊", ScopeSession, "group-1", group, true, true},
		{"session/同会话私聊", ScopeSession, "dm-alice", dmAlice, true, true},

		// session：跨会话仍然知道（不失忆），但不能说（不漏嘴）。
		{"session/异会话群聊", ScopeSession, "group-9", group, true, false},
		{"session/异会话私聊", ScopeSession, "dm-bob", dmAlice, true, false},

		// private：群里知道但不能说——这是两轴模型存在的理由。
		{"private/群聊", ScopePrivate, "dm-alice", group, true, false},

		// private：本段私聊里可说。
		{"private/本段私聊", ScopePrivate, "dm-alice", dmAlice, true, true},
		// private：另一段私聊里知道但不能说。
		{"private/别段私聊", ScopePrivate, "dm-bob", dmAlice, true, false},

		// 无归属的绑定型内容：既不“知道”也不可说（脏数据兜底）。
		{"session/空归属群聊", ScopeSession, "", group, false, false},
		{"private/空归属群聊", ScopePrivate, "", group, false, false},
	}

	var sawRecallNotQuotable bool
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			gotRec := Recall(tc.scope, tc.itemSess, tc.aud)
			gotQuo := Quotable(tc.scope, tc.itemSess, tc.aud)

			assert.Equal(t, tc.wantRec, gotRec, "Recall 期望不符：%s", tc.name)
			assert.Equal(t, tc.wantQuo, gotQuo, "Quotable 期望不符：%s", tc.name)

			// 不变量：可说蕴含知道（Quotable ⇒ Recall）。
			// 反过来不成立——这正是“知道但不能说”的来源。
			if gotQuo {
				assert.True(t, gotRec, "可说必须可知（Quotable 蕴含 Recall）：%s", tc.name)
			}
			if gotRec && !gotQuo {
				sawRecallNotQuotable = true
			}
		})
	}

	// 核心断言：必须存在 Recall=true 且 Quotable=false 的用例。
	// 如果把两者合并成一个谓词，这条断言就会失败——正是本测试要防的回归。
	assert.True(t, sawRecallNotQuotable,
		"必须存在“知道但不可说”的用例，否则两轴被错误合并")
}

// TestAccessOwnTracksOwnership 验证 Own 只在“归属人就是当前说话人”时为真。
//
// Own 只影响“能不能确认我们私下聊过”，不影响 Recall/Quotable；
// 因此归属为空或说话人为空时一律为假（避免把无关内容算成“你的私事”）。
func TestAccessOwnTracksOwnership(t *testing.T) {
	group := Audience{IsGroup: true, SessionID: "group-1", UserID: "u-alice"}
	dmAlice := Audience{IsGroup: false, SessionID: "dm-alice", UserID: "u-alice"}
	noUser := Audience{IsGroup: true, SessionID: "group-1"}

	cases := []struct {
		name    string
		scope   Scope
		owner   string
		aud     Audience
		wantOwn bool
	}{
		{"群聊/归属人是当前说话人", ScopePrivate, "u-alice", group, true},
		{"私聊/归属人是当前说话人", ScopePrivate, "u-alice", dmAlice, true},
		{"群聊/归属人是别人", ScopePrivate, "u-bob", group, false},
		{"群聊/归属人为空", ScopePrivate, "", group, false},
		{"群聊/说话人为空", ScopePrivate, "u-alice", noUser, false},
		{"群聊/双方都为空", ScopePrivate, "", noUser, false},
		{"public/归属人是当前说话人", ScopePublic, "u-alice", group, true},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			acc := AccessOfOwned(tc.scope, "group-1", tc.owner, tc.aud)
			assert.Equal(t, tc.wantOwn, acc.Own, "Own 期望不符：%s", tc.name)

			// Own 与两轴解耦：public 内容永远可说，但 Own 仍按归属判定。
			if tc.scope == ScopePublic {
				assert.True(t, acc.Recall)
				assert.True(t, acc.Quotable)
			}
		})
	}
}
