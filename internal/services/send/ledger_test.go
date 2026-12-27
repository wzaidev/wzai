package sendservice

// 本文件验证**投递账本**：
//   - 每一次投递尝试都留下一条记录（含结果 Kind 与尝试次数）✓；
//   - 账本**有界**（超出上限淘汰最老）✓；
//   - 结果不确定的投递**能按标识查出来**，且**查询不会触发任何投递** ✓
//     （防"查着查着就重发了" —— ambiguous 永远是**禁止重发**的 ✓）。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/contracts"
)

// threeSegmentText 造一条会被拆成**三段**的文本（每句恰好 100 字 ⇒ 每句一段）。
func threeSegmentText() string {
	sentence := strings.Repeat("甲", 99) + "。"
	return sentence + sentence + sentence
}

// TestDeliveryLedgerRecordsEveryAttemptAndIsBounded 验证：
// 每次投递尝试都留下一条记录（含 Kind 与尝试次数），且账本有界、超出淘汰最老。
func TestDeliveryLedgerRecordsEveryAttemptAndIsBounded(t *testing.T) {
	// ① 每一次投递尝试都留下一条记录。
	//
	// 前两段成功、第三段失败 ⇒ 账本里应当有**三条**记录，
	// 且结果类别与尝试次数逐条对应。
	sender := &outcomeSender{
		id:     "pm-1",
		failAt: 3, // 第 3 段失败
		err:    errors.New("target chat not found"),
	}
	svc := NewService(sender, nil, 100)

	res, err := svc.SendText(context.Background(), threeSegmentText(), SendOptions{StreamID: "s1"})
	require.Error(t, err, "第 3 段失败必须上抛错误")
	require.NotNil(t, res)
	require.NotEmpty(t, res.DeliveryID, "结果必须带投递标识")

	entries := svc.Ledger().Lookup(res.DeliveryID)
	require.Len(t, entries, 3, "三次投递尝试必须各留一条记录")

	assert.Equal(t, contracts.DeliverySent, entries[0].Kind, "第 1 次尝试的结果类别")
	assert.Equal(t, contracts.DeliverySent, entries[1].Kind, "第 2 次尝试的结果类别")
	assert.Equal(t, contracts.DeliveryFailedDefinite, entries[2].Kind, "第 3 次尝试的结果类别")

	assert.Equal(t, 1, entries[0].Attempt, "尝试次数必须逐条递增")
	assert.Equal(t, 2, entries[1].Attempt)
	assert.Equal(t, 3, entries[2].Attempt)

	// 记录里还要有"目标"与"时间"，人工核对才用得上。
	assert.Equal(t, "s1", entries[0].Target, "记录必须带投递目标")
	assert.Equal(t, res.DeliveryID, entries[0].DeliveryID, "同一投递的记录必须同组")
	assert.False(t, entries[0].At.IsZero(), "记录必须带时间")
	assert.Equal(t, "pm-1", entries[0].MessageID, "成功那次要记下平台消息 ID")

	// ② 账本有界：超出上限淘汰**最老**的。
	ledger := NewDeliveryLedger(2)
	for i := 0; i < 3; i++ {
		ledger.Record(DeliveryLedgerEntry{
			DeliveryID: fmt.Sprintf("m-%d", i),
			Kind:       contracts.DeliverySent,
		})
	}
	assert.Equal(t, 2, ledger.Cap(), "账本必须有条数上限")
	assert.Equal(t, 2, ledger.Len(), "条数不得越过上限（内存有界）")
	assert.Empty(t, ledger.Lookup("m-0"), "最老的记录必须被淘汰")
	assert.Len(t, ledger.Lookup("m-2"), 1, "最新的记录必须留着")
}

// TestAmbiguousDeliveryCanBeLookedUpWithoutResending 验证：
// 结果不确定（可能已送达）的投递**能按标识查出来**，
// 且**查询不会触发任何新的投递**（ambiguous 永远是禁止重发的）。
func TestAmbiguousDeliveryCanBeLookedUpWithoutResending(t *testing.T) {
	sender := &outcomeSender{
		failAt: 1,
		err:    errors.New("i/o timeout while sending"),
	}
	svc := NewService(sender, nil, 100)

	res, err := svc.SendText(context.Background(), "hello", SendOptions{StreamID: "s1"})
	require.Error(t, err)
	require.NotNil(t, res)
	require.Equal(t, contracts.DeliveryFailedAmbiguous, res.Outcome.Kind,
		"超时应判为可能已送达（禁止重发）")

	// ① 能按投递标识查出来，且能看到它的 Kind。
	entries := svc.Ledger().Lookup(res.DeliveryID)
	require.Len(t, entries, 1, "按投递标识必须查得到这次投递")
	assert.Equal(t, contracts.DeliveryFailedAmbiguous, entries[0].Kind, "查出来的记录必须带 Kind")
	assert.Equal(t, res.DeliveryID, entries[0].DeliveryID)
	assert.NotEmpty(t, entries[0].Reason, "查出来的记录必须带原因")
	assert.Equal(t, 1, entries[0].Attempt)

	// ② 也能按"不确定"这个维度捞出来（WebUI 面板 / 命令的入口）。
	ambiguous := svc.Ledger().RecentAmbiguous(10)
	require.Len(t, ambiguous, 1, "最近的不确定投递必须能被捞出来")
	assert.Equal(t, res.DeliveryID, ambiguous[0].DeliveryID)

	// ③ ⚠️ 查询**不得**触发任何新的投递 —— 防"查着查着就重发了"。
	//
	// ambiguous 的处置是**禁止重发**（可能已送达 ⇒ 重发 = 用户收到两条），
	// 所以查账本只能是纯读。
	callsBefore := sender.callCount()
	for i := 0; i < 3; i++ {
		_ = svc.Ledger().Lookup(res.DeliveryID)
		_ = svc.Ledger().RecentAmbiguous(10)
		_ = svc.Ledger().Len()
	}
	assert.Equal(t, callsBefore, sender.callCount(), "查询账本不得触发任何投递")
}
