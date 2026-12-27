// Package learn 提供表达方式学习与黑话挖掘。
//
// 对应 Python 版 src/learners/*：
//   - expression_learner.py   表达学习器（LLM 驱动）
//   - expression_review_store.py  表达审核日志
//   - expression_style_utils.py  表达风格工具
//   - expression_utils.py    表达解析工具
//   - jargon_learner.py      黑话学习器
//   - jargon_miner.py        黑话矿工
//   - learning_text.py       学习文本提取
//   - pending_learning_buffer.py  待学习缓冲
//   - weighted_sampling.py   加权采样
package learn

import (
	"encoding/json"
	"math"
	"math/rand"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode"
)

// ExtractLearningText 只取发送者本次顶层文字，对应 Python 版 learning_text.extract_learning_text。
// 输入是消息组件的纯文本拼接。
func ExtractLearningText(textParts []string) string {
	var parts []string
	for _, t := range textParts {
		trimmed := strings.TrimSpace(t)
		if trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	return strings.Join(parts, " ")
}

// PendingBuffer 是按消息 ID 去重的会话学习缓冲，对应 Python 版 PendingLearningBuffer。
//
// 缓冲可能被消息接收协程与学习协程同时访问，因此所有字段都受锁保护。
type PendingBuffer struct {
	mu           sync.RWMutex
	items        map[string]string // messageID -> text
	order        []string          // 保持插入顺序
	maxSize      int
	droppedCount int
}

// NewPendingBuffer 创建待学习缓冲。
func NewPendingBuffer(maxSize int) *PendingBuffer {
	if maxSize <= 0 {
		maxSize = 100
	}
	return &PendingBuffer{items: map[string]string{}, maxSize: maxSize}
}

// Extend 追加素材。
func (b *PendingBuffer) Extend(items map[string]string) {
	if len(items) == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for id, text := range items {
		if _, exists := b.items[id]; exists {
			continue
		}
		b.items[id] = text
		b.order = append(b.order, id)
		if len(b.items) > b.maxSize {
			oldest := b.order[0]
			b.order = b.order[1:]
			delete(b.items, oldest)
			b.droppedCount++
		}
	}
}

// Snapshot 返回当前素材的文本列表（保持顺序）。
func (b *PendingBuffer) Snapshot() []string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make([]string, 0, len(b.order))
	for _, id := range b.order {
		if text, ok := b.items[id]; ok {
			out = append(out, text)
		}
	}
	return out
}

// Discard 移除已消费的批次。
//
// 旧实现用 map 重建 order，顺序会被随机打乱；这里按原顺序过滤，保证顺序稳定。
func (b *PendingBuffer) Discard(ids []string) {
	if len(ids) == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	removed := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		removed[id] = struct{}{}
	}
	kept := b.order[:0]
	for _, id := range b.order {
		if _, ok := removed[id]; ok {
			delete(b.items, id)
			continue
		}
		kept = append(kept, id)
	}
	b.order = kept
	// 清理不在顺序表中的孤儿条目。
	for id := range b.items {
		if !containsString(b.order, id) {
			delete(b.items, id)
		}
	}
}

// containsString 判断切片中是否包含指定字符串。
func containsString(list []string, target string) bool {
	for _, v := range list {
		if v == target {
			return true
		}
	}
	return false
}

// Len 返回当前素材数量。
func (b *PendingBuffer) Len() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return len(b.items)
}

// Clear 清空缓冲。
func (b *PendingBuffer) Clear() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.items = map[string]string{}
	b.order = nil
	b.droppedCount = 0
}

// DroppedCount 返回已淘汰数量。
func (b *PendingBuffer) DroppedCount() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.droppedCount
}

// WaitingDetail 返回等待详情，对应 Python 版 waiting_detail。
func (b *PendingBuffer) WaitingDetail(minimum int) string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	reason := "等待下次裁切补足"
	if len(b.items) >= minimum {
		reason = "已达到门槛，等待执行条件允许"
	}
	detail := "已累计 " + strconv.Itoa(len(b.items)) + "/" + strconv.Itoa(minimum) + " 条有效消息，" + reason + "（最多保留 " + strconv.Itoa(b.maxSize) + " 条）"
	if b.droppedCount > 0 {
		detail += "；已淘汰最旧的 " + strconv.Itoa(b.droppedCount) + " 条素材"
	}
	return detail
}

// WeightedSample 加权采样，对应 Python 版 weighted_sampling.weighted_sample。
// population 是带 count 字段的 map 列表。
//
// 旧实现并没有真正按权重采样：它总是选择累计权重刚好过半的那一项，
// 权重只影响"落在第几项"，与期望的加权概率分布无关。这里改为标准的
// "按权重轮盘抽样 + 不放回"实现。
func WeightedSample(population []map[string]any, k int) []map[string]any {
	return weightedSampleWithRand(population, k, rand.New(rand.NewSource(rand.Int63())))
}

// weightedSampleWithRand 是可注入随机源的加权采样实现，便于稳定测试。
func weightedSampleWithRand(population []map[string]any, k int, rng *rand.Rand) []map[string]any {
	if len(population) == 0 || k <= 0 {
		return nil
	}
	if len(population) <= k {
		out := make([]map[string]any, len(population))
		copy(out, population)
		return out
	}
	weights := computeWeights(population)
	selected := make([]map[string]any, 0, k)
	used := make([]bool, len(population))

	for n := 0; n < k; n++ {
		total := 0.0
		for i := range weights {
			if !used[i] {
				total += weights[i]
			}
		}
		idx := -1
		if total > 0 {
			target := rng.Float64() * total
			cumulative := 0.0
			for i := range weights {
				if used[i] {
					continue
				}
				cumulative += weights[i]
				if target < cumulative {
					idx = i
					break
				}
			}
		}
		if idx < 0 {
			// 权重全为 0 或浮点误差兜底：均匀随机挑一个未使用的元素。
			remaining := make([]int, 0, len(population))
			for i := range population {
				if !used[i] {
					remaining = append(remaining, i)
				}
			}
			if len(remaining) == 0 {
				break
			}
			idx = remaining[rng.Intn(len(remaining))]
		}
		used[idx] = true
		selected = append(selected, population[idx])
	}
	return selected
}

// computeWeights 根据 count 计算权重（1~5），对应 Python 版 _compute_weights。
func computeWeights(population []map[string]any) []float64 {
	if len(population) == 0 {
		return nil
	}
	counts := make([]float64, len(population))
	for i, item := range population {
		count := 1.0
		if c, ok := item["count"]; ok {
			switch v := c.(type) {
			case float64:
				count = v
			case float32:
				count = float64(v)
			case int:
				count = float64(v)
			case int8:
				count = float64(v)
			case int16:
				count = float64(v)
			case int32:
				count = float64(v)
			case int64:
				count = float64(v)
			case uint:
				count = float64(v)
			case uint8:
				count = float64(v)
			case uint16:
				count = float64(v)
			case uint32:
				count = float64(v)
			case uint64:
				count = float64(v)
			case json.Number:
				if parsed, err := v.Float64(); err == nil {
					count = parsed
				}
			}
		}
		if count < 0 || math.IsNaN(count) {
			count = 0
		}
		if math.IsInf(count, 1) {
			count = 0
		}
		counts[i] = count
	}
	minC, maxC := counts[0], counts[0]
	for _, c := range counts {
		if c < minC {
			minC = c
		}
		if c > maxC {
			maxC = c
		}
	}
	if maxC == minC {
		weights := make([]float64, len(counts))
		for i := range weights {
			weights[i] = 1.0
		}
		return weights
	}
	weights := make([]float64, len(counts))
	for i, c := range counts {
		normalized := (c - minC) / (maxC - minC)
		weights[i] = 1.0 + normalized*4.0
	}
	return weights
}

// NormalizeExpressionStyle 规范化表达风格，对应 Python 版 expression_style_utils.normalize_expression_style_for_learning。
//
// 形如 "使用 我嘞个xxxx" / "使用：我嘞个xxxx" 的写法都要归一化为 "我嘞个xxxx"，
// 否则带冒号的写法会被当成完全不同的风格，导致学习结果重复。
func NormalizeExpressionStyle(style string) string {
	normalized := strings.TrimSpace(style)
	if strings.HasPrefix(normalized, "使用") {
		normalized = strings.TrimSpace(normalized[len("使用"):])
		normalized = strings.TrimLeft(normalized, ":：")
		normalized = strings.TrimSpace(normalized)
	}
	return normalized
}

// PromptExampleExpressionStyles 是 prompt 示例中可能泄漏的表达风格。
var promptExampleExpressionStyles = map[string]struct{}{
	"我嘞个xxxx": {},
	"对对对":     {},
	"这么强！":    {},
}

// IsPromptExampleExpressionStyle 判断是否是 prompt 示例泄漏。
func IsPromptExampleExpressionStyle(style string) bool {
	normalized := NormalizeExpressionStyle(style)
	_, ok := promptExampleExpressionStyles[normalized]
	return ok
}

// codeFencePattern 匹配 markdown 代码围栏。
var codeFencePattern = regexp.MustCompile("(?s)```(?:json)?\\s*(.*?)\\s*```")

// ParseExpressionResponse 解析 LLM 返回的表达方式 JSON，对应 Python 版 parse_expression_response。
// 返回 (expressions, jargon_entries)。
func ParseExpressionResponse(response string) ([]ExpressionItem, []JargonItem) {
	if strings.TrimSpace(response) == "" {
		return nil, nil
	}
	raw := strings.TrimSpace(response)
	// 剥离代码围栏。
	if m := codeFencePattern.FindStringSubmatch(raw); len(m) >= 2 {
		raw = strings.TrimSpace(m[1])
	}
	// 尝试解析 JSON。
	parsed, ok := tryParseJSON(raw)
	if !ok {
		return nil, nil
	}
	var parsedList []map[string]any
	switch v := parsed.(type) {
	case map[string]any:
		parsedList = []map[string]any{v}
	case []any:
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				parsedList = append(parsedList, m)
			}
		}
	default:
		return nil, nil
	}
	var expressions []ExpressionItem
	var jargons []JargonItem
	for _, item := range parsedList {
		situation, _ := item["situation"].(string)
		style, _ := item["style"].(string)
		id := parseItemID(item["id"])
		situation = strings.TrimSpace(situation)
		style = NormalizeExpressionStyle(strings.TrimSpace(style))
		id = strings.TrimSpace(id)
		if situation != "" && style != "" && id != "" {
			expressions = append(expressions, ExpressionItem{Situation: situation, Style: style, SourceID: id})
			continue
		}
		content, _ := item["content"].(string)
		content = strings.TrimSpace(content)
		if content != "" && id != "" {
			jargons = append(jargons, JargonItem{Content: content, SourceID: id})
		}
	}
	return expressions, jargons
}

// parseItemID 解析来源 id。
//
// LLM 常把 id 输出成数字（"id": 3），旧实现只接受字符串，
// 导致整条学习结果被静默丢弃，这里兼容数字与 json.Number。
func parseItemID(raw any) string {
	switch v := raw.(type) {
	case string:
		return strings.TrimSpace(v)
	case json.Number:
		return strings.TrimSpace(v.String())
	case float64:
		if v == math.Trunc(v) {
			return strconv.FormatInt(int64(v), 10)
		}
		return strconv.FormatFloat(v, 'f', -1, 64)
	case float32:
		return parseItemID(float64(v))
	case int:
		return strconv.Itoa(v)
	case int8:
		return strconv.FormatInt(int64(v), 10)
	case int16:
		return strconv.FormatInt(int64(v), 10)
	case int32:
		return strconv.FormatInt(int64(v), 10)
	case int64:
		return strconv.FormatInt(v, 10)
	case uint:
		return strconv.FormatUint(uint64(v), 10)
	case uint8:
		return strconv.FormatUint(uint64(v), 10)
	case uint16:
		return strconv.FormatUint(uint64(v), 10)
	case uint32:
		return strconv.FormatUint(uint64(v), 10)
	case uint64:
		return strconv.FormatUint(v, 10)
	default:
		return ""
	}
}

// ExpressionItem 是表达方式候选项。
type ExpressionItem struct {
	Situation string
	Style     string
	SourceID  string
}

// JargonItem 是黑话候选项。
type JargonItem struct {
	Content  string
	SourceID string
}

// ParseJargonResponse 解析黑话 LLM 响应，对应 Python 版 parse_jargon_response。
func ParseJargonResponse(response string) []JargonItem {
	_, jargons := ParseExpressionResponse(response)
	return jargons
}

// IsSingleCharJargon 判断是否是单字黑话，对应 Python 版 is_single_char_jargon。
func IsSingleCharJargon(content string) bool {
	if len([]rune(content)) != 1 {
		return false
	}
	r := []rune(content)[0]
	if r >= '\u4e00' && r <= '\u9fff' {
		return true
	}
	if r >= 'a' && r <= 'z' {
		return true
	}
	if r >= 'A' && r <= 'Z' {
		return true
	}
	if r >= '0' && r <= '9' {
		return true
	}
	return false
}

// tryParseJSON 尝试解析 JSON。
func tryParseJSON(text string) (any, bool) {
	var result any
	if err := json.Unmarshal([]byte(text), &result); err == nil {
		return result, true
	}
	// 尝试修复中文引号后解析。
	fixed := fixChineseQuotes(text)
	if err := json.Unmarshal([]byte(fixed), &result); err == nil {
		return result, true
	}
	return nil, false
}

// fixChineseQuotes 修复 JSON 字符串值中的中文引号，对应 Python 版 fix_chinese_quotes_in_json。
func fixChineseQuotes(text string) string {
	var b strings.Builder
	inString := false
	escapeNext := false
	for _, r := range text {
		if escapeNext {
			b.WriteRune(r)
			escapeNext = false
			continue
		}
		if r == '\\' {
			b.WriteRune(r)
			escapeNext = true
			continue
		}
		if r == '"' {
			inString = !inString
			b.WriteRune(r)
			continue
		}
		if inString && (r == '\u201c' || r == '\u201d') {
			b.WriteString("\\\"")
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// ContainsCJK 判断是否包含 CJK 字符。
func ContainsCJK(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}
