package maisaka

// 本文件实现通用工具输出的统一截断，对齐 Hermes Agent 的
// tools/tool_output_limits.py 与 tools/tool_output_truncate.py：
//
//   - 字节上限 50KB、行数上限 2000、单行长度上限 2000；
//   - 超限时**头尾保留**（HEAD_RATIO=0.4：40% 头部 + 60% 尾部），
//     中间整段省略；
//   - 结果里必须明示"已截断，共 N 字节 / M 行"——否则模型会把
//     截断后的输出当成完整结果下结论。
//
// 与 read_tool_result 的 2000/2800 语义**无关**：那是"把原始结果读回来"
// 这一层的既有行为（见 internal/maisaka/tools/specs.go），两者互不覆盖。
//
// ⚠️ 本文件同时是"工具结果回灌给模型"的**统一出口** ✓ ——
// 截断之前先过统一脱敏闸门（RedactToolResult ✓，实现见
// tool_result_redaction.go ✓）⇒ 每加一条工具路径都自动受保护 ✓。

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	// ToolOutputMaxBytes 是工具输出的字节上限（对齐 Hermes DEFAULT_MAX_BYTES）。
	ToolOutputMaxBytes = 50_000
	// ToolOutputMaxLines 是工具输出的行数上限（对齐 Hermes DEFAULT_MAX_LINES）。
	ToolOutputMaxLines = 2000
	// ToolOutputMaxLineLength 是单行字节上限（对齐 Hermes DEFAULT_MAX_LINE_LENGTH）。
	ToolOutputMaxLineLength = 2000

	// toolOutputHeadNum/toolOutputHeadDen 是头尾保留时头部所占比例，
	// 对齐 Hermes 的 HEAD_RATIO=0.4（用整数分数表达，避免浮点误差）。
	toolOutputHeadNum = 2
	toolOutputHeadDen = 5

	// toolOutputNoticeReserve 是为统一截断标记预留的字节数。
	//
	// 统一标记在切分**之后**才生成（它要写明省略量），
	// 所以切分时先预留这段空间，保证最终结果不超过 ToolOutputMaxBytes。
	toolOutputNoticeReserve = 512

	// toolOutputLineReserve 是截断时额外预留的行数：
	// 1 行给"统一截断标记行"，1 行给"中间省略占位行"，
	// 保证截断后的结果仍然不超过 ToolOutputMaxLines 行。
	toolOutputLineReserve = 2
)

const (
	// toolOutputLineMarker 是单行触顶后插入行内的标记。
	toolOutputLineMarker = "[本行已截断]"
	// toolOutputGapMarker 是中间整段被省略后插入的占位行。
	toolOutputGapMarker = "[中间已省略]"
)

// toolOutputLine 是一行的中间表示：head/tail 是保留下来的原始内容。
type toolOutputLine struct {
	head     string // 保留的头部原始内容
	tail     string // 保留的尾部原始内容（仅单行触顶时非空）
	cut      bool   // 是否触发了单行长度上限
	newline  bool   // 原始行是否带行尾换行
	origSize int    // 原始内容字节数（不含行尾换行）
	keptSize int    // 实际保留下来的原始内容字节数（不含行尾换行）
}

// TruncateToolOutput 对工具输出做统一截断。
//
// ⚠️ 这也是"工具结果回灌给模型"的**统一出口** ✓ —— 在截断之前
// **先过一遍统一脱敏闸门**（RedactToolResult ✓）：
//   - 顺序必须是**先脱敏、后截断** ✓ —— 反过来的话，截断会把凭据
//     切成半截 ⇒ 半截匹配不上脱敏规则 ⇒ 反而漏出去 ✗；
//   - 脱敏走结构感知口径 ⇒ JSON 结果的**结构不被破坏** ✓
//     （见 tool_result_redaction.go ✓）。
//
// 未超限时**原样返回**（逐字不变，一个字节都不动 —— 没有凭据时 ✓）；
// 超限时按"头 40% + 60% 尾部"保留，中间整段省略，并在结果开头写明
// "已截断，共 N 字节 / M 行"以及省略量。
//
// 统一标记放在**开头**而不是省略处：下游还有一层按字数取前缀的合并
// （见 deferred_results.go），标记放在中间会被那层切掉，模型就看不到
// "这只是节选"这个事实了。
func TruncateToolOutput(text string) string {
	if text == "" {
		return text
	}
	// ⚠️ 先脱敏、后截断（理由见函数注释 ✓）。
	text = RedactToolResult(text)
	origBytes := len(text)
	origLines := countToolOutputLines(text)

	lines := splitToolOutputLines(text)
	if !toolOutputExceedsLimits(lines, origBytes, origLines) {
		return text
	}

	// 阶段一：单行长度上限——行内也按头尾保留压缩。
	lines = applyToolOutputLineLengthLimit(lines)

	// 阶段二：行数上限——头尾保留，中间整段省略。
	head, tail, gap := applyToolOutputLineLimit(lines)

	// 阶段三：字节上限——再按头尾切一次（渲染预算已给标记留出空间）。
	head, tail, gap = applyToolOutputByteLimit(head, tail)

	// 统计保留与省略量（按**原始**字节计，插入的标记不算）。
	keptBytes := 0
	keptLines := 0
	for _, ln := range head {
		keptBytes += ln.keptSize
		keptLines++
	}
	for _, ln := range tail {
		keptBytes += ln.keptSize
		keptLines++
	}
	notice := fmt.Sprintf("[已截断，共 %d 字节 / %d 行，省略 %d 字节 / %d 行]\n",
		origBytes, origLines, origBytes-keptBytes, origLines-keptLines)

	var b strings.Builder
	b.WriteString(notice)
	writeToolOutputLines(&b, head)
	if gap {
		// 头尾之间被省略了：补一个占位行，说明这里断过。
		b.WriteString(toolOutputGapMarker)
		b.WriteString("\n")
	}
	writeToolOutputLines(&b, tail)
	return b.String()
}

// toolOutputExceedsLimits 判断输出是否触到任一上限。
func toolOutputExceedsLimits(lines []toolOutputLine, origBytes, origLines int) bool {
	if origBytes > ToolOutputMaxBytes || origLines > ToolOutputMaxLines {
		return true
	}
	for _, ln := range lines {
		if ln.origSize+boolToInt(ln.newline) > ToolOutputMaxLineLength {
			return true
		}
	}
	return false
}

// splitToolOutputLines 把输出按行拆开，并记录每行的原始长度与是否带行尾换行。
//
// 用 SplitAfter 而不是 Split：行尾换行属于该行，拆完再拼回去能
// 逐字还原原文，未截断时不会因为拆分而丢一个换行。
func splitToolOutputLines(text string) []toolOutputLine {
	parts := strings.SplitAfter(text, "\n")
	lines := make([]toolOutputLine, 0, len(parts))
	for _, p := range parts {
		content := strings.TrimSuffix(p, "\n")
		lines = append(lines, toolOutputLine{
			head:     content,
			newline:  len(content) != len(p),
			origSize: len(content),
			keptSize: len(content),
		})
	}
	return lines
}

// applyToolOutputLineLengthLimit 按单行长度上限头尾保留行内内容。
//
// 行内也是"头 40% + 尾 60%"，中间用 [本行已截断] 标出。
func applyToolOutputLineLengthLimit(lines []toolOutputLine) []toolOutputLine {
	out := make([]toolOutputLine, len(lines))
	for i, ln := range lines {
		// 行尾换行也占预算，保证渲染后的整行不超过上限。
		budget := ToolOutputMaxLineLength - boolToInt(ln.newline)
		if ln.origSize <= budget {
			out[i] = ln
			continue
		}
		markerBudget := budget - len(toolOutputLineMarker)
		head := cutToolOutputHead(ln.head, markerBudget*toolOutputHeadNum/toolOutputHeadDen)
		tail := cutToolOutputTail(ln.head, markerBudget-len(head))
		out[i] = toolOutputLine{
			head:     head,
			tail:     tail,
			cut:      true,
			newline:  ln.newline,
			origSize: ln.origSize,
			keptSize: len(head) + len(tail),
		}
	}
	return out
}

// applyToolOutputLineLimit 按行数上限头尾保留行，中间整段省略。
//
// 预留两行给"统一截断标记行"与"中间省略占位行"，保证截断后的结果
// 仍然不超过 ToolOutputMaxLines 行。
func applyToolOutputLineLimit(lines []toolOutputLine) (head, tail []toolOutputLine, gap bool) {
	maxContentLines := ToolOutputMaxLines - toolOutputLineReserve
	if len(lines) <= maxContentLines {
		return lines, nil, false
	}
	headCount := maxContentLines * toolOutputHeadNum / toolOutputHeadDen
	tailCount := maxContentLines - headCount
	if headCount < 1 {
		headCount = 1
	}
	if tailCount < 1 {
		tailCount = 1
	}
	return lines[:headCount], lines[len(lines)-tailCount:], true
}

// applyToolOutputByteLimit 按字节上限再头尾切一次，中间整段省略。
//
// 切分以**整行**为单位，保证每行要么完整保留、要么完整省略，
// 不会出现"某行只剩半截"却没标记的情况。
func applyToolOutputByteLimit(head, tail []toolOutputLine) (newHead, newTail []toolOutputLine, gap bool) {
	budget := ToolOutputMaxBytes - toolOutputNoticeReserve
	headBudget := budget * toolOutputHeadNum / toolOutputHeadDen
	tailBudget := budget - headBudget

	total := renderedToolOutputSize(head) + renderedToolOutputSize(tail)
	if total <= budget {
		return head, tail, false
	}

	// 头部：从前往后取，取到接近 headBudget 为止。
	newHead = make([]toolOutputLine, 0, len(head))
	used := 0
	for _, ln := range head {
		size := renderedToolOutputLineSize(ln)
		if used+size > headBudget && len(newHead) > 0 {
			break
		}
		newHead = append(newHead, ln)
		used += size
	}

	// 尾部：从后往前取。
	newTail = make([]toolOutputLine, 0, len(tail))
	used = 0
	for i := len(tail) - 1; i >= 0; i-- {
		size := renderedToolOutputLineSize(tail[i])
		if used+size > tailBudget && len(newTail) > 0 {
			break
		}
		newTail = append(newTail, tail[i])
		used += size
	}
	// 复原成正序。
	for i, j := 0, len(newTail)-1; i < j; i, j = i+1, j-1 {
		newTail[i], newTail[j] = newTail[j], newTail[i]
	}
	return newHead, newTail, true
}

// renderedToolOutputLineSize 是一行渲染后的字节数（含标记与行尾换行）。
func renderedToolOutputLineSize(ln toolOutputLine) int {
	size := len(ln.head)
	if ln.cut {
		size += len(toolOutputLineMarker) + len(ln.tail)
	}
	if ln.newline {
		size++
	}
	return size
}

// renderedToolOutputSize 是若干行渲染后的字节数。
func renderedToolOutputSize(lines []toolOutputLine) int {
	total := 0
	for _, ln := range lines {
		total += renderedToolOutputLineSize(ln)
	}
	return total
}

// writeToolOutputLines 把行依次渲染进输出。
func writeToolOutputLines(b *strings.Builder, lines []toolOutputLine) {
	for _, ln := range lines {
		b.WriteString(ln.head)
		if ln.cut {
			b.WriteString(toolOutputLineMarker)
			b.WriteString(ln.tail)
		}
		if ln.newline {
			b.WriteString("\n")
		}
	}
}

// countToolOutputLines 统计行数（结尾换行不额外算一行）。
func countToolOutputLines(text string) int {
	if text == "" {
		return 0
	}
	n := strings.Count(text, "\n")
	if !strings.HasSuffix(text, "\n") {
		n++
	}
	return n
}

// boolToInt 把布尔值转成 0/1。
func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// cutToolOutputHead 取不超过 n 字节的前缀，且不切断 UTF-8 字符。
func cutToolOutputHead(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if n >= len(s) {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// cutToolOutputTail 取不超过 n 字节的后缀，且不切断 UTF-8 字符。
func cutToolOutputTail(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if n >= len(s) {
		return s
	}
	start := len(s) - n
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}
