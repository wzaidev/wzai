package skills

// 本文件实现 SKILL.md 的最小 YAML frontmatter 解析与渲染。
//
// 对齐 reference/hermes-agent-main/agent/skill_utils.py 的 parse_frontmatter：
// frontmatter 由首行 `---` 与下一行 `---` 围栏界定，围栏内是 YAML，围栏外是
// Markdown 正文。为不引入 YAML 依赖，这里只实现技能文件实际用到的子集：
//
//   - 标量：name: obsidian / description: "带引号的描述"
//   - 行内列表：platforms: [linux, macos, windows]
//   - 2 空格缩进的嵌套映射：metadata: -> hermes: -> tags: [...]
//   - 块列表：
//     environments:
//       - kanban
//   - 注释：整行 # 注释与行尾 ` #` 注释
//
// 解析器保持宽容：无法识别的行直接跳过，绝不因为格式问题丢掉整个技能。

import (
	"fmt"
	"sort"
	"strings"
)

// fmLine 是 frontmatter 中的一行（已去掉注释与空行）。
type fmLine struct {
	indent int
	text   string
	num    int
}

// ParseFrontmatter 解析 SKILL.md 内容，返回 frontmatter 映射与正文。
//
// 没有 frontmatter 或围栏未闭合时返回空映射，并把完整内容当作正文——
// 与 Python 版 parse_frontmatter 的兜底行为一致。
func ParseFrontmatter(content string) (map[string]any, string) {
	content = strings.TrimPrefix(content, "\ufeff")
	lines := strings.Split(content, "\n")
	for i := range lines {
		lines[i] = strings.TrimSuffix(lines[i], "\r")
	}
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return map[string]any{}, content
	}
	end := -1
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "---" {
			end = i
			break
		}
	}
	if end < 0 {
		return map[string]any{}, content
	}

	frontmatter := parseYAML(strings.Join(lines[1:end], "\n"))
	// 与 Python 版正则 `\n---\s*\n` 一致：围栏后的空白行不属于正文。
	body := strings.Join(lines[end+1:], "\n")
	body = strings.TrimLeft(body, "\r\n")
	// 尾部换行不影响语义，统一去掉以便往返一致。
	body = strings.TrimRight(body, "\r\n")
	return frontmatter, body
}

// parseYAML 解析 frontmatter 子集；无法识别的行被忽略。
func parseYAML(raw string) map[string]any {
	p := &yamlParser{lines: scanLines(raw)}
	if len(p.lines) == 0 {
		return map[string]any{}
	}
	block := p.parseMap(p.lines[0].indent)
	if block == nil {
		return map[string]any{}
	}
	return block
}

// scanLines 去掉空行/整行注释并记录缩进。
func scanLines(raw string) []fmLine {
	out := make([]fmLine, 0, 16)
	for i, line := range strings.Split(raw, "\n") {
		line = strings.TrimSuffix(line, "\r")
		line = strings.TrimRight(line, " \t")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := 0
		for indent < len(line) && line[indent] == ' ' {
			indent++
		}
		// 制表符按 2 个空格处理（YAML 禁止 tab，但编辑器偶尔会写进来）。
		for indent < len(line) && line[indent] == '\t' {
			indent += 2
		}
		text := strings.TrimLeft(line, " \t")
		out = append(out, fmLine{indent: indent, text: text, num: i + 1})
	}
	return out
}

// yamlParser 是逐行递归下降的极简 YAML 解析器。
type yamlParser struct {
	lines []fmLine
	pos   int
}

// peek 返回下一条未消费的行。
func (p *yamlParser) peek() *fmLine {
	if p.pos >= len(p.lines) {
		return nil
	}
	return &p.lines[p.pos]
}

// parseMap 解析缩进为 indent 的键值块。
func (p *yamlParser) parseMap(indent int) map[string]any {
	out := map[string]any{}
	for p.pos < len(p.lines) {
		ln := p.lines[p.pos]
		if ln.indent < indent {
			break
		}
		if isListLine(ln.text) {
			break
		}
		if ln.indent > indent {
			// 上一层没有消费掉的异常缩进，跳过避免死循环。
			p.pos++
			continue
		}
		key, rest, ok := splitKey(ln.text)
		if !ok {
			p.pos++
			continue
		}
		p.pos++
		rest = strings.TrimSpace(stripTrailingComment(rest))
		if rest != "" {
			out[key] = parseScalar(rest)
			continue
		}
		next := p.peek()
		switch {
		case next == nil:
			out[key] = ""
		case next.indent > indent && isListLine(next.text):
			out[key] = p.parseList(next.indent)
		case next.indent > indent:
			nested := p.parseMap(next.indent)
			if nested == nil {
				nested = map[string]any{}
			}
			out[key] = nested
		default:
			out[key] = ""
		}
	}
	return out
}

// parseList 解析缩进为 indent 的 `- item` 块列表。
func (p *yamlParser) parseList(indent int) []string {
	out := make([]string, 0, 4)
	for p.pos < len(p.lines) {
		ln := p.lines[p.pos]
		if ln.indent != indent || !isListLine(ln.text) {
			break
		}
		item := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(ln.text), "-"))
		p.pos++
		item = strings.TrimSpace(stripTrailingComment(item))
		if item == "" {
			// `-` 下挂嵌套结构（如 required_credential_files），整体跳过。
			for p.pos < len(p.lines) && p.lines[p.pos].indent > indent {
				p.pos++
			}
			continue
		}
		// `- path: xxx` 这类列表元素是映射，技能字段用不到，跳过并消费子行。
		if _, _, ok := splitKey(item); ok && looksLikeMapItem(p, indent) {
			for p.pos < len(p.lines) && p.lines[p.pos].indent > indent {
				p.pos++
			}
			continue
		}
		out = append(out, unquote(item))
	}
	return out
}

// looksLikeMapItem 判断当前 `- key: value` 后面是否还跟着更深的缩进。
func looksLikeMapItem(p *yamlParser, indent int) bool {
	next := p.peek()
	return next != nil && next.indent > indent
}

// isListLine 判断一行是否是块列表项。
func isListLine(text string) bool {
	return text == "-" || strings.HasPrefix(text, "- ")
}

// splitKey 以第一个不在引号内的冒号切分 `key: value`。
func splitKey(text string) (key, value string, ok bool) {
	inSingle, inDouble := false, false
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '\'':
			if !inDouble {
				inSingle = !inSingle
			}
		case '"':
			if !inSingle {
				inDouble = !inDouble
			}
		case ':':
			if inSingle || inDouble {
				continue
			}
			// 冒号后必须是空白或行尾，避免把 URL 当成键。
			if i+1 < len(text) && text[i+1] != ' ' && text[i+1] != '\t' {
				continue
			}
			return strings.TrimSpace(text[:i]), strings.TrimSpace(text[i+1:]), true
		}
	}
	return "", "", false
}

// stripTrailingComment 去掉不在引号内的行尾注释（` #...`）。
func stripTrailingComment(s string) string {
	inSingle, inDouble := false, false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\'':
			if !inDouble {
				inSingle = !inSingle
			}
		case '"':
			if !inSingle {
				inDouble = !inDouble
			}
		case '#':
			if inSingle || inDouble {
				continue
			}
			if i == 0 || s[i-1] == ' ' || s[i-1] == '\t' {
				return strings.TrimRight(s[:i], " \t")
			}
		}
	}
	return s
}

// parseScalar 解析标量与行内列表。
func parseScalar(raw string) any {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "[") {
		if end := strings.LastIndex(raw, "]"); end > 0 {
			return parseInlineList(raw[1:end])
		}
	}
	if isQuoted(raw) {
		return unquote(raw)
	}
	switch strings.ToLower(raw) {
	case "true":
		return true
	case "false":
		return false
	}
	return unquote(raw)
}

// parseInlineList 解析 `[a, b, "c, d"]`。
func parseInlineList(inner string) []string {
	inner = strings.TrimSpace(inner)
	if inner == "" {
		return []string{}
	}
	out := make([]string, 0, 4)
	var cur strings.Builder
	inSingle, inDouble := false, false
	flush := func() {
		item := strings.TrimSpace(cur.String())
		cur.Reset()
		if item != "" {
			out = append(out, unquote(item))
		}
	}
	for i := 0; i < len(inner); i++ {
		ch := inner[i]
		switch ch {
		case '\'':
			if !inDouble {
				inSingle = !inSingle
			}
			cur.WriteByte(ch)
		case '"':
			if !inSingle {
				inDouble = !inDouble
			}
			cur.WriteByte(ch)
		case ',':
			if inSingle || inDouble {
				cur.WriteByte(ch)
				continue
			}
			flush()
		default:
			cur.WriteByte(ch)
		}
	}
	flush()
	return out
}

// isQuoted 判断值是否被引号包裹。
func isQuoted(s string) bool {
	if len(s) < 2 {
		return false
	}
	return (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')
}

// unquote 去掉成对引号并还原转义。
func unquote(s string) string {
	s = strings.TrimSpace(s)
	if len(s) < 2 {
		return s
	}
	if s[0] == '"' && s[len(s)-1] == '"' {
		body := s[1 : len(s)-1]
		body = strings.ReplaceAll(body, `\"`, `"`)
		body = strings.ReplaceAll(body, `\\`, `\`)
		body = strings.ReplaceAll(body, `\n`, "\n")
		return body
	}
	if s[0] == '\'' && s[len(s)-1] == '\'' {
		return strings.ReplaceAll(s[1:len(s)-1], "''", "'")
	}
	return s
}

// ---------------------------------------------------------------------------
// 渲染
// ---------------------------------------------------------------------------

// 渲染时优先输出的键顺序（其余键按字典序追加）。
var preferredKeys = []string{
	"name", "description", "version", "author", "license",
	"platforms", "requires", "tags", "enabled", "category", "related_skills",
}

// RenderSkillFile 把 frontmatter 与正文渲染为 SKILL.md 文本。
func RenderSkillFile(frontmatter map[string]any, body string) string {
	var b strings.Builder
	b.WriteString("---\n")
	writeMapYAML(&b, frontmatter, 0)
	b.WriteString("---\n\n")
	b.WriteString(strings.TrimLeft(body, "\r\n"))
	if !strings.HasSuffix(body, "\n") {
		b.WriteString("\n")
	}
	return b.String()
}

// writeMapYAML 按缩进输出映射。
func writeMapYAML(b *strings.Builder, m map[string]any, indent int) {
	keys := orderedKeys(m)
	pad := strings.Repeat(" ", indent)
	for _, key := range keys {
		switch v := m[key].(type) {
		case map[string]any:
			fmt.Fprintf(b, "%s%s:\n", pad, key)
			writeMapYAML(b, v, indent+2)
		case []string:
			items := make([]string, 0, len(v))
			for _, item := range v {
				items = append(items, quoteScalar(item))
			}
			fmt.Fprintf(b, "%s%s: [%s]\n", pad, key, strings.Join(items, ", "))
		case bool:
			if v {
				fmt.Fprintf(b, "%s%s: true\n", pad, key)
			} else {
				fmt.Fprintf(b, "%s%s: false\n", pad, key)
			}
		default:
			fmt.Fprintf(b, "%s%s: %s\n", pad, key, quoteScalar(fmt.Sprint(v)))
		}
	}
}

// orderedKeys 返回优先键在前、其余按字典序排列的键列表。
func orderedKeys(m map[string]any) []string {
	seen := make(map[string]bool, len(m))
	out := make([]string, 0, len(m))
	for _, key := range preferredKeys {
		if _, ok := m[key]; ok {
			out = append(out, key)
			seen[key] = true
		}
	}
	rest := make([]string, 0, len(m))
	for key := range m {
		if !seen[key] {
			rest = append(rest, key)
		}
	}
	sort.Strings(rest)
	return append(out, rest...)
}

// quoteScalar 在必要时给标量加双引号，保证渲染结果能被本包解析回来。
func quoteScalar(s string) string {
	if s == "" {
		return `""`
	}
	need := false
	switch strings.ToLower(s) {
	case "true", "false", "null", "~", "yes", "no", "on", "off":
		need = true
	}
	if !need {
		for _, ch := range s {
			if strings.ContainsRune(":#[]{}<>\"',\n\r\t", ch) {
				need = true
				break
			}
		}
	}
	if !need {
		if strings.HasPrefix(s, " ") || strings.HasSuffix(s, " ") ||
			strings.HasPrefix(s, "-") || strings.HasPrefix(s, "?") ||
			strings.HasPrefix(s, "&") || strings.HasPrefix(s, "*") ||
			strings.HasPrefix(s, "!") || strings.HasPrefix(s, "|") ||
			strings.HasPrefix(s, ">") || strings.HasPrefix(s, "@") ||
			strings.HasPrefix(s, "`") {
			need = true
		}
	}
	if !need {
		return s
	}
	escaped := strings.ReplaceAll(s, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	escaped = strings.ReplaceAll(escaped, "\n", `\n`)
	escaped = strings.ReplaceAll(escaped, "\r", "")
	escaped = strings.ReplaceAll(escaped, "\t", " ")
	return `"` + escaped + `"`
}

// ---------------------------------------------------------------------------
// 取值辅助
// ---------------------------------------------------------------------------

// asString 把任意 YAML 值转成字符串。
func asString(v any) string {
	switch val := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(val)
	case bool:
		if val {
			return "true"
		}
		return "false"
	default:
		return strings.TrimSpace(fmt.Sprint(val))
	}
}

// asStringList 把标量或列表统一成去空字符串列表。
func asStringList(v any) []string {
	switch val := v.(type) {
	case nil:
		return nil
	case []string:
		out := make([]string, 0, len(val))
		for _, item := range val {
			if item = strings.TrimSpace(item); item != "" {
				out = append(out, item)
			}
		}
		return out
	case string:
		if strings.TrimSpace(val) == "" {
			return nil
		}
		return []string{strings.TrimSpace(val)}
	default:
		s := asString(val)
		if s == "" {
			return nil
		}
		return []string{s}
	}
}

// asMap 取出嵌套映射。
func asMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return nil
}
