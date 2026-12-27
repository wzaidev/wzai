package maisaka

// 本文件实现上下文压缩（对应 Hermes agent/conversation_compression.py 的
// 三段式：prune old tool results → pick boundary → structured summary）。
//
// 为什么分三段：
//  1. prune：先把已经很旧的工具结果裁短。这一步不需要模型调用，最便宜，
//     而且工具结果通常占上下文的大头。
//  2. boundary：按“计入上下文的真实消息条数”从尾部往前数，找到一个切分点。
//     边界之前的原文被压成一条常驻状态摘要，边界之后原样保留。
//  3. summary：用 ConversationState（topics/background/progress/pending/
//     agreements）结构化输出，校验失败就整体放弃压缩——绝不写半成品状态。
//
// 与 Hermes 的差异（有意为之）：Hermes 在 50% 上下文占用时触发；本项目在
// **配置了模型上下文窗口**（RuntimeOptions.ContextLength > 0）时按 token 占用
// 触发（阈值见 ComputeThresholdTokens），窗口未知时才回退到按消息条数
// 触发（见 ShouldCompactContext）。
//
// 另有一条**零延迟**路径：当占用进入阈值前 12% 的带宽时，后台 goroutine
// 预先算好结构化摘要（compaction_prepared.go）；真正达到阈值时直接采用那份
// 预备摘要，不再发起第二次模型调用。预备摘要失效（历史被改动）时回退到
// 现场压缩。

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/maibot/maibot/internal/agent"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/llm"
	maisakaCtx "github.com/maibot/maibot/internal/maisaka/context"
)

const (
	// CompactionTriggerRatio 是触发压缩的上下文占用比例（对齐 Hermes 的 50%）。
	CompactionTriggerRatio = 0.5
	// minMessagesForCompaction 低于该条数不做压缩（压缩收益不抵风险）。
	minMessagesForCompaction = 12
	// maxCompactedToolResultRunes 是 prune 阶段保留的工具结果字符数上限。
	maxCompactedToolResultRunes = 600
)

// ShouldCompactContext 判断是否应触发上下文压缩。
//
// 按“计入上下文的真实消息条数 / 上限”计算占用；达到触发比例即返回 true。
// Hermes 用 token 数，这里用消息条数——两者都是单调量，行为一致。
func ShouldCompactContext(contextSize, maxContextSize int) bool {
	if maxContextSize <= 0 || contextSize < minMessagesForCompaction {
		return false
	}
	return float64(contextSize) >= float64(maxContextSize)*CompactionTriggerRatio
}

// PruneToolResults 把边界之前过长的工具结果裁短（不需要模型调用）。
//
// 返回新的消息切片：边界之后的原样保留；边界之前超长的 ToolResultMessage
// 被替换成只保留头尾的截断版本，降低后续摘要的输入成本。
func PruneToolResults(history []maisakaCtx.Message, boundary int) []maisakaCtx.Message {
	if boundary <= 0 || boundary > len(history) {
		return history
	}
	out := make([]maisakaCtx.Message, len(history))
	copy(out, history)
	for i := 0; i < boundary; i++ {
		tr, ok := out[i].(*maisakaCtx.ToolResultMessage)
		if !ok {
			continue
		}
		out[i] = pruneToolResult(tr)
	}
	return out
}

// pruneToolResult 返回裁剪后的工具结果副本（不改原对象，避免影响别处引用）。
func pruneToolResult(tr *maisakaCtx.ToolResultMessage) maisakaCtx.Message {
	runes := []rune(tr.Content)
	if len(runes) <= maxCompactedToolResultRunes {
		return tr
	}
	head := maxCompactedToolResultRunes / 2
	tail := maxCompactedToolResultRunes - head
	pruned := string(runes[:head]) +
		fmt.Sprintf("\n...(已裁剪 %d 字符)...\n", len(runes)-maxCompactedToolResultRunes) +
		string(runes[len(runes)-tail:])
	clone := *tr
	clone.Content = pruned
	return &clone
}

// CompactionResult 是一次压缩的产物。
type CompactionResult struct {
	// Summary 是可注入上下文的滚动状态文本（空表示压缩失败）。
	Summary string
	// State 是结构化的摘要状态。
	State maisakaCtx.ConversationState
	// Boundary 是切分点：history[:Boundary] 被压缩。
	Boundary int
	// Pruned 表示是否执行过工具结果裁剪。
	Pruned bool
}

// CompactionRequest 是一次压缩的输入。
type CompactionRequest struct {
	History        []maisakaCtx.Message
	MaxContextSize int
	// MaxSummaryChars 限制摘要文本长度（0 表示不限制）。
	MaxSummaryChars int
	// Now 用于摘要消息时间戳。
	Now time.Time
}

// BuildCompactionInput 把边界之前的消息编码为供模型阅读的“资料”。
//
// 只保留可续接对话的事实：去掉模型内部推理与不可见块（复用
// MessageTextForCompaction 的语义），逐条编成 JSON 行，避免重放工具调用。
func BuildCompactionInput(history []maisakaCtx.Message) string {
	if len(history) == 0 {
		return ""
	}
	lines := make([]string, 0, len(history))
	for _, msg := range history {
		text := strings.TrimSpace(maisakaCtx.MessageTextForCompaction(msg))
		if text == "" {
			continue
		}
		lines = append(lines, text)
	}
	return strings.Join(lines, "\n")
}

// FindCompactionBoundary 返回压缩切分点：保留尾部约一半的上下文消息。
//
// 与 SelectLLMContextMessages 的区别：这里不丢弃中段，而是把中段压成摘要；
// 因此边界按“要保留多少条原文”算，而不是“上限多少条”。
func FindCompactionBoundary(history []maisakaCtx.Message, maxContextSize int) int {
	if len(history) == 0 {
		return 0
	}
	keep := maxContextSize / 2
	if keep < 5 {
		keep = 5
	}
	kept := 0
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].CountInContext() {
			kept++
		}
		if kept >= keep {
			return i
		}
	}
	return 0
}

// ApplyCompaction 把摘要插到边界之前，返回可直接用于下一轮的历史。
//
// 规则：边界之前的原文全部丢弃，只留一条 ContextSummaryMessage（常驻状态）；
// 边界之后的原文逐条保留。任何已存在的旧摘要都会被替换，避免摘要层层叠加。
func ApplyCompaction(history []maisakaCtx.Message, boundary int, summary string, now time.Time) []maisakaCtx.Message {
	if strings.TrimSpace(summary) == "" || boundary <= 0 || boundary > len(history) {
		return history
	}
	out := make([]maisakaCtx.Message, 0, len(history)-boundary+1)
	out = append(out, maisakaCtx.NewContextSummaryMessage(summary, now))
	for i := boundary; i < len(history); i++ {
		if _, isSummary := history[i].(*maisakaCtx.ContextSummaryMessage); isSummary {
			continue
		}
		out = append(out, history[i])
	}
	return out
}

// ValidateAndCleanSummary 校验模型输出的摘要并截断到上限长度。
//
// 校验沿用 ConversationState 的严格规则（拒绝未知字段、拒绝全空），
// 超长时按字符数截断——宁可短摘要也不要带着超长摘要进上下文。
func ValidateAndCleanSummary(raw string, maxChars int) (string, maisakaCtx.ConversationState, error) {
	state, err := maisakaCtx.ValidateConversationState(raw)
	if err != nil {
		return "", maisakaCtx.ConversationState{}, err
	}
	rendered := state.Render()
	if maxChars > 0 {
		runes := []rune(rendered)
		if len(runes) > maxChars {
			rendered = string(runes[:maxChars]) + "\n...(摘要已截断)"
		}
	}
	return rendered, state, nil
}

// BuildCompactionPrompt 构造让模型输出 ConversationState 的提示词。
//
// 字段顺序与 StateLabels 一致，方便模型对齐；明确要求“没有信息就跳过该字段”，
// 并禁止臆造。
func BuildCompactionPrompt() string {
	return "你是对话上下文压缩器。下面是把较早对话编码成的一条条资料。\n" +
		"请把它们压缩成一份可以直接接续对话的状态摘要，只输出一个 JSON 对象，不要输出其它任何内容。\n" +
		"字段（缺信息的字段请留空数组，不要臆造）：\n" +
		"  topics     : 当前在聊的话题\n" +
		"  background : 理解这些话题所必需的关键背景（人物、约束、前提）\n" +
		"  progress   : 已经得到的进展与结论\n" +
		"  pending    : 尚未完成的待办与未答问题\n" +
		"  agreements : 与用户达成的约定（称呼、格式、禁忌等）\n" +
		"要求：每条一句话、独立可读；保留实体名称、数字、路径、版本号等原始事实；总长度尽量精简。\n" +
		"输出示例：{\"topics\":[\"...\"],\"background\":[],\"progress\":[],\"pending\":[],\"agreements\":[]}"
}

// ---------- 运行时接线 ----------

const (
	// compactionInputMaxRunes 限制送进压缩模型的资料长度，避免压缩本身爆上下文。
	compactionInputMaxRunes = 24000
	// compactionCallTimeout 是压缩模型调用的硬超时。
	compactionCallTimeout = 45 * time.Second
)

// compactHistoryIfNeeded 在每轮推理结束后执行历史后处理 + 结构化压缩。
//
// 对应 Hermes 的 turn_context_compaction：
//   - 先做结构规范化与裁切（ProcessChatHistoryAfterCycle）；
//   - 被裁掉的原文不再静默丢弃，而是压成一条常驻 ConversationState 摘要；
//   - 摘要失败时保持“只规范化不压缩”，绝不写半成品状态。
//
// 失败一律 fail open：压缩是增强，不能中断对话。
func (rt *Runtime) compactHistoryIfNeeded(ctx context.Context) {
	rt.mu.RLock()
	history := rt.chatHistory
	maxContextSize := rt.opts.MaxContextSize
	summaryMaxChars := rt.opts.CompactionSummaryMaxChars
	contextLength := rt.opts.ContextLength
	maxOutputTokens := rt.opts.MaxOutputTokens
	manager := rt.llm
	plannerSnapshot := rt.plannerSnapshot
	rt.mu.RUnlock()
	// 外接 Planner 启用且已有成功请求快照时，滚动摘要复用该 Planner 请求前缀与会话，
	// 不再另起内置压缩模型（对应 Python context/compaction.py 的 planner_snapshot 复用）。
	usePlannerSnapshot := rt.ExternalPlannerEnabled() && plannerSnapshot != nil

	if len(history) == 0 {
		return
	}
	if maxContextSize <= 0 {
		maxContextSize = 30
	}

	// ---- Phase 0：结构规范化（消费一次性引用、修复工具调用链配对） ----
	res := maisakaCtx.ProcessChatHistoryAfterCycle(history, maxContextSize, nil, true)
	working := res.History

	// ---- Phase 1：确定性 prune（不需要模型调用，先回收最肥的部分） ----
	//
	// prune 不需要模型，因此即使还没到压缩阈值也可以先做——它只裁剪
	// 旧工具结果，不动用户与助手的真实对话。
	prune := PruneHistory(working, DefaultPruneOptions())
	working = prune.Messages
	if prune.PrunedCount > 0 {
		rt.log.Infof("%s 上下文裁剪：%d 条，回收约 %d token",
			rt.logPrefix, prune.PrunedCount, prune.ReclaimedTokens)
	}

	// ---- Phase 2：按 token 预算判断是否需要真正的压缩（模型调用） ----
	//
	// 触发条件（对齐 Hermes）：
	//   - 有配置的上下文窗口 → 按 token 占用 vs 阈值；
	//   - 没有配置窗口 → 回退到按消息条数（老行为，保证可用）。
	needSummary := false
	var threshold int
	var current int
	if contextLength > 0 {
		threshold = ComputeThresholdTokens(contextLength, maxOutputTokens, DefaultThresholdPercent)
		current = EstimateHistoryTokens(working)
		needSummary = ShouldCompactByTokens(current, threshold)
		if needSummary {
			rt.log.Infof("%s 上下文占用 %d/%d token，触发压缩",
				rt.logPrefix, current, threshold)
		} else {
			// 未到达阈值：检查是否进入了后台预压缩带宽（Hermes prepared_compaction 对齐）。
			// 外接 Planner 快照可用时由 Planner 自身负责摘要，不启动内置压缩模型后台预备。
			if rt.preparedCompactor != nil && manager != nil && !usePlannerSnapshot {
				rt.preparedCompactor.MaybeStartTryPrepare(ctx, manager, working, current, threshold, summaryMaxChars)
			}
		}
	} else {
		counted := 0
		for _, msg := range working {
			if msg.CountInContext() {
				counted++
			}
		}
		needSummary = ShouldCompactContext(counted, maxContextSize)
	}

	if !needSummary {
		// 只写回 prune 后的历史（结构没变就不动，保持 prompt 前缀稳定）。
		if prune.PrunedCount > 0 || res.ChangedCount > 0 {
			rt.mu.Lock()
			rt.chatHistory = working
			rt.mu.Unlock()
		}
		return
	}

	// ---- Phase 3：规划窗口 + 生成结构化摘要 ----
	window := PlanCompactionWindow(working, DefaultProtectFirstN, DefaultProtectLastN)
	if window.CompressEnd <= window.CompressStart {
		// 没有可压缩区（历史太短或头尾交叠）：只保留 prune 结果。
		if prune.PrunedCount > 0 || res.ChangedCount > 0 {
			rt.mu.Lock()
			rt.chatHistory = working
			rt.mu.Unlock()
		}
		return
	}

	// ---- Phase 3.5：优先采用后台预备摘要（零延迟） ----
	//
	// 后台预压缩在阈值前 12% 带宽时就已经算好了摘要（compaction_prepared.go）。
	// 这里直接消费它：**不再发起第二次模型调用**，用户不用再等几十秒。
	//
	// TakeReady 内部用历史指纹（hashHistory）校验：历史在预压缩之后被改动过
	// 就返回 nil，回退到下面的现场压缩路径（fail open，绝不写半成品状态）。
	//
	// 注意必须传入与后台预压缩时**同一份**历史切片（working），
	// 否则指纹对不上，预备摘要会被白白丢掉。
	if rt.preparedCompactor != nil && !usePlannerSnapshot {
		if sum := rt.preparedCompactor.TakeReady(working); sum != nil && strings.TrimSpace(sum.Summary) != "" {
			newHistory := CompressMiddle(working, sum.Window, sum.Summary, sum.State)
			rt.mu.Lock()
			rt.chatHistory = newHistory
			rt.mu.Unlock()
			rt.resetReadTracking()
			rt.log.Infof("%s 上下文已压缩（采用后台预备摘要，零延迟）：压缩 %d 条，摘要 %d 字",
				rt.logPrefix, sum.Window.CompressEnd-sum.Window.CompressStart, len([]rune(sum.Summary)))
			return
		}
	}

	middle := working[window.CompressStart:window.CompressEnd]

	// 取出已有的常驻摘要，作为增量压缩的输入，避免摘要层层叠加。
	priorSummary := ""
	for _, msg := range working {
		if summary, ok := msg.(*maisakaCtx.ContextSummaryMessage); ok {
			priorSummary = summary.ProcessedPlainText()
			break
		}
	}

	input := strings.Join([]string{priorSummary, BuildCompactionInput(middle)}, "\n")
	input = strings.TrimSpace(input)
	if runes := []rune(input); len(runes) > compactionInputMaxRunes {
		input = string(runes[:compactionInputMaxRunes]) + "\n...(资料已截断)"
	}

	if input == "" || (!usePlannerSnapshot && manager == nil) {
		// 没有可压缩的资料或模型不可用：只保留 prune 结果。
		rt.mu.Lock()
		rt.chatHistory = working
		rt.mu.Unlock()
		return
	}

	var summary string
	var err error
	if usePlannerSnapshot {
		summary, err = rt.summarizeContextWithPlannerSnapshot(ctx, plannerSnapshot, input, summaryMaxChars)
	} else {
		summary, _, err = rt.summarizeContext(ctx, manager, input, summaryMaxChars)
	}
	if err != nil {
		rt.log.Warnf("%s 上下文压缩失败，保留原结构（fail open）: %v", rt.logPrefix, err)
		rt.mu.Lock()
		rt.chatHistory = working
		rt.mu.Unlock()
		return
	}

	newHistory := CompressMiddle(working, window, summary, maisakaCtx.NewConversationState())
	rt.mu.Lock()
	rt.chatHistory = newHistory
	rt.mu.Unlock()
	// 压缩把先前读到的正文挤出了上下文 ⇒ 沙盒的「读去重」记账要重置 ✓
	//（否则模型会去引用它已经看不到的内容 ✗）。
	rt.resetReadTracking()
	rt.log.Infof("%s 上下文已压缩：压缩 %d 条，摘要 %d 字",
		rt.logPrefix, window.CompressEnd-window.CompressStart, len([]rune(summary)))
}

// summarizeContext 调用压缩模型生成 ConversationState 摘要。
//
// 使用 "memory" 任务档位（语义上属于记忆整理；未单独配置时按 Resolve 回退），
// 对应 Hermes 的 auxiliary.compression 模型。
func (rt *Runtime) summarizeContext(ctx context.Context, manager *llm.Manager, input string, maxChars int) (string, maisakaCtx.ConversationState, error) {
	callCtx, cancel := context.WithTimeout(ctx, compactionCallTimeout)
	defer cancel()

	req := &llm.ChatRequest{
		Messages: []llm.ContentMessage{
			llm.SystemText(BuildCompactionPrompt()),
			llm.UserText(input),
		},
		// 压缩需要确定性：温度压到 0。
		Temperature: floatPtr(0),
	}
	resp, _, err := manager.CompleteWithQuality(callCtx, compactionTaskSlot(manager), req)
	if err != nil {
		return "", maisakaCtx.ConversationState{}, err
	}
	return ValidateAndCleanSummary(resp.Content, maxChars)
}

// summarizeContextWithPlannerSnapshot 复用外接 Planner 请求快照生成滚动摘要。
//
// 对应 Python context/compaction.py 的 _build_compaction_request + _generate_compaction_summary：
//   - detached 快照保留上次成功 Planner 请求的配置/前缀/历史 ID（不修改原快照）；
//   - 追加压缩指令与待压缩资料为新的 user 条目，工具列表为空（摘要不得调用工具）；
//   - 响应若包含工具调用则拒绝提交摘要（fail open 由调用方保留原历史）。
func (rt *Runtime) summarizeContextWithPlannerSnapshot(
	ctx context.Context,
	snapshot *agent.ACPPlannerSnapshot,
	input string,
	maxChars int,
) (string, error) {
	callCtx, cancel := context.WithTimeout(ctx, compactionCallTimeout)
	defer cancel()
	instruction := strings.TrimSpace(BuildCompactionPrompt()) + "\n\n" + input
	extraItems := []agent.PlannerItem{{
		Role:  llm.RoleUser,
		Parts: []llm.Part{llm.TextPart(instruction)},
	}}
	resp, err := rt.GenerateWithPlannerSnapshot(callCtx, snapshot, extraItems, nil)
	if err != nil {
		return "", err
	}
	if resp == nil {
		return "", fmt.Errorf("上下文压缩响应为空")
	}
	if len(resp.ToolCalls) > 0 {
		return "", fmt.Errorf("压缩响应包含被禁止的工具调用，拒绝提交摘要")
	}
	summary, _, err := ValidateAndCleanSummary(resp.Content, maxChars)
	if err != nil {
		return "", err
	}
	return summary, nil
}

// compactionTaskSlot 返回上下文压缩摘要使用的模型档位。
//
// 省钱要点：压缩摘要只是结构化提取，默认用 "memory" 档位（便宜），
// 而不是主对话的 "planner"。可通过 [auxiliary] compression = "..." 覆盖。
func compactionTaskSlot(manager *llm.Manager) string {
	if manager == nil {
		return "memory"
	}
	return manager.AuxiliaryTaskSlot(config.AuxiliaryCompression, "memory")
}

// floatPtr 返回浮点指针（构造 ChatRequest 用）。
func floatPtr(v float64) *float64 { return &v }
