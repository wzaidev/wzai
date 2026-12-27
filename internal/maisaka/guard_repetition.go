package maisaka

// 本文件移植 Hermes 的 agent/repetition_guard.py。
//
// 目的：模型陷入退化循环时会把整段输出预算都用来重复同一片段；
// 如果照原样发出去，用户会收到几十条几乎相同的消息。这里在发送前
// 做一次廉价的“重复主导”检测，只拦长片段里的长重复，正常引用/表格不受影响。
//
// 与 Python 版一一对应：
//   - IsRepetitionDominated   ← is_repetition_dominated
//   - IsRunawayRepetition     ← is_runaway_repetition
//   - RunawayStreamWatch      ← RunawayStreamWatch
//
// 刻意保守：只对 400 字符以上的片段生效，且要求至少 5 次 60 字符窗口的
// 完全重复、覆盖过半内容才判定为循环。

import (
	"math"
	"strings"
)

const (
	// minFragmentLength 以下不检查：短截断天然包含重复 token，且会被正常续写。
	minFragmentLength = 400
	// repeatWindow 是完全重复窗口长度，远超正常措辞复用（引用、标题、相似代码）。
	repeatWindow = 60
	// minRepeatCount 是触发信号所需的最少重复次数。
	minRepeatCount = 5
	// dominanceRatio 是“重复主导”的覆盖比例阈值。
	dominanceRatio = 0.5

	// runawayDistinctLineRatio：多行片段里不同行占比低于该值才算失控。
	runawayDistinctLineRatio = 0.5

	// stopPathMinChars 是完整回复（finish_reason=stop）路径的最小检查长度。
	// 真实循环事件都在 8 万字符以上，而“请重复 50 次”这类正常请求只有几 KB。
	stopPathMinChars = 16000
	// streamTailChars 是流式检测每次最多回看的字符数。
	streamTailChars = 4 * stopPathMinChars

	// windowScanMaxChars 限制窗口计数扫描的文本长度：超长文本（>4MiB）
	// 改走行重复与周期扫描，避免 map 占用失控。真实回复很少到这个量级。
	windowScanMaxChars = 4 << 20

	maxAnchorSamples = 32
	maxAnchorMatches = 8
)

// RepetitionLoopInterrupted 是替换退化输出的提示文本。
//
// 不能把循环的原文再回放给模型（会重新种下循环），只需让它知道回复已作废。
const RepetitionLoopInterrupted = "[回复退化成了重复循环，已被中断]"

// IsRepetitionDominated 判断 text 是否被“至少 5 次完全重复的连续片段”主导。
//
// 覆盖度用真实周期计算，因此多行长循环单元会被完整计入。短文本直接放行。
func IsRepetitionDominated(text string) bool {
	n := len(text)
	if n < minFragmentLength {
		return false
	}
	// 快路径：单行被规范化后重复到覆盖过半（最常见的回声形态）。
	if lineRepetitionDominated(text, n) {
		return true
	}
	// 窗口计数扫描能抓住“重复之间差一个计数器/噪声 token”的循环；
	// 周期扫描能抓住 60 字符窗口各自出现次数不够多的长单元循环。
	if n <= windowScanMaxChars && windowCountDominated(text, n) {
		return true
	}
	return periodicRunDominated(text, n)
}

// IsRunawayRepetition 比 IsRepetitionDominated 更严格：还要求“失控形态”。
//
// 中断检查点会直接丢弃部分回复，所以合法但重复的答案（例如批量插入的不同行）
// 不能命中：重复窗口要主导，并且文本有行结构时，非空行里至多一半是互不相同的。
func IsRunawayRepetition(text string) bool {
	if !IsRepetitionDominated(text) {
		return false
	}
	lines := make([]string, 0, 8)
	for _, line := range strings.Split(text, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	if len(lines) < minRepeatCount {
		return true // 没有行结构可判断：单行循环
	}
	distinct := make(map[string]struct{}, len(lines))
	for _, line := range lines {
		distinct[line] = struct{}{}
	}
	return float64(len(distinct)) <= float64(len(lines))*runawayDistinctLineRatio
}

// lineRepetitionDominated 判断是否存在一行重复到覆盖过半片段。
func lineRepetitionDominated(text string, n int) bool {
	counts := make(map[string]int)
	lengths := make(map[string]int)
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		counts[trimmed]++
		lengths[trimmed] = len(trimmed)
	}
	for line, c := range counts {
		if c >= minRepeatCount && c*lengths[line] >= int(float64(n)*dominanceRatio) {
			return true
		}
	}
	return false
}

// windowCountDominated 判断某个 60 字符窗口是否出现得足够多、覆盖过半文本。
func windowCountDominated(text string, n int) bool {
	needed := int(math.Max(minRepeatCount, math.Ceil(float64(n)*dominanceRatio/float64(repeatWindow))))
	counts := make(map[string]int, n)
	for i := 0; i+repeatWindow <= n; i++ {
		key := text[i : i+repeatWindow]
		counts[key]++
		if counts[key] >= needed {
			return true
		}
	}
	return false
}

// periodicRunDominated 用均匀分布的锚点检测占主导的精确周期串。
//
// 在后文匹配到一个 60 字符锚点就得到一个候选周期；向两侧展开相等关系
// text[i] == text[i+period] 即可恢复完整连续段，从而按真实重复单元计覆盖度。
func periodicRunDominated(text string, n int) bool {
	maxStart := n - repeatWindow
	if maxStart < 1 {
		return false
	}

	step := int(math.Max(1, math.Ceil(float64(maxStart)/float64(maxAnchorSamples-1))))
	starts := make([]int, 0, maxAnchorSamples+1)
	for i := 0; i <= maxStart; i += step {
		starts = append(starts, i)
	}
	if len(starts) == 0 || starts[len(starts)-1] != maxStart {
		starts = append(starts, maxStart)
	}

	type rejectedRun struct {
		left, right, period int
	}
	rejected := make([]rejectedRun, 0, 8)

	for _, start := range starts {
		anchor := text[start : start+repeatWindow]
		searchFrom := start + 1
		for match := 0; match < maxAnchorMatches; match++ {
			idx := strings.Index(text[searchFrom:], anchor)
			if idx < 0 {
				break
			}
			found := searchFrom + idx
			period := found - start
			searchFrom = found + 1
			if period <= 0 {
				continue
			}
			skip := false
			for _, r := range rejected {
				if r.left <= start && start < r.right && period%r.period == 0 {
					skip = true
					break
				}
			}
			if skip {
				continue
			}
			left, right := expandRun(text, n, start, period, repeatWindow)
			if right-left >= minRepeatCount*period && float64(right-left) >= float64(n)*dominanceRatio {
				return true
			}
			rejected = append(rejected, rejectedRun{left: left, right: right, period: period})
		}
	}
	return false
}

// expandRun 把一个已知相等窗口展开为精确周期连续段的 [left, right) 边界。
func expandRun(text string, n, start, period, matched int) (int, int) {
	left := start
	for left > 0 && text[left-1] == text[left-1+period] {
		left--
	}
	right := start + matched
	for right+period < n && text[right] == text[right+period] {
		right++
	}
	return left, right + period
}

// RunawayStreamWatch 在流式输出过程中应用同一套失控判定。
//
// 第一次检查发生在 stopPathMinChars，之后间隔翻倍直到一个尾部窗口，
// 之后固定为尾部窗口。每次只看尾部，因此总工作量与输出长度线性相关。
type RunawayStreamWatch struct {
	parts     []string
	chars     int
	nextCheck int
}

// NewRunawayStreamWatch 创建流式监视器。
func NewRunawayStreamWatch() *RunawayStreamWatch {
	return &RunawayStreamWatch{nextCheck: stopPathMinChars}
}

// Feed 追加一段增量；一旦该通道变成失控循环返回 true。
func (w *RunawayStreamWatch) Feed(delta string) bool {
	if delta == "" {
		return false
	}
	w.parts = append(w.parts, delta)
	w.chars += len(delta)
	if w.chars < w.nextCheck {
		return false
	}
	step := w.chars
	if step > streamTailChars {
		step = streamTailChars
	}
	w.nextCheck = w.chars + step
	all := strings.Join(w.parts, "")
	if len(all) > streamTailChars {
		all = all[len(all)-streamTailChars:]
	}
	w.parts = []string{all}
	return IsRunawayRepetition(all)
}
