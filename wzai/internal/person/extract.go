package person

// 人物记忆点（事实）的抽取与去重。
//
// 背景：person_info.memory_points 存的是「关于这个人的稳定事实」
// （"用户喜欢喝咖啡"之类）。以前这个列表只能整体覆盖写入，
// 既没有抽取入口，也没有去重与空值约束：
//   - 同一件事在两条消息里各写一次 → 档案里出现两条一模一样的记忆点；
//   - 空串 / 纯空白 / 纯标点也能被写进去 → 档案里出现毫无信息量的条目。
// 这里补上最小的一套约束：抽取、去重、忽略无信息量的片段。

import (
	"strings"
	"unicode"
)

// factSeparators 是切分候选事实的句子/行分隔符。
//
// 注意不包含 '.'：小数与域名（3.5、example.com）会被切碎。
var factSeparators = "。！？；!?;\n\r"

// ExtractMemoryPoints 从一段原始消息里抽取候选记忆点。
//
// 规则：
//   - 按句号/问号/感叹号/分号/换行切分成候选片段；
//   - 去掉首尾空白并把内部空白折叠成单个空格；
//   - 丢弃没有文字或数字的片段（纯标点、纯符号）；
//   - 丢弃过短的片段（少于 2 个字符）；
//   - 同一段消息里重复出现的事实只保留第一次。
//
// 返回的顺序即首次出现顺序。
func ExtractMemoryPoints(text string) []string {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	parts := strings.FieldsFunc(text, func(r rune) bool {
		return strings.ContainsRune(factSeparators, r)
	})
	seen := make(map[string]struct{}, len(parts))
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		normalized := normalizeMemoryPoint(part)
		if normalized == "" {
			continue
		}
		if _, ok := seen[normalized]; ok {
			continue
		}
		seen[normalized] = struct{}{}
		out = append(out, normalized)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// AddMemoryPoints 把候选记忆点合并进人物的记忆点列表。
//
// 规则：
//   - 忽略空串 / 纯空白 / 纯标点的候选；
//   - 与已有记忆点重复的候选不再添加（同一件事只留一条）；
//   - 已存在的记忆点不会被改写，顺序保持不变。
//
// 返回本次真正新增的记忆点。调用方随后调用 SyncToDatabase 落库。
func (p *Person) AddMemoryPoints(points ...string) []string {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	seen := make(map[string]struct{}, len(p.MemoryPoints))
	for _, item := range p.MemoryPoints {
		seen[normalizeMemoryPoint(item)] = struct{}{}
	}

	added := make([]string, 0, len(points))
	for _, point := range points {
		normalized := normalizeMemoryPoint(point)
		if normalized == "" {
			continue
		}
		if _, ok := seen[normalized]; ok {
			continue
		}
		seen[normalized] = struct{}{}
		p.MemoryPoints = append(p.MemoryPoints, normalized)
		added = append(added, normalized)
	}
	if len(added) == 0 {
		return nil
	}
	return added
}

// AddMemoryPointsFromText 从一段原始消息抽取事实并合并进人物的记忆点列表。
//
// 这是「抽取 + 去重」的完整入口：同一条消息里把同一件事说两遍，
// 档案里也只会有一条。
func (p *Person) AddMemoryPointsFromText(text string) []string {
	return p.AddMemoryPoints(ExtractMemoryPoints(text)...)
}

// normalizeMemoryPoint 规范化一条记忆点：
// 去首尾空白、内部空白折叠成单个空格；
// 没有文字或数字（纯标点/纯符号）时返回空串，表示「这条没有信息量」。
func normalizeMemoryPoint(point string) string {
	normalized := strings.Join(strings.Fields(point), " ")
	if normalized == "" {
		return ""
	}
	hasContent := false
	for _, r := range normalized {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			hasContent = true
			break
		}
	}
	if !hasContent {
		return ""
	}
	// 少于 2 个字符的片段（例如单独的「嗯」）不构成事实。
	if len([]rune(normalized)) < 2 {
		return ""
	}
	return normalized
}
