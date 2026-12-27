package retry

// 续传路径：**只重发还没发出去的那几段**。
//
// 为什么需要它：整条重发在"部分投递"之后是**禁止**的
// （会重复送达已发出去的那些段 ⇒ 用户收到重复内容）。
// 但"什么都不做"又会让剩下的段**永远丢���**。
//
// ⇒ 正确的做法是**续传**：把还没发出去的那几段单独取出来重发，
// 已送达的段**一个字节都不碰** ✓。
//
// 口径对齐 Hermes：确定未投递才允许重发；部分投递 ⇒ 整条不可重发，
// 但**没送出去的部分仍要送达**（reference/hermes-agent-main/tools/bot_mode_dm.py:588-589
// 的 "Delivery remains pending or its outcome is unknown. Do not resend; receipt is retained." ——
// 不重发**整条**，但**回执要留着**）。
//
// 三条硬规则：
//
//  1. **正文不进 outcome** —— 正文只在 SegmentStaging 里；
//     outcome 只带 SegmentRef（序号/标识/长度）+ ResumeToken ✓。
//  2. **暂存缺失/过期 ⇒ 不可续传**（fail closed ⇒ 不重发、不猜内容）✓。
//  3. **续传只发剩下的段** —— 已送达的段（Segments 之前的）**绝不重发** ✓。

import (
	"context"
	"fmt"

	"github.com/maibot/maibot/internal/contracts"
)

// ResumePlan 是一次续传的**计划**（还没执行）。
type ResumePlan struct {
	// Resumable 表示这份计划**可以执行**（暂存还在、内容齐全）。
	//
	// false ⇒ **不能续传** ⇒ 调用方应当放弃（fail closed）✓。
	Resumable bool
	// Token 是暂存的 token（续传成功后应当 Drop 掉）。
	Token string
	// Bodies 是**还没发出去**的那几段的正文（顺序即段序）。
	//
	// ⚠️ 这些正文**只在内存里** —— 不进日志、不进 JSON ✓。
	Bodies []string
	// Refs 是对应的段引用（序号/标识/长度）。
	Refs []contracts.SegmentRef
	// Reason 是不可续传的原因（Resumable=false 时有效）。
	Reason string
}

// BuildResumePlan 根据一次失败的结构化结果，构造续传计划。
//
// ⚠️ 与"整条重发"互斥：调用方**先看** outcome.CanResend() ——
//   - CanResend()==true（确定没送到、且整条未发出）⇒ 走**整条重发**，
//     别再叠一次续传（否则同一段会被发两遍）；
//   - CanResend()==false（部分投递 / 结果不确定）⇒ 走**续传**，
//     只发"还没确认送达"的那几段。
//
// outcome 必须带 SegmentRefs + ResumeToken（否则压根不知道有哪些段、
// 也不知道去哪儿取正文）⇒ 直接判定不可续传 ✓。
//
// staging 为 nil 时使用进程级默认暂存（DefaultSegmentStaging）。
//
// 判定顺序：
//
//  1. outcome.CanResume() 为 false ⇒ 不可续传（缺 refs / 缺 token / 没有剩余段）；
//  2. 从暂存取回正文 —— 取不到（不存在/过期）⇒ 不可续传 ✓；
//  3. 取回来的正文条数与剩余段数**对不上** ⇒ 不可续传
//     （暂存被截断/串了 ⇒ 宁可放弃也不能发错内容）✓；
//  4. 否则 ⇒ 可续传，计划里只含**剩余段**的正文 ✓。
func BuildResumePlan(outcome contracts.DeliveryOutcome, staging *SegmentStaging) ResumePlan {
	if outcome.ResumeToken == "" {
		return ResumePlan{Reason: "没有续传 token（正文无处可取）"}
	}
	remaining := outcome.RemainingSegmentRefs()
	if len(remaining) == 0 {
		return ResumePlan{Reason: "没有剩余段（要么整条已送达，要么没有段信息）"}
	}
	if staging == nil {
		staging = DefaultSegmentStaging()
	}
	bodies, stagedRefs, err := staging.Get(outcome.ResumeToken)
	if err != nil {
		return ResumePlan{Reason: "分段正文暂存不可用（不存在或已过期）：" + err.Error()}
	}
	// token 必须与 outcome 里带的 refs **是同一批段** ⇒ 否则不续传
	//（token 与 refs 对不上 ⇒ 可能取到别的消息的正文 ⇒ 宁可放弃）。
	if !sameSegmentRefs(stagedRefs, outcome.SegmentRefs) {
		return ResumePlan{Reason: "续传 token 与段引用不匹配（不可续传）"}
	}
	// 暂存里是**全部**段；续传只要**剩下的**那些 ⇒ 按 Segments 切掉已送达的。
	if outcome.Segments > 0 {
		if outcome.Segments >= len(bodies) {
			return ResumePlan{Reason: "已送达段数不小于暂存段数（数据不一致，不可续传）"}
		}
		bodies = bodies[outcome.Segments:]
	}
	if len(bodies) != len(remaining) {
		return ResumePlan{
			Reason: fmt.Sprintf("暂存段数与剩余段数不符（暂存 %d 段 / 剩余 %d 段）",
				len(bodies), len(remaining)),
		}
	}
	return ResumePlan{
		Resumable: true,
		Token:     outcome.ResumeToken,
		Bodies:    bodies,
		Refs:      remaining,
	}
}

// sameSegmentRefs 判断两份段引用是否完全一致（序号/标识/长度）。
//
// 这是"token 与 refs 是不是同一批段"的校验 —— 不一致就 fail closed。
func sameSegmentRefs(a, b []contracts.SegmentRef) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Index != b[i].Index || a[i].ID != b[i].ID || a[i].Length != b[i].Length {
			return false
		}
	}
	return true
}

// ResumeSender 投递**剩余段**。
//
// 签名与"发一整条"一致（一个 session + 一串正文）——
// 因为续传在协议层就是"再发一条（只含剩下的内容）"。
type ResumeSender func(ctx context.Context, sessionID string, bodies []string) error

// Resume 按计划续传**剩下的段**。
//
// 规则：
//
//   - 计划不可续传 ⇒ 返回错误，**什么都不做** ✓；
//   - 续传成功后 **Drop** 掉暂存（回收内存）✓；
//   - 续传失败 ⇒ **保留**暂存（还能再试一次；TTL 到期自然清理）✓。
//
// ⚠️ 调用方必须保证：**用户不会先看到"失败"再收到消息** ——
// 也就是说，续传要在**回复链路内**同步完成，或者在**给出失败答复之前**完成。
// 后台异步续传会造成"先报错、后收到"，那比不续传更糟 ✓。
func Resume(ctx context.Context, sessionID string, plan ResumePlan, staging *SegmentStaging, sender ResumeSender) error {
	if !plan.Resumable {
		return fmt.Errorf("不可续传：%s", plan.Reason)
	}
	if sender == nil {
		return fmt.Errorf("不可续传：没有续传发送器")
	}
	if err := sender(ctx, sessionID, plan.Bodies); err != nil {
		// 失败 ⇒ 保留暂存（还能再试）。
		return fmt.Errorf("续传失败: %w", err)
	}
	if staging != nil {
		staging.Drop(plan.Token)
	}
	return nil
}
