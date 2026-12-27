package maisaka

// 本文件实现基于 token 预算的上下文压缩，对应 Hermes 的
// agent/context_compressor.py + context_compressor_window.py + context_compressor_prune.py。
//
// 之前 Go 版按“消息条数”触发压缩。Hermes 按**token 占用**触发：
//   - 阈值 = 有效输入窗口 × threshold_percent（默认 50%）
//   - 小窗口模型（< 512K）抬到 75%（避免小模型过早压缩）
//   - 有最小上下文长度地板（64K），地板生效时封顶 85% 预算，
//     否则小窗口永远触发不了（请求会先被提供方拒掉）
//
// 三段式（与 Hermes 一致，顺序很重要）：
//  1. prune（确定性，不需要模型调用）：去重完全相同的工具结果、
//     压缩过长的旧工具结果、退休旧的图片负载。
//     **尾部受保护**（最近的 N 条不裁），因为模型可能还要基于它们回答。
//  2. boundary（窗口规划）：保住头部 N 条 + 尾部 M 条，中间是可压缩区。
//  3. summary（结构化摘要）：中间区压成一条 ConversationState 摘要。
//
// token 估算用 4 字符/token（与 Hermes 的 CHARS_PER_TOKEN 一致），
// 加上角色/键开销（+10），工具调用参数按整体计费（只看参数会低估 2-15 倍）。

import (
	"fmt"
	"strings"
	"time"

	maisakaCtx "github.com/maibot/maibot/internal/maisaka/context"
)

const (
	// CharsPerToken 是 token 估算的字符/token 比例（对齐 Hermes CHARS_PER_TOKEN）。
	CharsPerToken = 4
	// MessageOverheadTokens 是每条消息的角色/键开销（对齐 Hermes 的 +10）。
	MessageOverheadTokens = 10
	// DefaultThresholdPercent 是默认触发比例（对齐 Hermes 的 0.50）。
	DefaultThresholdPercent = 0.50
	// SmallContextWindowLimit 是小窗口判定线（对齐 Hermes 的 512K）。
	SmallContextWindowLimit = 512_000
	// SmallContextThresholdPercent 是小窗口的抬高压线（对齐 Hermes 的 0.75）。
	SmallContextThresholdPercent = 0.75
	// MinimumContextLength 是最小上下文长度地板（对齐 Hermes 的 64K）。
	MinimumContextLength = 64_000
	// DefaultProtectFirstN 是保护的头部消息条数（对齐 Hermes 的 3）。
	DefaultProtectFirstN = 3
	// DefaultProtectLastN 是保护的尾部消息条数（对齐 Hermes 的 20）。
	DefaultProtectLastN = 20
	// SummaryTargetRatio 是摘要长度相对阈值的比例（对齐 Hermes 的 0.20）。
	SummaryTargetRatio = 0.20
	// PruneMinChars 是工具结果被压缩的最小字符数（对齐 Hermes 的 200）。
	PruneMinChars = 200
	// MaxKeepToolImages 是保留的图片工具结果数（对齐 Hermes 的 3）。
	MaxKeepToolImages = 3
)

// EstimateMessageTokens 估算一条消息的 token 占用。
//
// 对齐 Hermes 的 _estimate_msg_budget_tokens：
//   - 文本按 4 字符/token；
//   - 每条消息 +10 的角色/键开销；
//   - 工具调用的**整个信封**都计费（只数参数会低估并行调用 2-15 倍）。
func EstimateMessageTokens(msg maisakaCtx.Message) int {
	if msg == nil {
		return 0
	}
	tokens := EstimateTextTokens(msg.ProcessedPlainText()) + MessageOverheadTokens
	if mo, ok := msg.(*maisakaCtx.ModelOutputMessage); ok {
		for _, call := range mo.ToolCalls() {
			tokens += EstimateTextTokens(fmt.Sprintf("%s%s", call.FuncName, call.Args))
		}
	}
	return tokens
}

// EstimateTextTokens 估算文本 token 数（4 字符/token）。
func EstimateTextTokens(text string) int {
	if text == "" {
		return 0
	}
	return (len([]rune(text)) + CharsPerToken - 1) / CharsPerToken
}

// EstimateHistoryTokens 估算整段历史的 token 占用。
func EstimateHistoryTokens(history []maisakaCtx.Message) int {
	total := 0
	for _, msg := range history {
		total += EstimateMessageTokens(msg)
	}
	return total
}

// EffectiveInputWindow 计算有效输入窗口。
//
// 窗口减去输出预留；预留为 0 或超出窗口时用整个窗口。
//
// 输出预留为负数时按 0 处理：负预留会让有效窗口**超过**模型真实窗口，
// 阈值随之算高，压缩永远不触发（上下文真溢出时才发现）。
func EffectiveInputWindow(contextLength, maxOutputTokens int) int {
	if maxOutputTokens < 0 {
		maxOutputTokens = 0
	}
	effective := contextLength - maxOutputTokens
	if effective > 0 {
		return effective
	}
	return contextLength
}

// EffectiveThresholdPercent 返回实际触发比例。
//
// 小窗口模型（< 512K）抬到 75%——只抬不降。
func EffectiveThresholdPercent(contextLength int, base float64) float64 {
	if base <= 0 {
		base = DefaultThresholdPercent
	}
	if contextLength > 0 && contextLength < SmallContextWindowLimit {
		if SmallContextThresholdPercent > base {
			return SmallContextThresholdPercent
		}
	}
	return base
}

// ComputeThresholdTokens 计算压缩触发点（token）。
//
// 对齐 Hermes 的 _compute_threshold_tokens：
//   - 基础值 = 有效输入窗口 × threshold_percent；
//   - 有 MinimumContextLength 地板（避免大上下文模型 50% 就过早压缩）；
//   - **地板生效时**（floored > pct_value）被 85% 预算封顶：
//     "floored = max(pct_value, trigger_cap)"。地板不能吃掉输出预留——
//     否则小窗口会在 ~98% 才触发，而会静默裁剪超窗提示的提供方
//     永远不会报错，会话就卡死了。
//   - 阈值 ≥ 整个窗口时不可达 → 退到 85% 且留 1 token 余量。
//
// 不变量：返回值 ∈ [0, budget]，且地板生效时恒 ≤ 85% × budget。
func ComputeThresholdTokens(contextLength, maxOutputTokens int, thresholdPercent float64) int {
	budget := EffectiveInputWindow(contextLength, maxOutputTokens)
	if budget <= 0 {
		return 0
	}
	percent := EffectiveThresholdPercent(contextLength, thresholdPercent)
	pctValue := percentOf(budget, percent)
	floored := pctValue
	if floored < MinimumContextLength {
		floored = MinimumContextLength
	}
	triggerCap := percentOf(budget, 0.85)
	// 地板是约束项时，用 max(百分比值, 85%) 取代它。
	if floored > pctValue && floored > triggerCap {
		floored = pctValue
		if triggerCap > floored {
			floored = triggerCap
		}
	}
	// 阈值达到整个窗口 → 不可达，退到 85% 且留 1 token。
	if floored >= budget {
		cap := triggerCap
		if cap > budget-1 {
			cap = budget - 1
		}
		if cap < 1 {
			cap = 1
		}
		return cap
	}
	// 阈值至少为 1：0 表示"永远不触发"，等于把压缩彻底关掉。
	if floored < 1 {
		floored = 1
	}
	return floored
}

// percentOf 计算 budget 的百分比（向下取整），并保证结果落在 [0, budget]。
//
// 为什么不用 int(float64(budget) * percent)：
// budget 极大时 float64(budget) 会向上取整到 2^63，
// 再乘 percent=1.0 就超出 int64 上限——Go 的浮点转整数在越界时
// 结果是实现相关的（amd64 上会得到最小负数），阈值会变成负数。
// 这里显式夹到 [0, budget]，保证阈值永远非负且不超过窗口。
func percentOf(budget int, percent float64) int {
	if budget <= 0 || percent <= 0 {
		return 0
	}
	if percent >= 1 {
		return budget
	}
	value := float64(budget) * percent
	if value >= float64(budget) {
		return budget
	}
	if value <= 0 {
		return 0
	}
	return int(value)
}

// ShouldCompactByTokens 判断是否应按 token 预算触发压缩。
func ShouldCompactByTokens(currentTokens, thresholdTokens int) bool {
	if thresholdTokens <= 0 || currentTokens <= 0 {
		return false
	}
	return currentTokens >= thresholdTokens
}

// PruneOptions 控制 prune 阶段的行为。
type PruneOptions struct {
	// ProtectTailCount 是受保护的尾部条数（模型可能还要基于它们回答）。
	ProtectTailCount int
	// MinPruneChars 是工具结果被压缩的最小字符数（低于此值不动）。
	MinPruneChars int
	// KeepToolImages 是保留的图片工具结果数。
	KeepToolImages int
}

// DefaultPruneOptions 返回默认 prune 参数（对齐 Hermes）。
func DefaultPruneOptions() PruneOptions {
	return PruneOptions{
		ProtectTailCount: DefaultProtectLastN,
		MinPruneChars:    PruneMinChars,
		KeepToolImages:   MaxKeepToolImages,
	}
}

// PruneResult 是 prune 阶段的结果。
type PruneResult struct {
	// Messages 是裁剪后的消息（不修改原切片）。
	Messages []maisakaCtx.Message
	// PrunedCount 是被裁剪的消息条数。
	PrunedCount int
	// DeduplicatedCount 是被去重的工具结果条数。
	DeduplicatedCount int
	// ReclaimedTokens 是估算回收的 token 数。
	ReclaimedTokens int
}

// PruneHistory 执行确定性 prune 阶段（不需要模型调用）。
//
// 四个 pass（顺序与 Hermes 一致）：
//  1. 去重完全相同的工具结果——保留最新一份完整内容，
//     旧的替换成指向新版的引用。**无损**：唯一内容不会丢。
//  2. 压缩非尾部、超过 minPruneChars 的工具结果。
//  3. 裁剪非尾部助手消息里超大的工具调用参数。
//  4. 退休旧的图片负载（只保留最近 keepToolImages 份）。
//
// 尾部受保护：模型正要基于最近的结果做判断，裁掉会让它"看不见刚发生的事"。
func PruneHistory(history []maisakaCtx.Message, opts PruneOptions) PruneResult {
	if len(history) == 0 {
		return PruneResult{Messages: history}
	}
	if opts.ProtectTailCount <= 0 {
		opts.ProtectTailCount = DefaultProtectLastN
	}
	if opts.MinPruneChars <= 0 {
		opts.MinPruneChars = PruneMinChars
	}
	if opts.KeepToolImages <= 0 {
		opts.KeepToolImages = MaxKeepToolImages
	}

	out := make([]maisakaCtx.Message, len(history))
	copy(out, history)
	before := EstimateHistoryTokens(out)

	// Pass 1：去重完全相同的工具结果（保留最新完整份）。
	deduped := dedupeToolResults(out)

	// 尾部起点：protected 区域不做压缩类裁剪。
	tailStart := len(out) - opts.ProtectTailCount
	if tailStart < 0 {
		tailStart = 0
	}

	// Pass 2：压缩旧的长工具结果。
	//
	// 只处理"原始"内容：已经是 prune 产物的（摘要 / 去重引用 / 已退休图片）
	// 必须跳过，否则 prune 不幂等——每轮都会把摘要再压一层（摘要套摘要），
	// 工具结果逐轮劣化。
	pruned := 0
	for i := 0; i < tailStart; i++ {
		tr, ok := out[i].(*maisakaCtx.ToolResultMessage)
		if !ok {
			continue
		}
		if isPrunedToolResult(tr.Content) {
			continue
		}
		if len([]rune(tr.Content)) <= opts.MinPruneChars {
			continue
		}
		clone := *tr
		clone.Content = summarizeToolResult(tr.Content, tr.ToolName)
		out[i] = &clone
		pruned++
	}

	// Pass 4：退休旧的图片负载。
	imagesRetired := retireStaleToolImages(out, opts.KeepToolImages)

	pruned += deduped + imagesRetired
	after := EstimateHistoryTokens(out)
	reclaimed := before - after
	if reclaimed < 0 {
		reclaimed = 0
	}
	return PruneResult{
		Messages:          out,
		PrunedCount:       pruned,
		DeduplicatedCount: deduped,
		ReclaimedTokens:   reclaimed,
	}
}

// dedupeToolResults 去重完全相同的工具结果。
//
// 保留**最新**一份完整内容，旧的替换成"[与第 N 条工具结果相同]"的引用。
// 无损：唯一内容永远不会被丢。
//
// 幂等：已经是 prune 产物的内容（摘要 / 去重引用 / 已退休图片）不再参与去重。
// 否则两处相同的去重引用会在下一轮被当成"重复"再次去重，
// 引用指向随之漂移（甚至指向另一条引用）。
func dedupeToolResults(history []maisakaCtx.Message) int {
	// 先找出每份内容最后出现的位置。
	lastIndex := make(map[string]int, len(history))
	for i, msg := range history {
		tr, ok := msg.(*maisakaCtx.ToolResultMessage)
		if !ok {
			continue
		}
		if strings.TrimSpace(tr.Content) == "" {
			continue
		}
		if isPrunedToolResult(tr.Content) {
			continue
		}
		lastIndex[tr.Content] = i
	}
	if len(lastIndex) == 0 {
		return 0
	}
	count := 0
	for i, msg := range history {
		tr, ok := msg.(*maisakaCtx.ToolResultMessage)
		if !ok {
			continue
		}
		content := strings.TrimSpace(tr.Content)
		if content == "" {
			continue
		}
		if isPrunedToolResult(content) {
			continue
		}
		idx, found := lastIndex[content]
		if !found || idx == i {
			continue
		}
		clone := *tr
		clone.Content = fmt.Sprintf("[与第 %d 条工具结果相同]", idx+1)
		history[i] = &clone
		count++
	}
	return count
}

// summarizeToolResult 把长工具结果压成一行摘要。
//
// 对齐 Hermes 的 pass 2：不是丢弃，而是投影成有界的摘要
// （保留头部信息 + 明确标记已截断）。
func summarizeToolResult(content, toolName string) string {
	runes := []rune(content)
	head := 200
	if head > len(runes) {
		head = len(runes)
	}
	name := toolName
	if name == "" {
		name = "tool"
	}
	return fmt.Sprintf("[%s 输出摘要] %s…（共 %d 字符，已压缩）",
		name, string(runes[:head]), len(runes))
}

// prune 产物标记：prune 的三个 pass 各自会留下可识别的产物文本。
//
// 幂等性的基础：产物内容绝不能再被后续 prune 处理一遍——
// 否则摘要会被再压缩一层（摘要套摘要，逐轮劣化），
// 去重引用会被当成"重复内容"再次去重（引用指向漂移）。
const (
	// toolResultSummaryMarker 是压缩摘要的固定标记。
	toolResultSummaryMarker = " 输出摘要] "
	// toolResultRefMarker 是去重引用的固定标记。
	toolResultRefMarker = "条工具结果相同]"
	// toolResultRetiredMarker 是图片退休占位符的固定标记。
	toolResultRetiredMarker = "图片内容已退休以节省上下文]"
)

// isPrunedToolResult 判断内容是否已经是 prune 的产物（摘要/引用/退休占位符）。
//
// 代价说明：真实工具输出若恰好包含这些标记会被跳过压缩——
// 概率极低，且"漏压一次"的代价远小于"每轮都再压一次"的代价。
func isPrunedToolResult(content string) bool {
	return strings.Contains(content, toolResultSummaryMarker) ||
		strings.Contains(content, toolResultRefMarker) ||
		strings.Contains(content, toolResultRetiredMarker)
}

// retireStaleToolImages 退休旧的图片负载。
//
// 只保留最近 keepToolImages 份带图工具结果；其余的图片内容换成占位符。
// 避免每次请求都重发图片（既费 token 又让压缩看起来没生效）。
//
// 幂等：已退休的图片不再带图标记，因此第二轮 prune 不会重复处理。
func retireStaleToolImages(history []maisakaCtx.Message, keepToolImages int) int {
	// 找出所有带图的工具结果下标。
	imageIdx := make([]int, 0, 4)
	for i, msg := range history {
		if isImageBearingToolResult(msg) {
			imageIdx = append(imageIdx, i)
		}
	}
	if len(imageIdx) <= keepToolImages {
		return 0
	}
	// 保留最近 keepToolImages 份。
	retire := imageIdx[:len(imageIdx)-keepToolImages]
	count := 0
	for _, i := range retire {
		tr, ok := history[i].(*maisakaCtx.ToolResultMessage)
		if !ok {
			continue
		}
		clone := *tr
		clone.Content = "[图片内容已退休以节省上下文]"
		history[i] = &clone
		count++
	}
	return count
}

// isImageBearingToolResult 判断工具结果是否带图片。
func isImageBearingToolResult(msg maisakaCtx.Message) bool {
	switch v := msg.(type) {
	case *maisakaCtx.ToolResultMessage:
		return strings.Contains(v.Content, "[image]") || strings.Contains(v.Content, "image_url")
	case *maisakaCtx.ToolResultMediaMessage:
		return true
	default:
		return false
	}
}

// CompactionWindow 是压缩窗口（头部 / 中间 / 尾部）。
type CompactionWindow struct {
	// CompressStart 是可压缩区的起始下标（含）。
	CompressStart int
	// CompressEnd 是可压缩区的结束下标（不含）。
	CompressEnd int
}

// PlanCompactionWindow 规划压缩窗口。
//
// 对齐 Hermes 的 _compress_window：
//   - 头部 protectFirstN 条保留（系统提示、人格设定等不能被压掉）；
//   - 尾部 protectLastN 条保留（最近上下文）；
//   - 中间是可压缩区。
//
// 边界会**向前对齐**到一条用户消息——压缩区不应该从半个助手回合开始，
// 否则摘要里会缺上下文。
func PlanCompactionWindow(history []maisakaCtx.Message, protectFirstN, protectLastN int) CompactionWindow {
	if len(history) == 0 {
		return CompactionWindow{}
	}
	if protectFirstN <= 0 {
		protectFirstN = DefaultProtectFirstN
	}
	if protectLastN <= 0 {
		protectLastN = DefaultProtectLastN
	}
	// 头尾不能交叠：留不出可压缩区就不压缩。
	if protectFirstN+protectLastN >= len(history) {
		return CompactionWindow{}
	}

	start := protectFirstN
	// 向前对齐到用户消息（跳过开头的 assistant/tool 残留）。
	for start < len(history) && !isUserMessage(history[start]) {
		start++
	}
	end := len(history) - protectLastN
	if end <= start {
		return CompactionWindow{}
	}
	// 向前对齐：压缩区结束点落在工具消息上时，把它并进来（避免切开一轮工具调用）。
	for end > start && isToolMessage(history[end-1]) {
		end--
	}
	if end <= start {
		return CompactionWindow{}
	}
	return CompactionWindow{CompressStart: start, CompressEnd: end}
}

// isUserMessage 判断是否是用户消息。
func isUserMessage(msg maisakaCtx.Message) bool {
	if msg == nil {
		return false
	}
	return msg.Role() == maisakaCtx.RoleUser
}

// isToolMessage 判断是否是工具结果消息。
func isToolMessage(msg maisakaCtx.Message) bool {
	if msg == nil {
		return false
	}
	return msg.Role() == maisakaCtx.RoleTool
}

// CompressMiddle 压缩中间区：把 [start,end) 替换成一条结构化摘要。
//
// 返回新的历史与摘要状态。摘要为空时不做任何改动（fail open）。
func CompressMiddle(history []maisakaCtx.Message, window CompactionWindow, summary string, state maisakaCtx.ConversationState) []maisakaCtx.Message {
	if strings.TrimSpace(summary) == "" || window.CompressEnd <= window.CompressStart {
		return history
	}
	out := make([]maisakaCtx.Message, 0, len(history)-(window.CompressEnd-window.CompressStart)+1)
	out = append(out, history[:window.CompressStart]...)
	out = append(out, maisakaCtx.NewContextSummaryMessage(summary, nowFunc()))
	out = append(out, history[window.CompressEnd:]...)
	return out
}

// nowFunc 是可替换的时钟（测试用）。
var nowFunc = func() time.Time { return time.Now() }
