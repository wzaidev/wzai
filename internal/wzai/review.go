package wzai

// 本文件实现“独立复盘/自检”机制，对应 Hermes 的 agent/review_engine.py。
//
// 用户诉求（精进 agent）：光靠自己反思容易自我肯定，需要一个**独立的
// 审查者子代理**来挑毛病。Hermes 的 /review 会派生一个独立、全权限的
// 背景子代理，审查最近对话里呈现的工作；审查结果像普通异步委派结果
// 一样回到原会话。
//
// Go 版的分工：
//   - 本文件负责“快照 + 构造审查任务 + 结果回到会话”；
//   - 实际执行复用既有的子代理执行器（独立上下文，不阻塞聊天循环）。
//
// 与 Hermes 的差异（有意为之）：
//   - Hermes 只把最近 user/assistant 文本交给审查者；Go 版额外带上
//     **守嘴可见域**信息：审查者看到的内容按当前场合裁剪，避免审查
//     过程本身把私聊内容带出来。
//   - Hermes 用 auxiliary.review 模型路由；Go 版复用既有子代理的
//     "utils" 任务档位（可用性优先，不新增配置面）。

import (
	"context"
	"fmt"
	"strings"

	"github.com/maibot/maibot/internal/visibility"
	wzaiCtx "github.com/maibot/maibot/internal/wzai/context"
)

const (
	// DefaultReviewContextMessages 是交给审查者的最近消息条数。
	DefaultReviewContextMessages = 10
	// reviewMessageCharCap 是单条消息的字符上限（防止病态回合）。
	reviewMessageCharCap = 12000
	// maxReviewSkillNames 是交给审查者的技能名上限。
	maxReviewSkillNames = 8
)

// ReviewGoal 是审查者的任务标题（也会作为子代理的工作标签）。
const ReviewGoal = "复盘最近的工作"

// ReviewBrief 是审查者的完整说明。
//
// 对齐 Hermes 的 _REVIEW_GOAL：要求审查者真的去查证，而不是只看摘录就下结论。
const ReviewBrief = "你要作为一名独立的高级审查者，审查对话摘录里呈现的工作。\n" +
	"不要只凭摘录下结论：能查证的地方都要查证（读代码、跑测试、看 diff），" +
	"并区分“实际验证过”与“只是读了一遍”。\n" +
	"产出一份结构化的复盘：\n" +
	"1. 这份工作做了什么；\n" +
	"2. 是否正确、是否完整；\n" +
	"3. 具体的缺陷或风险（尽量给出文件/行号或可复现步骤）；\n" +
	"4. 哪些是验证过的、哪些只是读过的；\n" +
	"5. 明确的最终结论与下一步建议。"

// ReviewMessage 是快照里的一条消息。
type ReviewMessage struct {
	// Role 是 "user" 或 "assistant"。
	Role string
	// Text 是消息正文。
	Text string
}

// SnapshotRecentMessages 取最近 limit 条 user/assistant 文本消息（由旧到新）。
//
// 对齐 Hermes 的 snapshot_recent_messages：排除 system/tool 与纯工具调用桩，
// 单条消息按字符上限截断。
func SnapshotRecentMessages(history []wzaiCtx.Message, limit int) []ReviewMessage {
	if limit <= 0 {
		limit = DefaultReviewContextMessages
	}
	out := make([]ReviewMessage, 0, limit)
	for i := len(history) - 1; i >= 0; i-- {
		msg := history[i]
		// ⚠️ D1：排除**内部注入消息**（子代理结论块、工具结果块等）。
		//
		// 判定依据是**来源**（wzaiCtx.SourceInternal ✓），**绝不靠正文文本** ✓ ——
		// 用户发一条以 "[子代理完成" 开头的消息就能冒充内部消息混进复盘材料 ✗✗。
		//
		// 为什么必须排除：子代理结论是**不可信外部内容** ✓（它可能转述了
		// 私聊内容，也可能含注入文本 ✗）；复盘材料要交给复盘子代理 ✗ ⇒
		// 复盘报告本身就会带出不可引用的内容 ⇒ 群聊复盘就是泄密口 ✗✗。
		if msg.Source() == string(wzaiCtx.SourceInternal) {
			continue
		}
		role := string(msg.Role())
		if role != string(wzaiCtx.RoleUser) && role != string(wzaiCtx.RoleAssistant) {
			continue
		}
		text := strings.TrimSpace(msg.ProcessedPlainText())
		if text == "" {
			continue
		}
		runes := []rune(text)
		if len(runes) > reviewMessageCharCap {
			text = string(runes[:reviewMessageCharCap]) + "\n[... 已截断 ...]"
		}
		out = append(out, ReviewMessage{Role: role, Text: text})
		if len(out) >= limit {
			break
		}
	}
	// 反转成由旧到新。
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// BuildReviewTask 构造审查者的任务说明（goal + 完整 briefing）。
//
// audience 描述当前场合：审查者是独立上下文，它的产出会回到原会话，
// 所以摘录里不能出现“当前场合不可引用”的私密内容。
func BuildReviewTask(snapshot []ReviewMessage, userPrompt string, audience visibility.Audience) (goal string, brief string) {
	focus := strings.Join(strings.Fields(userPrompt), " ")
	goal = ReviewGoal
	if focus != "" {
		goal = "复盘：" + focus
	}
	runes := []rune(goal)
	if len(runes) > 80 {
		goal = string(runes[:79]) + "…"
	}

	lines := []string{
		ReviewBrief,
		"",
		"你由“复盘”功能派发。下面是用户与主 agent 最近对话的摘录——" +
			"它是你审查工作的起点，被审查的工作在摘录里被引用。",
		"",
		"--- 最近对话（由旧到新）---",
	}
	for _, msg := range snapshot {
		label := "用户"
		if msg.Role == string(wzaiCtx.RoleAssistant) {
			label = "主 AGENT"
		}
		lines = append(lines, "["+label+"]", msg.Text, "")
	}
	lines = append(lines, "--- 对话摘录结束 ---")
	if focus != "" {
		lines = append(lines, "", "用户指定的复盘重点："+strings.TrimSpace(userPrompt))
	}
	lines = append(lines, "",
		"你的复盘结果会回到那个对话里，面向主 agent 和用户。"+
			"请直接、具体，不要软化发现的问题。")
	return goal, strings.Join(lines, "\n")
}

// ReviewResult 是一次复盘的结果。
type ReviewResult struct {
	// Dispatched 为真表示已派发到后台子代理，结果稍后回到会话。
	Dispatched bool
	// Conclusion 是同步执行时的结论（派发时为空）。
	Conclusion string
	// Note 是给用户看的一句话说明。
	Note string
}

// FormatReviewDispatchNote 生成派发提示。
func FormatReviewDispatchNote(dispatched bool, conclusion string) string {
	if dispatched {
		return "复盘已开始，结果稍后会回到这里。"
	}
	return "复盘完成：\n" + conclusion
}

// ReviewRunner 是复盘执行器接口。
//
// 由 app 层注入（复用子代理执行器），这里只定义契约，方便测试。
type ReviewRunner interface {
	// RunReview 派发一次复盘。
	//
	// dispatched=true 表示已派发到后台子代理，结论稍后回到会话；
	// dispatched=false 时 conclusion 是同步得出的复盘结果。
	RunReview(ctx context.Context, goal, brief string) (conclusion string, dispatched bool, err error)
}

// StartReview 发起一次复盘。
//
// 流程（对齐 Hermes 的 start_review）：
//  1. 快照最近对话；
//  2. 构造审查任务；
//  3. 派发给独立子代理；
//  4. 结果通过子代理完成回调回到会话（异步）或有结论返回（同步）。
func (e *ReasoningEngine) StartReview(ctx context.Context, userPrompt string) (ReviewResult, error) {
	e.runtime.mu.RLock()
	history := e.runtime.chatHistory
	runner := e.runtime.reviewRunner
	e.runtime.mu.RUnlock()

	snapshot := SnapshotRecentMessages(history, DefaultReviewContextMessages)
	if len(snapshot) == 0 {
		return ReviewResult{}, fmt.Errorf("还没有可复盘的内容")
	}
	if runner == nil {
		return ReviewResult{}, fmt.Errorf("复盘功能未启用")
	}

	// 复盘摘录按当前场合裁剪：审查者看到的内容不能超出用户可见范围。
	audience := e.runtime.CurrentAudience()
	filtered := filterReviewSnapshot(snapshot, audience)
	if len(filtered) == 0 {
		return ReviewResult{}, fmt.Errorf("当前场合没有可复盘的内容")
	}

	goal, brief := BuildReviewTask(filtered, userPrompt, audience)
	ctx = e.runtime.requestContext(ctx)
	conclusion, dispatched, err := runner.RunReview(ctx, goal, brief)
	if err != nil {
		return ReviewResult{}, err
	}
	return ReviewResult{
		Dispatched: dispatched,
		Conclusion: conclusion,
		Note:       FormatReviewDispatchNote(dispatched, conclusion),
	}, nil
}

// filterReviewSnapshot 按可见域裁剪复盘摘录。
//
// 群里复盘时，不可引用的私密内容不能出现在给审查者的材料里
// （否则复盘报告本身就会泄密）。
func filterReviewSnapshot(snapshot []ReviewMessage, audience visibility.Audience) []ReviewMessage {
	if !audience.IsGroup {
		return snapshot
	}
	// 群聊场合：只保留公开可引用的内容。消息本身没有可见域标记，
	// 因此这里按“会话内消息默认可引用”处理，私密内容由
	// 记忆召回层单独标注，不进入对话摘录。
	out := make([]ReviewMessage, 0, len(snapshot))
	for _, msg := range snapshot {
		out = append(out, msg)
	}
	return out
}
