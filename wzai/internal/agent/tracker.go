package agent

// 本文件对应 Python 版 src/agent/tracker.py（MaiBot v1.5.0）：
// 外接 ACP Agent 的任务台账、按会话运行状态、原生 Plan 进度、会话控件
// （模式/配置选项）与待审批权限记录。
//
// Python 版是单线程 asyncio 模型；Go 侧为可安全跨 goroutine 调用加了互斥锁。

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// TaskStatus 是任务台账状态。
type TaskStatus string

const (
	TaskStatusQueued    TaskStatus = "queued"
	TaskStatusRunning   TaskStatus = "running"
	TaskStatusCompleted TaskStatus = "completed"
	TaskStatusFailed    TaskStatus = "failed"
	TaskStatusCancelled TaskStatus = "cancelled"
	TaskStatusTimedOut  TaskStatus = "timed_out"
)

// ScopeActivityState 是作用域活动状态。
type ScopeActivityState string

const (
	ScopeStateIdle     ScopeActivityState = "idle"
	ScopeStateThinking ScopeActivityState = "thinking"
	ScopeStateTool     ScopeActivityState = "tool"
)

// Scope key 常量与 Python 版 tracker.py 一致。
const (
	// SharedScopeKey 是共享会话模式下的统一 scope。
	SharedScopeKey = "__shared__"
	// DirectScopeKey 是 WebUI 直连任务使用的 scope。
	DirectScopeKey = "__direct__"
	// MaxRecentTasks 是最近任务台账的默认条数上限。
	MaxRecentTasks = 100
	// summaryMaxChars 是任务请求摘要的最大字符数。
	summaryMaxChars = 120
	// maxConfigOptions / maxOptionChoices / maxOptionTextLen / maxOptionDescLen 与 Python 版一致。
	maxConfigOptions = 16
	maxOptionChoices = 64
	maxOptionTextLen = 256
	maxOptionDescLen = 1024
)

var (
	relayHeaderRE  = regexp.MustCompile(`^\[传话 [^\n\]]+\]\s*\n?`)
	planCheckboxRE = regexp.MustCompile(`^\s*(?:[-*+]|\d+[.)])\s*\[([ xX~/-])\]\s*(.+?)\s*$`)
	planBulletRE   = regexp.MustCompile(`^\s*(?:[-*+]|\d+[.)])\s+(.+?)\s*$`)
)

// ---------------------------------------------------------------------------
// 作用域解析与摘要辅助
// ---------------------------------------------------------------------------

// ResolveRecordScope 按当前会话隔离模式解析队列记录归属的 scope_key，
// 避免切回 shared 后仍挂在旧聊天 Tab 下。
func ResolveRecordScope(record map[string]any, scopeResolver func(string) string, usesPerChat *bool) string {
	if scopeResolver == nil {
		scopeResolver = func(s string) string { return s }
	}
	origin := stringValueOrEmpty(record["reply_to"])
	explicit := strings.TrimSpace(stringValueOrEmpty(record["scope_key"]))
	if explicit != "" {
		if usesPerChat != nil && !*usesPerChat {
			return SharedScopeKey
		}
		if (usesPerChat != nil && *usesPerChat) ||
			(explicit != SharedScopeKey && explicit != DirectScopeKey && scopeResolver(explicit) == explicit) {
			return explicit
		}
	}
	return scopeResolver(origin)
}

// stringValueOrEmpty 提取字符串值；非字符串返回空串（对应 Python str(x or "") 的常见形态）。
func stringValueOrEmpty(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// SummarizeRequestText 提取任务请求的简洁单行摘要，剥离传话固定头。
func SummarizeRequestText(text string) string {
	cleaned := relayHeaderRE.ReplaceAllString(strings.TrimSpace(text), "")
	singleLine := strings.Join(strings.Fields(cleaned), " ")
	if utf8Len(singleLine) <= summaryMaxChars {
		return singleLine
	}
	return strings.TrimRight(truncateRunes(singleLine, summaryMaxChars-1), " \t\r\n") + "…"
}

// ExtractRecordSummary 从队列记录提取摘要文本，用于重启恢复任务台账。
func ExtractRecordSummary(record map[string]any) string {
	var parts []string
	for _, item := range toMapSlice(record["items"]) {
		for _, part := range toMapSlice(item["parts"]) {
			if t, _ := part["type"].(string); t == "text" {
				if text, ok := part["text"].(string); ok && strings.TrimSpace(text) != "" {
					parts = append(parts, text)
				}
			}
		}
	}
	return SummarizeRequestText(strings.Join(parts, "\n"))
}

// toMapSlice 把 []any / []map[string]any 归一化成 []map[string]any（忽略非对象项）。
func toMapSlice(v any) []map[string]any {
	switch s := v.(type) {
	case []map[string]any:
		return s
	case []any:
		out := make([]map[string]any, 0, len(s))
		for _, item := range s {
			if m, ok := item.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	case []map[string]string:
		out := make([]map[string]any, 0, len(s))
		for _, item := range s {
			m := make(map[string]any, len(item))
			for k, v := range item {
				m[k] = v
			}
			out = append(out, m)
		}
		return out
	default:
		return nil
	}
}

func utf8Len(s string) int { return len([]rune(s)) }

func round1(v float64) float64 {
	if v <= 0 {
		return 0
	}
	return math.Round(v*10) / 10
}

func cloneAnyMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func cloneMapSlice(in []map[string]any) []map[string]any {
	if in == nil {
		return nil
	}
	out := make([]map[string]any, len(in))
	for i := range in {
		out[i] = cloneAnyMap(in[i])
	}
	return out
}

func cloneStringMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneStringSlice(in []string) []string {
	if in == nil {
		return []string{}
	}
	return append([]string(nil), in...)
}

// ---------------------------------------------------------------------------
// Plan 规范化与解析
// ---------------------------------------------------------------------------

// NormalizePlanEntries 规范化 ACP v1 sessionUpdate='plan' 的条目列表。
func NormalizePlanEntries(rawEntries any) []map[string]any {
	normalized := make([]map[string]any, 0)
	for _, entry := range toMapSlice(rawEntries) {
		content, ok := entry["content"].(string)
		if !ok || strings.TrimSpace(content) == "" {
			continue
		}
		status := "pending"
		if rawStatus, ok := entry["status"].(string); ok &&
			(rawStatus == "pending" || rawStatus == "in_progress" || rawStatus == "completed") {
			status = rawStatus
		}
		item := map[string]any{"content": strings.TrimSpace(content), "status": status}
		if priority, ok := entry["priority"].(string); ok && strings.TrimSpace(priority) != "" {
			item["priority"] = strings.TrimSpace(priority)
		}
		normalized = append(normalized, item)
	}
	return normalized
}

// splitLinesLikePython 按 Python str.splitlines 的常见口径切行（\r\n / \n / \r）。
func splitLinesLikePython(s string) []string {
	if s == "" {
		return nil
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lines := strings.Split(s, "\n")
	if strings.HasSuffix(s, "\n") {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// ParsePlanMarkdown 将 ACP v1 plan_update(type='markdown') 文本解析为标准化计划条目。
func ParsePlanMarkdown(markdown string) []map[string]any {
	entries := make([]map[string]any, 0)
	for _, rawLine := range splitLinesLikePython(markdown) {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if m := planCheckboxRE.FindStringSubmatch(rawLine); m != nil {
			mark := strings.ToLower(m[1])
			content := strings.TrimSpace(m[2])
			status := "pending"
			switch mark {
			case "x":
				status = "completed"
			case "-", "~", "/":
				status = "in_progress"
			}
			if content != "" {
				entries = append(entries, map[string]any{
					"content": content, "status": status, "priority": "medium",
				})
			}
			continue
		}
		if m := planBulletRE.FindStringSubmatch(rawLine); m != nil {
			content := strings.TrimSpace(m[1])
			if content != "" {
				entries = append(entries, map[string]any{
					"content": content, "status": "pending", "priority": "medium",
				})
			}
		}
	}
	if len(entries) == 0 && strings.TrimSpace(markdown) != "" {
		firstLine := ""
		for _, raw := range splitLinesLikePython(markdown) {
			if t := strings.TrimSpace(raw); t != "" {
				firstLine = t
				break
			}
		}
		if firstLine != "" {
			entries = append(entries, map[string]any{
				"content": truncateRunes(firstLine, 240), "status": "in_progress", "priority": "medium",
			})
		}
	}
	return entries
}

// ---------------------------------------------------------------------------
// usage / modes / configOptions 规范化
// ---------------------------------------------------------------------------

func intValue(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case int32:
		return int(n), true
	case float64:
		if math.Trunc(n) == n && !math.IsInf(n, 0) && !math.IsNaN(n) {
			return int(n), true
		}
		return 0, false
	case json.Number:
		i, err := n.Int64()
		if err != nil {
			return 0, false
		}
		return int(i), true
	default:
		return 0, false
	}
}

func floatValue(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

// NormalizeUsagePayload 归一化 ACP usage_update 载荷
// （兼容累计 token 统计与 ACP v1 上下文窗口 used/size 字段）。
func NormalizeUsagePayload(rawUsage any) map[string]int {
	raw, ok := rawUsage.(map[string]any)
	if !ok {
		return nil
	}
	source := raw
	if nested, ok := raw["usage"].(map[string]any); ok {
		source = nested
	}
	type mappingEntry struct {
		target     string
		candidates []string
	}
	mapping := []mappingEntry{
		{"total_tokens", []string{"totalTokens", "total_tokens"}},
		{"input_tokens", []string{"inputTokens", "input_tokens"}},
		{"output_tokens", []string{"outputTokens", "output_tokens"}},
		{"cached_read_tokens", []string{"cachedReadTokens", "cached_read_tokens"}},
		{"thought_tokens", []string{"thoughtTokens", "thought_tokens"}},
		{"context_used", []string{"used", "contextUsed", "context_used"}},
		{"context_size", []string{"size", "contextSize", "context_size"}},
	}
	out := map[string]int{}
	for _, entry := range mapping {
		for _, container := range []map[string]any{source, raw} {
			if container == nil {
				continue
			}
			matched := false
			for _, cand := range entry.candidates {
				if val, ok := container[cand]; ok && val != nil {
					if n, ok := intValue(val); ok && n >= 0 {
						out[entry.target] = n
						matched = true
						break
					}
				}
			}
			if matched {
				break
			}
		}
	}
	if _, hasTotal := out["total_tokens"]; !hasTotal {
		in, hasIn := out["input_tokens"]
		o, hasOut := out["output_tokens"]
		if hasIn || hasOut {
			out["total_tokens"] = in + o
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func boundedText(value any, limit int) string {
	s, ok := value.(string)
	if !ok {
		return ""
	}
	return truncateRunes(strings.TrimSpace(s), limit)
}

func cloneModesValue(modes map[string]any) map[string]any {
	if modes == nil {
		return nil
	}
	out := cloneAnyMap(modes)
	available := toMapSlice(modes["available_modes"])
	if available != nil {
		copied := make([]map[string]any, len(available))
		for i := range available {
			copied[i] = cloneAnyMap(available[i])
		}
		out["available_modes"] = copied
	}
	return out
}

// NormalizeSessionModes 归一化 ACP 会话模式状态（modes: currentModeId / availableModes）。
func NormalizeSessionModes(rawModes any) map[string]any {
	raw, ok := rawModes.(map[string]any)
	if !ok {
		return nil
	}
	rawList, ok := asAnySlice(raw["availableModes"])
	if !ok {
		return nil
	}
	seen := map[string]struct{}{}
	available := make([]map[string]any, 0)
	for _, itemAny := range rawList {
		entry, ok := itemAny.(map[string]any)
		if !ok {
			continue
		}
		modeID := boundedText(entry["id"], maxOptionTextLen)
		if modeID == "" {
			continue
		}
		if _, dup := seen[modeID]; dup {
			continue
		}
		seen[modeID] = struct{}{}
		item := map[string]any{
			"id":   modeID,
			"name": stringOr(boundedText(entry["name"], maxOptionTextLen), modeID),
		}
		if desc := boundedText(entry["description"], maxOptionDescLen); desc != "" {
			item["description"] = desc
		}
		available = append(available, item)
		if len(available) >= maxOptionChoices {
			break
		}
	}
	if len(available) == 0 {
		return nil
	}
	currentModeID := boundedText(raw["currentModeId"], maxOptionTextLen)
	if _, ok := seen[currentModeID]; !ok {
		currentModeID, _ = available[0]["id"].(string)
	}
	return map[string]any{
		"current_mode_id": currentModeID,
		"available_modes": available,
	}
}

func stringOr(s, fallback string) string {
	if s != "" {
		return s
	}
	return fallback
}

func flattenSelectChoices(rawOptions any) []map[string]any {
	rawList, ok := asAnySlice(rawOptions)
	if !ok {
		return nil
	}
	flattened := make([]map[string]any, 0, len(rawList))
	for _, candidateAny := range rawList {
		candidate, ok := candidateAny.(map[string]any)
		if !ok {
			continue
		}
		if nested, ok := asAnySlice(candidate["options"]); ok {
			for _, childAny := range nested {
				if child, ok := childAny.(map[string]any); ok {
					flattened = append(flattened, child)
				}
			}
		} else {
			flattened = append(flattened, candidate)
		}
	}
	seen := map[string]struct{}{}
	choices := make([]map[string]any, 0)
	for _, entry := range flattened {
		rawVal, ok := entry["value"].(string)
		if !ok {
			continue
		}
		val := truncateRunes(strings.TrimSpace(rawVal), maxOptionTextLen)
		if _, dup := seen[val]; dup {
			continue
		}
		seen[val] = struct{}{}
		item := map[string]any{
			"value": val,
			"name":  stringOr(boundedText(entry["name"], maxOptionTextLen), val),
		}
		if desc := boundedText(entry["description"], maxOptionDescLen); desc != "" {
			item["description"] = desc
		}
		choices = append(choices, item)
		if len(choices) >= maxOptionChoices {
			break
		}
	}
	return choices
}

// pyTruthy 近似 Python bool(value) 的真值判断（用于 boolean 配置项）。
func pyTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case int:
		return x != 0
	case int64:
		return x != 0
	case float64:
		return x != 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	default:
		return true
	}
}

// NormalizeConfigOptions 归一化 ACP configOptions（支持分组 select 与 boolean 类型）。
func NormalizeConfigOptions(rawOptions any) []map[string]any {
	rawList, ok := asAnySlice(rawOptions)
	if !ok {
		return []map[string]any{}
	}
	seen := map[string]struct{}{}
	normalized := make([]map[string]any, 0)
	for _, optAny := range rawList {
		option, ok := optAny.(map[string]any)
		if !ok {
			continue
		}
		optID := boundedText(option["id"], maxOptionTextLen)
		if optID == "" {
			continue
		}
		if _, dup := seen[optID]; dup {
			continue
		}
		optType, _ := option["type"].(string)
		category := boundedText(option["category"], 64)
		base := map[string]any{
			"id":   optID,
			"name": stringOr(boundedText(option["name"], maxOptionTextLen), optID),
		}
		if desc := boundedText(option["description"], maxOptionDescLen); desc != "" {
			base["description"] = desc
		}
		if category != "" {
			base["category"] = category
		}

		if optType == "boolean" {
			seen[optID] = struct{}{}
			item := cloneAnyMap(base)
			item["type"] = "boolean"
			item["current_value"] = pyTruthy(option["currentValue"])
			normalized = append(normalized, item)
		} else {
			choices := flattenSelectChoices(option["options"])
			if len(choices) == 0 {
				continue
			}
			seen[optID] = struct{}{}
			rawCur, curIsStr := option["currentValue"].(string)
			currentValue := ""
			if curIsStr {
				currentValue = truncateRunes(strings.TrimSpace(rawCur), maxOptionTextLen)
			}
			found := false
			for _, choice := range choices {
				if v, _ := choice["value"].(string); v == currentValue {
					found = true
					break
				}
			}
			if !found {
				currentValue, _ = choices[0]["value"].(string)
			}
			item := cloneAnyMap(base)
			item["type"] = "select"
			item["current_value"] = currentValue
			item["options"] = choices
			normalized = append(normalized, item)
		}
		if len(normalized) >= maxConfigOptions {
			break
		}
	}
	return normalized
}

// DeduplicateModesWithConfigOptions 当 configOptions 已提供 mode 分类或与 modes
// 选项完全重合时，去重抑制独立模式选择器；返回 nil 表示不显示独立选择器。
func DeduplicateModesWithConfigOptions(modes map[string]any, configOptions []map[string]any) map[string]any {
	if modes == nil {
		return nil
	}
	available := toMapSlice(modes["available_modes"])
	if len(available) <= 1 {
		return nil
	}
	modeIDs := map[string]struct{}{}
	for _, item := range available {
		if id, ok := item["id"]; ok && pyTruthy(id) {
			modeIDs[fmt.Sprint(id)] = struct{}{}
		}
	}
	for _, option := range configOptions {
		if t, _ := option["type"].(string); t != "select" {
			continue
		}
		optChoices := toMapSlice(option["options"])
		choiceIDs := map[string]struct{}{}
		for _, item := range optChoices {
			if value, ok := item["value"].(string); ok {
				choiceIDs[value] = struct{}{}
			}
		}
		if len(choiceIDs) == 0 {
			continue
		}
		if stringSetEqual(choiceIDs, modeIDs) {
			return nil
		}
		if category, _ := option["category"].(string); category == "mode" && stringSetSubset(modeIDs, choiceIDs) {
			return nil
		}
	}
	copied := make([]map[string]any, len(available))
	for i := range available {
		copied[i] = cloneAnyMap(available[i])
	}
	return map[string]any{
		"current_mode_id": modes["current_mode_id"],
		"available_modes": copied,
	}
}

func stringSetEqual(a, b map[string]struct{}) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

func stringSetSubset(a, b map[string]struct{}) bool {
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// 记录数据结构
// ---------------------------------------------------------------------------

// PendingPermissionRecord 是一条待人工审批的 ACP 权限请求。
type PendingPermissionRecord struct {
	RequestID       string
	ScopeKey        string
	ChatID          string
	SessionID       string
	ToolCallID      string
	ToolKind        string
	Title           string
	Detail          string
	ChangedPaths    []string
	PathsUnknown    bool
	WithinWorkspace *bool
	Options         []map[string]any
	CreatedAt       float64
}

// ToDict 生成对外可序列化的权限请求视图（含口径字段与等待时长）。
func (r *PendingPermissionRecord) ToDict(chatNameResolver func(string) string, now float64, redactSharedSession bool) map[string]any {
	if r == nil {
		return nil
	}
	chatName := ""
	if r.ChatID != "" || (r.ScopeKey != SharedScopeKey && r.ScopeKey != DirectScopeKey) {
		target := r.ChatID
		if target == "" {
			target = r.ScopeKey
		}
		chatName = resolveChatName(chatNameResolver, target)
	}
	sessionID := r.SessionID
	if redactSharedSession && r.ScopeKey == SharedScopeKey {
		sessionID = ""
	}
	options := make([]map[string]any, len(r.Options))
	for i := range r.Options {
		options[i] = cloneAnyMap(r.Options[i])
	}
	var within any
	if r.WithinWorkspace != nil {
		within = *r.WithinWorkspace
	}
	return map[string]any{
		"request_id":       r.RequestID,
		"scope_key":        r.ScopeKey,
		"chat_id":          r.ChatID,
		"chat_name":        chatName,
		"session_id":       sessionID,
		"tool_call_id":     r.ToolCallID,
		"tool_kind":        r.ToolKind,
		"title":            r.Title,
		"detail":           r.Detail,
		"changed_paths":    cloneStringSlice(r.ChangedPaths),
		"paths_unknown":    r.PathsUnknown,
		"within_workspace": within,
		"options":          options,
		"created_at":       r.CreatedAt,
		"waiting_sec":      round1(math.Max(0, now-r.CreatedAt)),
	}
}

func resolveChatName(fn func(string) string, id string) string {
	if fn == nil {
		return ""
	}
	return fn(id)
}

// AgentTaskRecord 是一条 ACP 任务台账记录。
type AgentTaskRecord struct {
	TaskID            string
	ScopeKey          string
	ChatID            string
	Summary           string
	Status            TaskStatus
	CreatedAt         float64
	StartedAt         *float64
	FinishedAt        *float64
	ExternalSessionID *string
	ActiveTool        *string
	LastTool          *string
	ToolCallsCount    int
	SeenToolCallIDs   map[string]struct{}
	Error             string
}

func cloneStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneFloatPtr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func newAgentTaskRecord(taskID, scopeKey, chatID, summary string, status TaskStatus, now float64) *AgentTaskRecord {
	return &AgentTaskRecord{
		TaskID: taskID, ScopeKey: scopeKey, ChatID: chatID, Summary: summary,
		Status: status, CreatedAt: now, SeenToolCallIDs: map[string]struct{}{},
	}
}

// ToDict 生成对外可序列化的任务视图；queuePosition 非 nil 时附带排队位置。
func (r *AgentTaskRecord) ToDict(chatNameResolver func(string) string, now float64, queuePosition *int, redactSharedSession bool) map[string]any {
	if r == nil {
		return nil
	}
	var elapsed any
	if r.StartedAt != nil {
		end := now
		if r.FinishedAt != nil {
			end = *r.FinishedAt
		}
		elapsed = round1(math.Max(0, end-*r.StartedAt))
	}
	var externalSID any
	if r.ExternalSessionID != nil && !(redactSharedSession && r.ScopeKey == SharedScopeKey) {
		externalSID = *r.ExternalSessionID
	}
	chatName := ""
	if r.ChatID != "" || (r.ScopeKey != SharedScopeKey && r.ScopeKey != DirectScopeKey) {
		target := r.ChatID
		if target == "" {
			target = r.ScopeKey
		}
		chatName = resolveChatName(chatNameResolver, target)
	}
	var started, finished, activeTool, lastTool any
	if r.StartedAt != nil {
		started = *r.StartedAt
	}
	if r.FinishedAt != nil {
		finished = *r.FinishedAt
	}
	if r.ActiveTool != nil {
		activeTool = *r.ActiveTool
	}
	if r.LastTool != nil {
		lastTool = *r.LastTool
	}
	payload := map[string]any{
		"task_id":             r.TaskID,
		"scope_key":           r.ScopeKey,
		"chat_id":             r.ChatID,
		"chat_name":           chatName,
		"summary":             r.Summary,
		"status":              string(r.Status),
		"created_at":          r.CreatedAt,
		"started_at":          started,
		"finished_at":         finished,
		"elapsed_sec":         elapsed,
		"external_session_id": externalSID,
		"active_tool":         activeTool,
		"last_tool":           lastTool,
		"tool_calls_count":    r.ToolCallsCount,
		"error":               r.Error,
	}
	if queuePosition != nil {
		payload["queue_position"] = *queuePosition
	}
	return payload
}

// ScopeRuntimeState 是按 scope_key 聚合的运行时状态。
type ScopeRuntimeState struct {
	ScopeKey          string
	ChatID            string
	ExternalSessionID *string
	State             ScopeActivityState
	ActiveTaskIDs     []string
	StartedAt         *float64
	LastActivityAt    float64
	ActiveTool        *string
	ActiveTools       map[string]string
	activeToolOrder   []string
	LastTool          *string
	Plan              []map[string]any
	PlansByID         map[string][]map[string]any
	planOrder         []string
	LastThought       string
	ThoughtTail       string
	Usage             map[string]int
	Modes             map[string]any
	ConfigOptions     []map[string]any
	StopReason        *string
	LastError         string
}

func newScopeRuntimeState(scopeKey, chatID string, now float64) *ScopeRuntimeState {
	if chatID == "" && scopeKey != SharedScopeKey && scopeKey != DirectScopeKey {
		chatID = scopeKey
	}
	return &ScopeRuntimeState{
		ScopeKey:       scopeKey,
		ChatID:         chatID,
		State:          ScopeStateIdle,
		ActiveTaskIDs:  []string{},
		LastActivityAt: now,
		ActiveTools:    map[string]string{},
		PlansByID:      map[string][]map[string]any{},
		Plan:           []map[string]any{},
		ConfigOptions:  []map[string]any{},
	}
}

// ToDict 生成作用域状态的对外快照。
func (s *ScopeRuntimeState) ToDict(chatNameResolver func(string) string, now float64, queuedCount int) map[string]any {
	if s == nil {
		return nil
	}
	var elapsed any
	if s.StartedAt != nil && s.State != ScopeStateIdle {
		elapsed = round1(math.Max(0, now-*s.StartedAt))
	}
	chatName := ""
	if s.ChatID != "" {
		chatName = resolveChatName(chatNameResolver, s.ChatID)
	}
	var activeTool, lastTool, started, stopReason any
	if s.ActiveTool != nil {
		activeTool = *s.ActiveTool
	}
	if s.LastTool != nil {
		lastTool = *s.LastTool
	}
	if s.StartedAt != nil {
		started = *s.StartedAt
	}
	if s.StopReason != nil {
		stopReason = *s.StopReason
	}
	var usage any
	if s.Usage != nil {
		u := make(map[string]int, len(s.Usage))
		for k, v := range s.Usage {
			u[k] = v
		}
		usage = u
	}
	plan := make([]map[string]any, len(s.Plan))
	for i := range s.Plan {
		plan[i] = cloneAnyMap(s.Plan[i])
	}
	return map[string]any{
		"scope_key":           s.ScopeKey,
		"chat_id":             s.ChatID,
		"chat_name":           chatName,
		"external_session_id": ptrStringOrNil(s.ExternalSessionID),
		"state":               string(s.State),
		"active_task_ids":     cloneStringSlice(s.ActiveTaskIDs),
		"queued_count":        queuedCount,
		"started_at":          started,
		"elapsed_sec":         elapsed,
		"last_activity_at":    s.LastActivityAt,
		"active_tool":         activeTool,
		"last_tool":           lastTool,
		"plan":                plan,
		"last_thought":        s.LastThought,
		"usage":               usage,
		"modes":               DeduplicateModesWithConfigOptions(s.Modes, s.ConfigOptions),
		"config_options":      cloneMapSlice(s.ConfigOptions),
		"stop_reason":         stopReason,
		"last_error":          s.LastError,
	}
}

func ptrStringOrNil(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

// ---------------------------------------------------------------------------
// AgentTaskTracker
// ---------------------------------------------------------------------------

// AgentTaskTracker 集中维护按聊天流隔离的 ACP 任务状态、工具活动与原生 Plan 进度。
type AgentTaskTracker struct {
	mu                 sync.Mutex
	maxRecent          int
	tasks              map[string]*AgentTaskRecord
	taskOrder          []string
	recentIDs          []string
	scopes             map[string]*ScopeRuntimeState
	scopeOrder         []string
	pendingPermissions map[string]*PendingPermissionRecord
	permissionOrder    []string
	now                func() float64
}

// NewAgentTaskTracker 创建任务台账追踪器；maxRecent <= 0 使用默认 100。
func NewAgentTaskTracker(maxRecent int) *AgentTaskTracker {
	if maxRecent <= 0 {
		maxRecent = MaxRecentTasks
	}
	return &AgentTaskTracker{
		maxRecent:          maxRecent,
		tasks:              map[string]*AgentTaskRecord{},
		scopes:             map[string]*ScopeRuntimeState{},
		pendingPermissions: map[string]*PendingPermissionRecord{},
		now:                func() float64 { return float64(time.Now().UnixNano()) / 1e9 },
	}
}

func (t *AgentTaskTracker) ensureScopeLocked(scopeKey, chatID string) *ScopeRuntimeState {
	scope, ok := t.scopes[scopeKey]
	if !ok {
		scope = newScopeRuntimeState(scopeKey, chatID, t.now())
		t.scopes[scopeKey] = scope
		t.scopeOrder = append(t.scopeOrder, scopeKey)
	} else if chatID != "" && scope.ChatID == "" {
		scope.ChatID = chatID
	}
	return scope
}

func (t *AgentTaskTracker) addTaskLocked(rec *AgentTaskRecord) {
	if _, exists := t.tasks[rec.TaskID]; !exists {
		t.taskOrder = append(t.taskOrder, rec.TaskID)
	}
	t.tasks[rec.TaskID] = rec
}

func removeStringFromSlice(in []string, target string) []string {
	for i, s := range in {
		if s == target {
			return append(in[:i], in[i+1:]...)
		}
	}
	return in
}

// RegisterQueued 登记一条排队中的任务。
func (t *AgentTaskTracker) RegisterQueued(taskID, scopeKey, chatID, text string) *AgentTaskRecord {
	t.mu.Lock()
	defer t.mu.Unlock()
	rec := newAgentTaskRecord(taskID, scopeKey, chatID, SummarizeRequestText(text), TaskStatusQueued, t.now())
	t.addTaskLocked(rec)
	t.ensureScopeLocked(scopeKey, chatID)
	return rec
}

// RestoreState 从持久化的 state.json 恢复已知会话与排队任务摘要。
func (t *AgentTaskTracker) RestoreState(inbox []map[string]any, backendState map[string]any, scopeResolver func(string) string, usesPerChat *bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	sessions, hasSessions := backendState["sessions"].(map[string]any)
	if usesPerChat != nil && !*usesPerChat {
		if sid, ok := backendState["session_id"].(string); ok && sid != "" {
			scope := t.ensureScopeLocked(SharedScopeKey, "")
			scope.ExternalSessionID = &sid
		}
	} else if hasSessions {
		keys := make([]string, 0, len(sessions))
		for k := range sessions {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, scopeKey := range keys {
			entry, ok := sessions[scopeKey].(map[string]any)
			if !ok {
				continue
			}
			scope := t.ensureScopeLocked(scopeKey, "")
			if sid, ok := entry["session_id"].(string); ok && sid != "" {
				scope.ExternalSessionID = &sid
			}
			if updated, ok := floatValue(entry["updated_at"]); ok {
				scope.LastActivityAt = updated
			}
		}
	} else if sid, ok := backendState["session_id"].(string); ok && sid != "" {
		scope := t.ensureScopeLocked(SharedScopeKey, "")
		scope.ExternalSessionID = &sid
	}

	for _, record := range inbox {
		taskID, ok := record["id"].(string)
		if !ok || taskID == "" {
			continue
		}
		if _, exists := t.tasks[taskID]; exists {
			continue
		}
		chatID := stringValueOrEmpty(record["reply_to"])
		scopeKey := ResolveRecordScope(record, scopeResolver, usesPerChat)
		rec := newAgentTaskRecord(taskID, scopeKey, chatID, ExtractRecordSummary(record), TaskStatusQueued, t.now())
		t.addTaskLocked(rec)
		t.ensureScopeLocked(scopeKey, chatID)
	}
}

// BoundSessionID 返回某作用域已绑定的外部会话 ID（未绑定返回 nil）。
func (t *AgentTaskTracker) BoundSessionID(scopeKey string) *string {
	t.mu.Lock()
	defer t.mu.Unlock()
	scope := t.scopes[scopeKey]
	if scope == nil {
		return nil
	}
	return cloneStringPtr(scope.ExternalSessionID)
}

// BindSession 绑定某作用域的外部会话 ID。
func (t *AgentTaskTracker) BindSession(scopeKey string, externalSessionID *string, chatID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	scope := t.ensureScopeLocked(scopeKey, chatID)
	scope.ExternalSessionID = cloneStringPtr(externalSessionID)
	scope.LastActivityAt = t.now()
}

// MarkRunning 把一批任务标记为运行中并重置作用域活动态。
func (t *AgentTaskTracker) MarkRunning(scopeKey, chatID string, taskIDs []string, externalSessionID *string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	scope := t.ensureScopeLocked(scopeKey, chatID)
	scope.ExternalSessionID = cloneStringPtr(externalSessionID)
	scope.State = ScopeStateThinking
	scope.ActiveTaskIDs = cloneStringSlice(taskIDs)
	scope.StartedAt = &now
	scope.LastActivityAt = now
	scope.ActiveTool = nil
	scope.ActiveTools = map[string]string{}
	scope.activeToolOrder = nil
	scope.LastError = ""
	scope.LastThought = ""
	scope.ThoughtTail = ""
	scope.Usage = nil
	scope.Plan = []map[string]any{}
	scope.PlansByID = map[string][]map[string]any{}
	scope.planOrder = nil
	for _, taskID := range taskIDs {
		record := t.tasks[taskID]
		if record == nil {
			record = newAgentTaskRecord(taskID, scopeKey, chatID, "", TaskStatusRunning, now)
			t.addTaskLocked(record)
		}
		record.ScopeKey = scopeKey
		if chatID != "" && record.ChatID == "" {
			record.ChatID = chatID
		}
		record.Status = TaskStatusRunning
		record.StartedAt = &now
		record.ExternalSessionID = cloneStringPtr(externalSessionID)
		record.ActiveTool = nil
		record.Error = ""
	}
}

// NoteActivity 记录一次活动时间戳。
func (t *AgentTaskTracker) NoteActivity(scopeKey string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if scope := t.scopes[scopeKey]; scope != nil {
		scope.LastActivityAt = t.now()
	}
}

// NoteThought 记录外接 Agent 实时思考摘要预览
// （仅保留最新一行，上限 240 字符，跨分片保留换行边界）。
func (t *AgentTaskTracker) NoteThought(scopeKey, text string) {
	if text == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	scope := t.ensureScopeLocked(scopeKey, "")
	scope.LastActivityAt = t.now()
	raw := scope.ThoughtTail + text
	var lines []string
	for _, line := range splitLinesLikePython(raw) {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	if len(lines) > 0 {
		latest := lines[len(lines)-1]
		r := []rune(latest)
		if len(r) > 240 {
			latest = "…" + string(r[len(r)-239:])
		}
		scope.LastThought = latest
	}
	if strings.HasSuffix(raw, "\n") || strings.HasSuffix(raw, "\r") {
		scope.ThoughtTail = "\n"
		return
	}
	lastSep := strings.LastIndex(raw, "\n")
	if cr := strings.LastIndex(raw, "\r"); cr > lastSep {
		lastSep = cr
	}
	tailLine := raw
	if lastSep >= 0 {
		tailLine = raw[lastSep+1:]
	}
	strippedTail := strings.TrimRight(tailLine, " \t")
	if strippedTail != "" {
		tailRunes := []rune(tailLine)
		if len(tailRunes) <= 512 {
			scope.ThoughtTail = tailLine
		} else {
			strippedRunes := []rune(strippedTail)
			trailingWS := string(tailRunes[len(strippedRunes):])
			wsRunes := []rune(trailingWS)
			wsKeep := len(wsRunes)
			if wsKeep > 256 {
				wsKeep = 256
			}
			prefixKeep := 512 - wsKeep
			wsTail := ""
			if wsKeep > 0 {
				wsTail = string(wsRunes[len(wsRunes)-wsKeep:])
			}
			prefix := ""
			if prefixKeep > 0 && len(strippedRunes) > 0 {
				start := len(strippedRunes) - prefixKeep
				if start < 0 {
					start = 0
				}
				prefix = string(strippedRunes[start:])
			}
			scope.ThoughtTail = prefix + wsTail
		}
	} else {
		if lastSep >= 0 {
			scope.ThoughtTail = "\n"
		} else {
			scope.ThoughtTail = ""
		}
	}
}

// NoteUsage 记录外接 Agent 上报的 token 用量统计；非法载荷返回 nil。
func (t *AgentTaskTracker) NoteUsage(scopeKey string, rawUsage any) map[string]int {
	t.mu.Lock()
	defer t.mu.Unlock()
	normalized := NormalizeUsagePayload(rawUsage)
	if normalized == nil {
		return nil
	}
	scope := t.ensureScopeLocked(scopeKey, "")
	scope.Usage = normalized
	out := make(map[string]int, len(normalized))
	for k, v := range normalized {
		out[k] = v
	}
	return out
}

func (t *AgentTaskTracker) lastActiveToolLocked(scope *ScopeRuntimeState) *string {
	if scope == nil || len(scope.activeToolOrder) == 0 {
		return nil
	}
	title := scope.ActiveTools[scope.activeToolOrder[len(scope.activeToolOrder)-1]]
	return &title
}

func (t *AgentTaskTracker) removeActiveToolLocked(scope *ScopeRuntimeState, callID string) {
	if scope == nil || callID == "" {
		return
	}
	delete(scope.ActiveTools, callID)
	scope.activeToolOrder = removeStringFromSlice(scope.activeToolOrder, callID)
}

// NoteToolUpdate 记录一次工具调用状态更新（维护进行中工具集合与任务计数）。
func (t *AgentTaskTracker) NoteToolUpdate(scopeKey, title, status, callID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	scope := t.ensureScopeLocked(scopeKey, "")
	scope.LastActivityAt = now
	isActive := status == "pending" || status == "in_progress"

	var effectiveActiveTool *string
	if callID != "" {
		if isActive {
			t.removeActiveToolLocked(scope, callID)
			scope.ActiveTools[callID] = title
			scope.activeToolOrder = append(scope.activeToolOrder, callID)
		} else {
			t.removeActiveToolLocked(scope, callID)
		}
		effectiveActiveTool = t.lastActiveToolLocked(scope)
	} else if isActive {
		effectiveActiveTool = &title
	} else {
		effectiveActiveTool = t.lastActiveToolLocked(scope)
	}

	if effectiveActiveTool != nil {
		scope.State = ScopeStateTool
	} else if len(scope.ActiveTaskIDs) > 0 {
		scope.State = ScopeStateThinking
	} else {
		scope.State = ScopeStateIdle
	}
	scope.ActiveTool = effectiveActiveTool
	lastTitle := title
	scope.LastTool = &lastTitle

	for _, taskID := range scope.ActiveTaskIDs {
		record := t.tasks[taskID]
		if record == nil {
			continue
		}
		record.ActiveTool = cloneStringPtr(effectiveActiveTool)
		lt := title
		record.LastTool = &lt
		if callID != "" {
			if record.SeenToolCallIDs == nil {
				record.SeenToolCallIDs = map[string]struct{}{}
			}
			if _, seen := record.SeenToolCallIDs[callID]; !seen {
				record.SeenToolCallIDs[callID] = struct{}{}
				record.ToolCallsCount++
			}
		} else if status == "pending" {
			record.ToolCallsCount++
		}
	}
}

func (t *AgentTaskTracker) rebuildScopePlanLocked(scope *ScopeRuntimeState) []map[string]any {
	merged := make([]map[string]any, 0)
	for _, planID := range scope.planOrder {
		entries, ok := scope.PlansByID[planID]
		if !ok {
			continue
		}
		for _, entry := range entries {
			merged = append(merged, cloneAnyMap(entry))
		}
	}
	return merged
}

func planEntriesEqual(a, b []map[string]any) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if len(a[i]) != len(b[i]) {
			return false
		}
		for k, v := range a[i] {
			bv, ok := b[i][k]
			if !ok || fmt.Sprint(v) != fmt.Sprint(bv) {
				return false
			}
		}
	}
	return true
}

// UpdatePlan 更新指定会话的 ACP 原生计划步骤（按 planID 隔离）；
// 内容未变化时返回 nil 以避免刷屏或误续看门狗。
func (t *AgentTaskTracker) UpdatePlan(scopeKey string, rawEntries any, planID *string) []map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	normalized := NormalizePlanEntries(rawEntries)
	scope := t.ensureScopeLocked(scopeKey, "")
	effectiveID := "default"
	if planID != nil {
		if cleaned := strings.TrimSpace(*planID); cleaned != "" {
			effectiveID = cleaned
		}
	}
	existing, hasExisting := scope.PlansByID[effectiveID]
	// Python: None == normalized 仅当 normalized 也是 None；这里只有「已存在且相同」才早退。
	if hasExisting && planEntriesEqual(existing, normalized) {
		return nil
	}
	if len(normalized) > 0 {
		scope.PlansByID[effectiveID] = normalized
		if !containsString(scope.planOrder, effectiveID) {
			scope.planOrder = append(scope.planOrder, effectiveID)
		}
	} else {
		delete(scope.PlansByID, effectiveID)
		scope.planOrder = removeStringFromSlice(scope.planOrder, effectiveID)
	}
	merged := t.rebuildScopePlanLocked(scope)
	if planEntriesEqual(scope.Plan, merged) && (scope.Plan != nil) == (merged != nil) {
		return nil
	}
	scope.Plan = merged
	scope.LastActivityAt = t.now()
	return cloneMapSlice(merged)
}

func containsString(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}

// UpdatePlanMarkdown 从 markdown 计划文本更新计划。
func (t *AgentTaskTracker) UpdatePlanMarkdown(scopeKey, markdown string, planID *string) []map[string]any {
	return t.UpdatePlan(scopeKey, ParsePlanMarkdown(markdown), planID)
}

// ClearPlan 清除指定会话的计划（可按 planID 局部清除）。
func (t *AgentTaskTracker) ClearPlan(scopeKey string, planID *string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	scope := t.scopes[scopeKey]
	if scope == nil || (len(scope.Plan) == 0 && len(scope.PlansByID) == 0) {
		return false
	}
	if planID != nil && strings.TrimSpace(*planID) != "" {
		cleaned := strings.TrimSpace(*planID)
		if _, ok := scope.PlansByID[cleaned]; !ok {
			return false
		}
		delete(scope.PlansByID, cleaned)
		scope.planOrder = removeStringFromSlice(scope.planOrder, cleaned)
		scope.Plan = t.rebuildScopePlanLocked(scope)
	} else {
		scope.PlansByID = map[string][]map[string]any{}
		scope.planOrder = nil
		scope.Plan = []map[string]any{}
	}
	scope.LastActivityAt = t.now()
	return true
}

// MarkFinished 标记一批任务已结束并复位作用域活动态。
func (t *AgentTaskTracker) MarkFinished(scopeKey string, taskIDs []string, status TaskStatus, stopReason *string, errText string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	scope := t.ensureScopeLocked(scopeKey, "")
	scope.State = ScopeStateIdle
	scope.ActiveTaskIDs = []string{}
	scope.StartedAt = nil
	scope.LastActivityAt = now
	scope.ActiveTool = nil
	scope.ActiveTools = map[string]string{}
	scope.activeToolOrder = nil
	scope.LastThought = ""
	scope.ThoughtTail = ""
	if stopReason != nil {
		scope.StopReason = cloneStringPtr(stopReason)
	}
	scope.LastError = errText
	for _, taskID := range taskIDs {
		record := t.tasks[taskID]
		if record == nil {
			continue
		}
		record.Status = status
		record.FinishedAt = &now
		record.ActiveTool = nil
		record.Error = errText
		t.recordRecentLocked(taskID)
	}
}

// MarkQueuedCancelled 取消一条仍在排队的任务；不存在或非排队返回 false。
func (t *AgentTaskTracker) MarkQueuedCancelled(taskID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	record := t.tasks[taskID]
	if record == nil || record.Status != TaskStatusQueued {
		return false
	}
	now := t.now()
	record.Status = TaskStatusCancelled
	record.FinishedAt = &now
	record.Error = "已取消排队任务"
	t.recordRecentLocked(taskID)
	return true
}

// SetSessionModes 记录会话模式状态（返回归一化副本）。
func (t *AgentTaskTracker) SetSessionModes(scopeKey string, rawModes any) map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	normalized := NormalizeSessionModes(rawModes)
	scope := t.ensureScopeLocked(scopeKey, "")
	scope.Modes = normalized
	return cloneModesValue(normalized)
}

// UpdateCurrentMode 更新当前模式 ID；没有模式列表时创建单模式列表。
func (t *AgentTaskTracker) UpdateCurrentMode(scopeKey, modeID string) bool {
	cleaned := strings.TrimSpace(modeID)
	if cleaned == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	scope := t.ensureScopeLocked(scopeKey, "")
	if scope.Modes == nil {
		scope.Modes = map[string]any{
			"current_mode_id": cleaned,
			"available_modes": []map[string]any{{"id": cleaned, "name": cleaned}},
		}
		return true
	}
	scope.Modes["current_mode_id"] = cleaned
	return true
}

// SetSessionConfigOptions 记录并返回归一化的会话配置选项。
func (t *AgentTaskTracker) SetSessionConfigOptions(scopeKey string, rawOptions any) []map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	normalized := NormalizeConfigOptions(rawOptions)
	scope := t.ensureScopeLocked(scopeKey, "")
	scope.ConfigOptions = normalized
	return cloneMapSlice(normalized)
}

// GetSessionModes 返回指定作用域当前已记录的会话模式状态副本。
func (t *AgentTaskTracker) GetSessionModes(scopeKey string) map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	scope := t.scopes[scopeKey]
	if scope == nil || scope.Modes == nil {
		return nil
	}
	return cloneModesValue(scope.Modes)
}

// GetSessionConfigOptions 返回指定作用域当前已记录的会话配置选项列表副本。
func (t *AgentTaskTracker) GetSessionConfigOptions(scopeKey string) []map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	scope := t.scopes[scopeKey]
	if scope == nil {
		return []map[string]any{}
	}
	return cloneMapSlice(scope.ConfigOptions)
}

// ApplyScalarConfigOption 当 session/set_config_option 仅返回标量值时，
// 仅在选项仍存在时更新，不复活已移除项。
func (t *AgentTaskTracker) ApplyScalarConfigOption(scopeKey, configID string, value any) bool {
	cleanedID := strings.TrimSpace(configID)
	t.mu.Lock()
	defer t.mu.Unlock()
	scope := t.scopes[scopeKey]
	if cleanedID == "" || scope == nil {
		return false
	}
	for _, item := range scope.ConfigOptions {
		if id, _ := item["id"].(string); id != cleanedID {
			continue
		}
		if typ, _ := item["type"].(string); typ == "boolean" {
			item["current_value"] = pyTruthy(value)
			return true
		}
		if s, ok := value.(string); ok {
			item["current_value"] = truncateRunes(strings.TrimSpace(s), maxOptionTextLen)
			return true
		}
		return false
	}
	return false
}

// RestoreSessionControls 回滚会话控件状态（供 connect 落盘失败回滚使用）。
func (t *AgentTaskTracker) RestoreSessionControls(scopeKey string, modes map[string]any, configOptions []map[string]any) {
	t.mu.Lock()
	defer t.mu.Unlock()
	scope := t.scopes[scopeKey]
	if scope == nil {
		if modes == nil && len(configOptions) == 0 {
			return
		}
		scope = t.ensureScopeLocked(scopeKey, "")
	}
	scope.Modes = cloneModesValue(modes)
	scope.ConfigOptions = cloneMapSlice(configOptions)
	if scope.ConfigOptions == nil {
		scope.ConfigOptions = []map[string]any{}
	}
}

// ClearSessionControls 清除会话模式与配置选项。
func (t *AgentTaskTracker) ClearSessionControls(scopeKey string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if scope := t.scopes[scopeKey]; scope != nil {
		scope.Modes = nil
		scope.ConfigOptions = []map[string]any{}
	}
}

// PendingPermissionOptions 是 AddPendingPermission 的参数集合。
type PendingPermissionOptions struct {
	RequestID       string
	ScopeKey        string
	ChatID          string
	SessionID       string
	ToolCallID      string
	ToolKind        string
	Title           string
	Detail          string
	ChangedPaths    []string
	PathsUnknown    bool
	WithinWorkspace *bool
	Options         []map[string]any
}

// AddPendingPermission 登记一条待审批权限请求并归一化可选项。
func (t *AgentTaskTracker) AddPendingPermission(opts PendingPermissionOptions) *PendingPermissionRecord {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ensureScopeLocked(opts.ScopeKey, opts.ChatID)
	normalized := make([]map[string]any, 0, len(opts.Options))
	for _, opt := range opts.Options {
		if opt == nil {
			continue
		}
		optID, _ := opt["optionId"].(string)
		kind := strings.TrimSpace(pyStringOrEmpty(opt["kind"]))
		nameRaw := opt["name"]
		name := ""
		if pyTruthy(nameRaw) {
			name = strings.TrimSpace(fmt.Sprint(nameRaw))
		}
		if name == "" {
			if kind != "" {
				name = kind
			} else {
				name = optID
			}
		}
		if optID != "" && kind != "" {
			normalized = append(normalized, map[string]any{
				"option_id": optID, "kind": kind, "name": name,
			})
		}
	}
	paths := cloneStringSlice(opts.ChangedPaths)
	if len(paths) > 32 {
		paths = paths[:32]
	}
	rec := &PendingPermissionRecord{
		RequestID: opts.RequestID, ScopeKey: opts.ScopeKey, ChatID: opts.ChatID,
		SessionID: opts.SessionID, ToolCallID: opts.ToolCallID, ToolKind: opts.ToolKind,
		Title: opts.Title, Detail: opts.Detail, ChangedPaths: paths,
		PathsUnknown: opts.PathsUnknown, WithinWorkspace: cloneBoolPtr(opts.WithinWorkspace),
		Options: normalized, CreatedAt: t.now(),
	}
	if _, exists := t.pendingPermissions[opts.RequestID]; !exists {
		t.permissionOrder = append(t.permissionOrder, opts.RequestID)
	}
	t.pendingPermissions[opts.RequestID] = rec
	return rec
}

func pyStringOrEmpty(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func cloneBoolPtr(p *bool) *bool {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// RemovePendingPermission 移除并返回一条待审批权限记录（不存在返回 nil）。
func (t *AgentTaskTracker) RemovePendingPermission(requestID string) *PendingPermissionRecord {
	t.mu.Lock()
	defer t.mu.Unlock()
	rec, ok := t.pendingPermissions[requestID]
	if !ok {
		return nil
	}
	delete(t.pendingPermissions, requestID)
	t.permissionOrder = removeStringFromSlice(t.permissionOrder, requestID)
	return rec
}

// PendingPermissionTitle 返回指定待审批请求的标题（不存在返回空串）。
func (t *AgentTaskTracker) PendingPermissionTitle(requestID string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if rec := t.pendingPermissions[requestID]; rec != nil {
		return rec.Title
	}
	return ""
}

// ClearScopePermissions 清除某作用域的全部待审批权限，返回被移除的 request_id 列表。
func (t *AgentTaskTracker) ClearScopePermissions(scopeKey string) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.clearScopePermissionsLocked(scopeKey)
}

func (t *AgentTaskTracker) clearScopePermissionsLocked(scopeKey string) []string {
	removed := make([]string, 0)
	for _, reqID := range t.permissionOrder {
		if rec := t.pendingPermissions[reqID]; rec != nil && rec.ScopeKey == scopeKey {
			removed = append(removed, reqID)
		}
	}
	for _, reqID := range removed {
		delete(t.pendingPermissions, reqID)
		t.permissionOrder = removeStringFromSlice(t.permissionOrder, reqID)
	}
	return removed
}

// HasPendingPermissions 报告某作用域是否存在待审批权限。
func (t *AgentTaskTracker) HasPendingPermissions(scopeKey string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, rec := range t.pendingPermissions {
		if rec.ScopeKey == scopeKey {
			return true
		}
	}
	return false
}

// ClearScope 重置单个聊天流会话：清空外部会话绑定、待审批权限与计划状态。
func (t *AgentTaskTracker) ClearScope(scopeKey string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.scopes, scopeKey)
	t.scopeOrder = removeStringFromSlice(t.scopeOrder, scopeKey)
	t.clearScopePermissionsLocked(scopeKey)
}

// FindTask 按 task_id 查找任务记录（不存在返回 nil）。
func (t *AgentTaskTracker) FindTask(taskID string) *AgentTaskRecord {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.tasks[taskID]
}

// AggregateState 聚合所有作用域的活动状态（tool 优先于 thinking 优先于 idle）。
func (t *AgentTaskTracker) AggregateState() ScopeActivityState {
	t.mu.Lock()
	defer t.mu.Unlock()
	hasThinking := false
	for _, scope := range t.scopes {
		if scope.State == ScopeStateTool {
			return ScopeStateTool
		}
		if scope.State == ScopeStateThinking {
			hasThinking = true
		}
	}
	if hasThinking {
		return ScopeStateThinking
	}
	return ScopeStateIdle
}

func (t *AgentTaskTracker) recordRecentLocked(taskID string) {
	t.recentIDs = removeStringFromSlice(t.recentIDs, taskID)
	t.recentIDs = append(t.recentIDs, taskID)
	for len(t.recentIDs) > t.maxRecent {
		evicted := t.recentIDs[0]
		t.recentIDs = t.recentIDs[1:]
		record := t.tasks[evicted]
		if record != nil && record.Status != TaskStatusQueued && record.Status != TaskStatusRunning {
			delete(t.tasks, evicted)
			t.taskOrder = removeStringFromSlice(t.taskOrder, evicted)
		}
	}
}

// SnapshotOptions 是 Snapshot 的参数集合。
type SnapshotOptions struct {
	Inbox            []map[string]any
	ScopeResolver    func(string) string
	ChatNameResolver func(string) string
	// ChatID 非 nil 表示按该聊天过滤（避免跨聊信息泄露）；nil 表示全局快照。
	ChatID      *string
	RecentLimit int
	UsesPerChat *bool
}

// Snapshot 生成状态快照；传入 ChatID 时仅暴露该聊天自己的任务与会话。
func (t *AgentTaskTracker) Snapshot(opts SnapshotOptions) map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	isScoped := opts.ChatID != nil
	chatID := ""
	if isScoped {
		chatID = *opts.ChatID
	}
	scopeResolver := opts.ScopeResolver
	if scopeResolver == nil {
		scopeResolver = func(s string) string { return s }
	}
	recentLimit := opts.RecentLimit
	if recentLimit <= 0 {
		recentLimit = 10
	}

	queuedPerScope := map[string]int{}
	queuedTasks := make([]map[string]any, 0)
	ownQueuePos := 0
	for idx, record := range opts.Inbox {
		position := idx + 1
		taskID := stringValueOrEmpty(record["id"])
		origin := stringValueOrEmpty(record["reply_to"])
		scopeKey := ResolveRecordScope(record, scopeResolver, opts.UsesPerChat)
		queuedPerScope[scopeKey]++
		if isScoped && origin != chatID {
			continue
		}
		ownQueuePos++
		tracked := t.tasks[taskID]
		if tracked == nil {
			tracked = newAgentTaskRecord(taskID, scopeKey, origin, ExtractRecordSummary(record), TaskStatusQueued, now)
		}
		qpos := position
		if isScoped {
			qpos = ownQueuePos
		}
		taskDict := tracked.ToDict(opts.ChatNameResolver, now, &qpos, isScoped)
		if taskDict["scope_key"] != scopeKey {
			taskDict["scope_key"] = scopeKey
			if scopeKey == SharedScopeKey && isScoped {
				taskDict["external_session_id"] = nil
			}
		}
		queuedTasks = append(queuedTasks, taskDict)
	}

	activeTasks := make([]map[string]any, 0)
	for _, taskID := range t.taskOrder {
		task := t.tasks[taskID]
		if task == nil || task.Status != TaskStatusRunning {
			continue
		}
		if isScoped && task.ChatID != chatID {
			continue
		}
		activeTasks = append(activeTasks, task.ToDict(opts.ChatNameResolver, now, nil, isScoped))
	}
	sort.SliceStable(activeTasks, func(i, j int) bool {
		a := taskStartedAt(activeTasks[i])
		b := taskStartedAt(activeTasks[j])
		return a < b
	})

	recentTasks := make([]map[string]any, 0)
	for i := len(t.recentIDs) - 1; i >= 0; i-- {
		task := t.tasks[t.recentIDs[i]]
		if task == nil || task.Status == TaskStatusQueued || task.Status == TaskStatusRunning {
			continue
		}
		if isScoped && task.ChatID != chatID {
			continue
		}
		recentTasks = append(recentTasks, task.ToDict(opts.ChatNameResolver, now, nil, isScoped))
		if len(recentTasks) >= recentLimit {
			break
		}
	}

	sessions := make([]map[string]any, 0)
	for _, scopeKey := range t.scopeOrder {
		scope := t.scopes[scopeKey]
		if scope == nil {
			continue
		}
		if isScoped {
			// 共享会话承载多个聊天的计划/思考/任务，普通聊天不得读取其详情。
			if scopeKey == SharedScopeKey {
				continue
			}
			targetScope := scopeResolver(chatID)
			if scopeKey != targetScope && scope.ChatID != chatID {
				continue
			}
		}
		sessions = append(sessions, scope.ToDict(opts.ChatNameResolver, now, queuedPerScope[scopeKey]))
	}
	sort.SliceStable(sessions, func(i, j int) bool {
		ai, aj := sessions[i], sessions[j]
		aActive := ai["state"] != string(ScopeStateIdle)
		bActive := aj["state"] != string(ScopeStateIdle)
		if aActive != bActive {
			return aActive
		}
		aQueued, _ := ai["queued_count"].(int)
		bQueued, _ := aj["queued_count"].(int)
		if (aQueued > 0) != (bQueued > 0) {
			return aQueued > 0
		}
		aAct, _ := ai["last_activity_at"].(float64)
		bAct, _ := aj["last_activity_at"].(float64)
		return aAct > bAct
	})

	pending := make([]*PendingPermissionRecord, 0, len(t.pendingPermissions))
	for _, reqID := range t.permissionOrder {
		if rec := t.pendingPermissions[reqID]; rec != nil {
			pending = append(pending, rec)
		}
	}
	sort.SliceStable(pending, func(i, j int) bool { return pending[i].CreatedAt < pending[j].CreatedAt })
	pendingPermissions := make([]map[string]any, 0)
	for _, perm := range pending {
		if isScoped && perm.ChatID != chatID {
			continue
		}
		pendingPermissions = append(pendingPermissions, perm.ToDict(opts.ChatNameResolver, now, isScoped))
	}

	totalQueued := len(queuedTasks)
	if !isScoped {
		totalQueued = len(opts.Inbox)
	}
	return map[string]any{
		"active_tasks":        activeTasks,
		"queued_tasks":        queuedTasks,
		"recent_tasks":        recentTasks,
		"sessions":            sessions,
		"pending_permissions": pendingPermissions,
		"total_queued_count":  totalQueued,
	}
}

func taskStartedAt(m map[string]any) float64 {
	if v, ok := m["started_at"].(float64); ok {
		return v
	}
	return 0
}
