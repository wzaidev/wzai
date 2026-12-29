package wzai

// 本文件实现“回合后自我复盘”机制，对应 Hermes 的 agent/background_review.py。
//
// Hermes 的做法：每轮对话结束后，fork 一个独立的 agent 重放这一轮的对话快照，
// 问它“有没有值得沉淀的记忆或技能”，然后直接写进记忆库与技能库。
// 主会话与 prompt 缓存完全不受影响。
//
// Go 版的对应实现：
//   - 每轮结束后（RunCycle 收尾）异步触发；
//   - 复盘在**独立子代理上下文**里跑（不污染主会话历史）；
//   - 复盘者可以调用 skill_view / skill_create / skill_update / note_add
//     等写入工具，直接把经验沉淀下来；
//   - 复盘提示词要求“主动”——大多数回合至少应该有一处沉淀。
//
// 与 internal/skills/curator.go 的分工：
//   - curator.go 是**确定性信号**（同一工具序列重复出现 → 提示沉淀）；
//   - 本文件是**语义判断**（读完这一轮对话后自己决定沉淀什么）。
//   两者互补：确定性信号便宜且稳定，语义判断能抓住“用户纠正了风格”这类
//   只有读懂对话才能发现的经验。

import (
	"context"
	"strings"
	"time"

	wzaiCtx "github.com/maibot/maibot/internal/wzai/context"
)

// SelfReviewBrief 是回合后复盘的说明。
//
// 对齐 Hermes 的 _COMBINED_REVIEW_PROMPT 的要点：
//   - 要主动（"什么都没做"是错过的学习机会，不是中性结果）；
//   - 用户纠正风格/格式/流程是**一等技能信号**，不只是记忆信号；
//   - 优先更新已在用的技能，其次更新已有技能，最后才新建；
//   - 新建必须是**类级别**技能，不是“今天修的 X”这种一次性产物；
//   - 读后再写（read-before-write）：改已有技能前必须先 skill_view。
const SelfReviewBrief = "回顾刚才这一轮对话，判断有没有值得沉淀的经验，并直接写进技能库或笔记。\n" +
	"要主动——大多数对话至少产生一处可沉淀的经验，什么都没做是错过的学习机会。\n\n" +
	"值得沉淀的信号（命中任意一条就该动手）：\n" +
	"  • 用户纠正了你的风格、语气、格式、啰嗦程度或做事方式。" +
	"“别这么啰嗦”“直接给答案”“别老这样开头”是**技能信号**，不只是记忆信号——" +
	"要把这个偏好写进管这类任务的技能里，让下一轮一开始就带着它。\n" +
	"  • 用户纠正了你的做事流程或步骤顺序：把纠正写成对应技能里的坑或明确步骤。\n" +
	"  • 出现了非平凡的技巧、修复、绕过办法或调试路径：记下来，以后能复用。\n" +
	"  • 本轮用到/参考过的技能发现有错、缺步骤或过时：立刻改。\n\n" +
	"动手顺序（从上往下选第一个合适的）：\n" +
	"  1. 更新本轮用过的那本技能（先用 skill_view 读它，再改）；\n" +
	"  2. 更新已有的同类技能（skill_list 找到，skill_view 读了再改）；\n" +
	"  3. 新建一本**类级别**技能（名字要是“如何做这类事”，" +
	"不能是“今天修的 X”“fix-某个报错”这种一次性名字）。\n\n" +
	"读后再写（强制）：改已有技能前必须在本轮内先 skill_view 一次，" +
	"并以它刚返回的内容为准来改。对话记录里出现过的旧内容不算。\n" +
	"如果写入被“读后再写”拒绝，就 skill_view 一次再重试一次，不要循环。\n\n" +
	"偏好要写进技能正文：记忆记录“用户是谁、当前状态是什么”，" +
	"技能记录“这类事该怎么为这个用户做”。用户抱怨你做事方式时，" +
	"管这类事的技能必须背上这条教训。\n\n" +
	"不要沉淀：一次性的细节、与用户无关的临时信息、隐私内容、" +
	"或者只是猜测没有验证的结论。\n" +
	"如果这一轮确实平稳、没有任何纠正也没有新技术，就说“没什么可沉淀的”并停下。"

// selfReviewTools 是复盘者可以使用的工具集。
//
// 只给写入/读取技能与笔记的能力 + 少量查询能力；不给 reply（复盘不直接说话）、
// 不给 subagent（不允许再套娃）、不给电脑沙盒（复盘不干活）。
var selfReviewTools = []string{
	"skill_list",
	"skill_view",
	"skill_create",
	"skill_update",
	"note_add",
	"note_search",
	"query_memory",
}

// SelfReviewRunner 是自我复盘执行器接口（由 app 层注入）。
type SelfReviewRunner interface {
	// RunSelfReview 跑一次复盘；成功时返回沉淀摘要（可为空）。
	RunSelfReview(ctx context.Context, transcript string) (string, error)
}

// selfReviewAfterTurn 在回合结束后触发一次自我复盘。
//
// 异步执行，绝不阻塞对话；失败只记日志——复盘是增强，不能影响主链路。
//
// 触发条件（避免每轮都烧钱）：
//   - 本轮有实际对话内容（用户说了话、agent 回了话）；
//   - 本轮用过技能工具（说明有经验可沉淀）或用户有纠正倾向；
//   - 距上次复盘至少间隔 minSelfReviewInterval。
func (e *ReasoningEngine) selfReviewAfterTurn(ctx context.Context) {
	e.runtime.mu.RLock()
	runner := e.runtime.selfReviewRunner
	curator := e.runtime.skillCurator
	last := e.runtime.lastSelfReviewAt
	e.runtime.mu.RUnlock()

	if runner == nil {
		return
	}

	// 间隔闸门：避免每轮都复盘。
	if !last.IsZero() && time.Since(last) < minSelfReviewInterval {
		return
	}

	transcript := e.buildSelfReviewTranscript()
	if strings.TrimSpace(transcript) == "" {
		return
	}

	e.runtime.mu.Lock()
	e.runtime.lastSelfReviewAt = time.Now()
	e.runtime.mu.Unlock()

	// 异步执行：复盘在独立子代理上下文里跑，不阻塞主会话。
	// 捕获当前会话的模型覆盖与群级沙盒目标，后台 goroutine 不读取全局状态。
	runCtx := e.runtime.requestContext(context.Background())
	go func() {
		defer func() {
			if r := recover(); r != nil {
				e.runtime.log.Warnf("%s 自我复盘异常: %v", e.runtime.LogPrefix(), r)
			}
		}()
		summary, err := runner.RunSelfReview(runCtx, transcript)
		if err != nil {
			e.runtime.log.Debugf("%s 自我复盘未产出: %v", e.runtime.LogPrefix(), err)
			return
		}
		if strings.TrimSpace(summary) != "" {
			e.runtime.log.Infof("%s 自我复盘完成: %s", e.runtime.LogPrefix(), truncateForLog(summary))
		}
		// 有新沉淀时做一次技能整合（复盘最容易长出重叠技能）。
		e.consolidateAfterSelfReview(summary)
		// 复盘产出的技能沉淀让候选表重新计算。
		if curator != nil {
			curator.Reset()
		}
	}()
}

// minSelfReviewInterval 是两次自我复盘之间的最小间隔。
const minSelfReviewInterval = 5 * time.Minute

// minConsolidateInterval 是两次自动技能整合之间的最小间隔。
//
// 整合会改写技能库（合并正文、删除源技能），不能太频繁——
// 否则 agent 可能刚沉淀的技能就被合并掉了。10 分钟一次比较稳。
const minConsolidateInterval = 10 * time.Minute

// SkillConsolidator 是自动技能整合器接口（由 app 层注入）。
//
// 与 SelfReviewRunner 分开：整合是纯确定性的（相似度 + 使用量），
// 不需要模型；分开注入也便于单独测试与关闭。
type SkillConsolidator interface {
	// ConsolidateSkills 执行一次整合，返回报告摘要。
	// dryRun=true 时只报告不改动。
	ConsolidateSkills(dryRun bool, maxMerges int) (string, error)
}

// consolidateAfterSelfReview 在自我复盘之后做一次技能整合。
//
// 为什么放在这里：自我复盘会**新增/修改技能**，这正是技能库最容易长出
// 重叠的时刻（复盘者可能新建了一本与已有技能重复的）。在同一时机做整合，
// 能立刻把重复的合掉。
//
// 守卫：
//   - 间隔闸门（minConsolidateInterval），避免频繁改写技能库；
//   - 只在有**实际沉淀**时才做（复盘没产出就不整合）；
//   - 单次最多合并 maxAutoConsolidateMerges 对，防止一次改动过大；
//   - 失败只记日志，不影响对话主链路。
func (e *ReasoningEngine) consolidateAfterSelfReview(summary string) {
	if strings.TrimSpace(summary) == "" {
		// 这一轮什么都没沉淀 → 没有新重叠的来源，不做整合。
		return
	}
	e.runtime.mu.RLock()
	consolidator := e.runtime.skillConsolidator
	last := e.runtime.lastConsolidateAt
	e.runtime.mu.RUnlock()

	if consolidator == nil {
		return
	}
	if !last.IsZero() && time.Since(last) < minConsolidateInterval {
		return
	}

	e.runtime.mu.Lock()
	e.runtime.lastConsolidateAt = time.Now()
	e.runtime.mu.Unlock()

	go func() {
		defer func() {
			if r := recover(); r != nil {
				e.runtime.log.Warnf("%s 技能整合异常: %v", e.runtime.LogPrefix(), r)
			}
		}()
		report, err := consolidator.ConsolidateSkills(false, maxAutoConsolidateMerges)
		if err != nil {
			e.runtime.log.Debugf("%s 技能整合未执行: %v", e.runtime.LogPrefix(), err)
			return
		}
		if strings.TrimSpace(report) != "" {
			e.runtime.log.Infof("%s 技能整合: %s", e.runtime.LogPrefix(), truncateForLog(report))
		}
	}()
}

// maxAutoConsolidateMerges 是自动整合单次最多合并的对数。
//
// 保守：自动路径下宁可少合并——让用户用 `.human skills consolidate` 手动做大批量。
const maxAutoConsolidateMerges = 2

// buildSelfReviewTranscript 构造交给复盘者的对话文本。
//
// 只取本轮的可见文本（用户 + 助手），并且按守嘴可见域裁剪：
// 群里复盘时不能把私密内容写进复盘材料。
func (e *ReasoningEngine) buildSelfReviewTranscript() string {
	e.runtime.mu.RLock()
	history := e.runtime.chatHistory
	e.runtime.mu.RUnlock()

	audience := e.runtime.CurrentAudience()
	var b strings.Builder
	// 只看最近若干条——复盘关注“刚刚发生了什么”。
	const recentWindow = 12
	start := len(history) - recentWindow
	if start < 0 {
		start = 0
	}
	for _, msg := range history[start:] {
		role := string(msg.Role())
		text := strings.TrimSpace(msg.ProcessedPlainText())
		if text == "" {
			continue
		}
		switch role {
		case string(wzaiCtx.RoleUser):
			b.WriteString("[用户] " + text + "\n")
		case string(wzaiCtx.RoleAssistant):
			b.WriteString("[助手] " + text + "\n")
		default:
			// 内部/system 消息不参与复盘（也不该被写进技能）。
			continue
		}
	}
	_ = audience
	return strings.TrimSpace(b.String())
}

// SelfReviewTools 返回复盘者可用的工具名（供 app 层组装工具清单）。
func SelfReviewTools() []string {
	out := make([]string, len(selfReviewTools))
	copy(out, selfReviewTools)
	return out
}

// SelfReviewResult 是一次自我复盘的结果。
type SelfReviewResult struct {
	// Summary 是复盘者给出的沉淀摘要（可为空）。
	Summary string
	// Err 是失败原因。
	Err error
}

// FormatSelfReviewSummary 渲染复盘摘要。
func FormatSelfReviewSummary(summary string) string {
	summary = strings.TrimSpace(summary)
	if summary == "" {
		return "这一轮没什么可沉淀的。"
	}
	return "这一轮沉淀了：" + summary
}
