package agent

// 本文件对应 Python 版 src/agent/acp_helpers.py（MaiBot v1.5.0）：
// 独立 ACP Agent 的无状态辅助函数、会话状态结构、看门狗、批调度选择与共享异常类型。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// MaxPersistedToolOutputBytes 是落盘工具结果的最大 UTF-8 字节数（与 Python 版一致）。
const MaxPersistedToolOutputBytes = 16384

// ACPPromptActivityUpdates 是真正代表任务推进的 ACP sessionUpdate 事件集合：
// 只有它们会重置「无进展」看门狗；元数据与未知事件不重置。
var ACPPromptActivityUpdates = map[string]struct{}{
	"agent_message":            {},
	"agent_message_chunk":      {},
	"agent_thought":            {},
	"agent_thought_chunk":      {},
	"tool_call":                {},
	"tool_call_update":         {},
	"tool_call_content_chunk":  {},
	"terminal_output_chunk":    {},
	"terminal_update":          {},
	"plan":                     {},
	"plan_update":              {},
	"plan_removed":             {},
	"compaction_update":        {},
	"compaction_summary_chunk": {},
}

// ScopeSession 按 scope_key 聚合的单个 ACP 会话、在途回合与审批运行态。
type ScopeSession struct {
	// mu 保护会话可变字段（Go 侧可能被事件循环与 WebUI 并发访问）。
	mu                   sync.Mutex
	ScopeKey             string
	SessionID            string
	MCPServer            any
	Active               bool
	ActiveTaskIDs        map[string]struct{}
	PendingPermissionIDs map[string]struct{}
	TurnToken            string
	LastTurnToken        string
	TurnSeq              int
	PromptActiveToken    string
	Cancelling           bool
	ApprovalNotified     bool
	ActivityEvent        *ActivityEvent
	CancelTask           any
	LastCancelOutcome    any
	TrackedToolCalls     map[string]map[string]any
	TrackedToolOrder     []string
	ControlsVersion      int
	ReplayingSessionID   string
}

// Lock/Unlock 暴露给同包控制器在需要原子读改写会话状态时使用。
func (s *ScopeSession) Lock() {
	if s != nil {
		s.mu.Lock()
	}
}

// Unlock 释放 Lock。
func (s *ScopeSession) Unlock() {
	if s != nil {
		s.mu.Unlock()
	}
}

// ClearOpenBinding 清除当前打开的外部会话绑定及对应会话临时缓存
// （保留回合序号与取消回执）。
func (s *ScopeSession) ClearOpenBinding() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.SessionID = ""
	s.MCPServer = nil
	s.ReplayingSessionID = ""
	s.TrackedToolCalls = nil
	s.TrackedToolOrder = nil
	s.ControlsVersion = 0
}

// SetTrackedToolCall 按 LRU 顺序保存/更新一条工具调用记录，超过上限时淘汰最旧。
func (s *ScopeSession) SetTrackedToolCall(id string, merged map[string]any) {
	if s == nil || id == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setTrackedToolCallLocked(id, merged)
}

// setTrackedToolCallLocked 是已持有 s.mu 时的内部实现（pop 后再 append ⇒ 移动到末尾）。
func (s *ScopeSession) setTrackedToolCallLocked(id string, merged map[string]any) {
	if s.TrackedToolCalls == nil {
		s.TrackedToolCalls = map[string]map[string]any{}
	}
	if _, exists := s.TrackedToolCalls[id]; exists {
		// OrderedDict 语义：更新已有键时把它移动到末尾。
		out := s.TrackedToolOrder[:0]
		for _, k := range s.TrackedToolOrder {
			if k != id {
				out = append(out, k)
			}
		}
		s.TrackedToolOrder = out
	}
	s.TrackedToolOrder = append(s.TrackedToolOrder, id)
	s.TrackedToolCalls[id] = merged
	const maxTrackedToolCalls = 256
	for len(s.TrackedToolOrder) > maxTrackedToolCalls {
		oldest := s.TrackedToolOrder[0]
		s.TrackedToolOrder = s.TrackedToolOrder[1:]
		delete(s.TrackedToolCalls, oldest)
	}
}

// previewLargeValue 在序列化前先对超大文本和深层容器做轻量截断，
// 避免巨型工具输出耗尽序列化内存与 CPU。
func previewLargeValue(value any, charBudget, depth int) any {
	if depth >= 6 {
		return "[nested]"
	}
	switch v := value.(type) {
	case string:
		if utf8.RuneCountInString(v) <= charBudget {
			return v
		}
		r := []rune(v)
		return string(r[:charBudget]) + fmt.Sprintf("... [truncated %d chars]", len(r)-charBudget)
	case []any:
		const maxItems = 64
		childBudget := charBudget / max(1, minInt(len(v), 4))
		if childBudget < 512 {
			childBudget = 512
		}
		headLen := len(v)
		if headLen > maxItems {
			headLen = maxItems
		}
		head := make([]any, 0, headLen+1)
		for _, item := range v[:headLen] {
			head = append(head, previewLargeValue(item, childBudget, depth+1))
		}
		if len(v) > maxItems {
			head = append(head, fmt.Sprintf("... [truncated %d items]", len(v)-maxItems))
		}
		return head
	case map[string]any:
		const maxKeys = 64
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		childBudget := charBudget / max(1, minInt(len(keys), 4))
		if childBudget < 512 {
			childBudget = 512
		}
		out := make(map[string]any, minInt(len(keys), maxKeys)+1)
		for i, k := range keys {
			if i >= maxKeys {
				break
			}
			out[k] = previewLargeValue(v[k], childBudget, depth+1)
		}
		if len(keys) > maxKeys {
			out["__truncated_keys__"] = len(keys) - maxKeys
		}
		return out
	case []string:
		items := make([]any, len(v))
		for i := range v {
			items[i] = v[i]
		}
		return previewLargeValue(items, charBudget, depth)
	default:
		return value
	}
}

// truncateUTF8Bytes 按 UTF-8 字节预算截断文本，且不切坏多字节字符。
func truncateUTF8Bytes(text string, maxBytes int) string {
	if len(text) <= maxBytes {
		return text
	}
	if maxBytes <= 0 {
		return ""
	}
	// 从预算位置向前退到合法 UTF-8 边界。
	end := maxBytes
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end]
}

// BoundToolOutput 按 UTF-8 字节预算限制落盘的工具结果长度（含截断提示），
// 防止多字节字符或超大对象撑爆历史。对应 Python 版 _bound_tool_output。
func BoundToolOutput(rawValue any, maxBytes int) string {
	if maxBytes <= 0 {
		maxBytes = MaxPersistedToolOutputBytes
	}
	budget := maxBytes
	if budget < 64 {
		budget = 64
	}
	preview := previewLargeValue(rawValue, budget, 0)

	var encoded bytes.Buffer
	enc := json.NewEncoder(&encoded)
	enc.SetEscapeHTML(false) // 与 Python ensure_ascii=False 一致：不转义 < > &
	if err := enc.Encode(preview); err != nil {
		// 含不可序列化值（如 channel/func）时退化为字符串形式，绝不因序列化失败丢内容。
		encoded.Reset()
		enc = json.NewEncoder(&encoded)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(fmt.Sprint(preview))
	}
	serialized := strings.TrimSuffix(encoded.String(), "\n")
	if len(serialized) <= budget {
		return serialized
	}
	omittedBytes := len(serialized) - budget
	suffix := fmt.Sprintf("... [truncated %d bytes]", omittedBytes)
	suffixBytes := len(suffix)
	headBudget := budget - suffixBytes
	if headBudget < 0 {
		headBudget = 0
	}
	prefix := truncateUTF8Bytes(serialized, headBudget)
	return prefix + suffix
}

// ExtractBlockText 提取 ACP 消息/思考块中的纯文本片段。
func ExtractBlockText(content any) string {
	switch c := content.(type) {
	case map[string]any:
		if t, _ := c["type"].(string); t == "text" {
			if text, ok := c["text"].(string); ok {
				return text
			}
		}
	case []any:
		var b strings.Builder
		for _, block := range c {
			m, ok := block.(map[string]any)
			if !ok {
				continue
			}
			if t, _ := m["type"].(string); t == "text" {
				if text, ok := m["text"].(string); ok {
					b.WriteString(text)
				}
			}
		}
		return b.String()
	}
	return ""
}

// truncateRunes 按 Unicode 字符截断（不切坏多字节字符）。
func truncateRunes(s string, maxChars int) string {
	if maxChars <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxChars {
		return s
	}
	return string(r[:maxChars])
}

// FormatPermissionDetail 提取权限请求中的命令/路径等摘要描述供 WebUI 审批卡片展示。
func FormatPermissionDetail(toolCall map[string]any, params map[string]any) string {
	if desc, ok := params["description"].(string); ok && strings.TrimSpace(desc) != "" {
		return truncateRunes(strings.TrimSpace(desc), 500)
	}
	rawInput := toolCall["rawInput"]
	if m, ok := rawInput.(map[string]any); ok {
		for _, key := range []string{"command", "cmd", "script", "path", "filePath", "file_path", "url"} {
			if val, ok := m[key].(string); ok && strings.TrimSpace(val) != "" {
				return truncateRunes(strings.TrimSpace(val), 500)
			}
		}
		serialized := marshalJSONNoEscape(m)
		if serialized == "{}" {
			return ""
		}
		return truncateRunes(serialized, 500)
	}
	if s, ok := rawInput.(string); ok && strings.TrimSpace(s) != "" {
		return truncateRunes(strings.TrimSpace(s), 500)
	}
	return ""
}

func marshalJSONNoEscape(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "{}"
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

// SelectNextRunnableBatch 选择首个非忙碌会话的连续同 (scope_key, reply_to) 待办批次，
// 避免 WebUI 直连与 IM 传话混批。返回 (scopeKey, batch, ok)。
func SelectNextRunnableBatch(inbox []map[string]any, busyScopes map[string]struct{}, scopeResolver func(string) string, usesPerChat *bool) (string, []map[string]any, bool) {
	startIndex := -1
	selectedScope := ""
	selectedOrigin := ""
	for i, record := range inbox {
		origin := stringValueOrEmpty(record["reply_to"])
		scopeKey := ResolveRecordScope(record, scopeResolver, usesPerChat)
		if _, busy := busyScopes[scopeKey]; busy {
			continue
		}
		startIndex = i
		selectedScope = scopeKey
		selectedOrigin = origin
		break
	}
	if startIndex < 0 {
		return "", nil, false
	}
	var batch []map[string]any
	for _, record := range inbox[startIndex:] {
		recScope := ResolveRecordScope(record, scopeResolver, usesPerChat)
		if recScope != selectedScope || stringValueOrEmpty(record["reply_to"]) != selectedOrigin {
			break
		}
		batch = append(batch, record)
	}
	return selectedScope, batch, true
}

// AgentTurnError 是「已结束的单轮失败」，保留原始错误及可信传话来源用于回报。
type AgentTurnError struct {
	Message      string
	ScopeKey     string
	ReplyTargets map[string][]string
}

// NewAgentTurnError 构造 AgentTurnError 并提取批内 reply_to → [id] 映射。
func NewAgentTurnError(message string, batch []map[string]any, scopeKey string) *AgentTurnError {
	e := &AgentTurnError{Message: message, ScopeKey: scopeKey, ReplyTargets: map[string][]string{}}
	for _, record := range batch {
		replyTo := stringValueOrEmpty(record["reply_to"])
		if replyTo != "" {
			e.ReplyTargets[replyTo] = append(e.ReplyTargets[replyTo], stringValueOrEmpty(record["id"]))
		}
	}
	return e
}

// Error 实现 error 接口。
func (e *AgentTurnError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// AgentCapacityDeferredError 表示远端 ACP 会话名额因并发占用暂时满额；
// 任务保持在队内等待释放，不暂停全局队列。
type AgentCapacityDeferredError struct {
	Message string
}

// Error 实现 error 接口。
func (e *AgentCapacityDeferredError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message == "" {
		return "ACP 会话容量暂时不足"
	}
	return e.Message
}

// ActivityEvent 是一个可复用的事件信号（对应 asyncio.Event 的 set/wait 语义）。
//
// Notify 关闭当前等待通道并换上新通道（相当于 set + 后续等待者不重复触发）；
// Wait 返回当前通道，多个等待者可用 select 同时等待它。
type ActivityEvent struct {
	mu sync.Mutex
	ch chan struct{}
}

// NewActivityEvent 创建活动事件。
func NewActivityEvent() *ActivityEvent {
	return &ActivityEvent{ch: make(chan struct{})}
}

// Notify 触发一次活动通知。
func (e *ActivityEvent) Notify() {
	if e == nil {
		return
	}
	e.mu.Lock()
	if e.ch != nil {
		close(e.ch)
	}
	e.ch = make(chan struct{})
	e.mu.Unlock()
}

// Wait 返回当前等待通道（调用方用 select 等待其关闭）。
func (e *ActivityEvent) Wait() <-chan struct{} {
	if e == nil {
		return make(chan struct{})
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.ch == nil {
		e.ch = make(chan struct{})
	}
	return e.ch
}

// PromptTaskResult 是异步 prompt 任务的完成结果。
type PromptTaskResult struct {
	Value any
	Err   error
}

// PromptWatchdogOptions 是 AwaitPromptWithWatchdogs 的超时配置。
type PromptWatchdogOptions struct {
	// Ctx 可选：取消时返回 ctx.Err()（不影响任务本身）。
	Ctx context.Context
	// TurnTimeout 是单轮总执行超时；<=0 表示不限制。
	TurnTimeout time.Duration
	// IdleTimeout 是无进展超时；<=0 表示不限制。
	IdleTimeout time.Duration
	// IdlePaused 报告当前是否处于等待人工审批的暂停态；暂停期间不计无进展超时。
	IdlePaused func() bool
	// ApprovalTimeout 是暂停态下等待审批超时；<=0 表示不限制。
	ApprovalTimeout time.Duration
}

// AwaitPromptWithWatchdogs 等待单轮 session/prompt 完成，同时监测执行总超时、
// 无进展超时与人工审批等待超时。
//
// 对应的 Python 版是 async 函数；Go 版用「结果通道 + ActivityEvent」表达同一个状态机：
// 返回 (value, timeoutReason, error)，timeoutReason 取值 "" / "turn" / "idle" / "approval"。
// 超时时不取消 task，由调用方按协议发送 session/cancel 并收尾。
func AwaitPromptWithWatchdogs(task <-chan PromptTaskResult, activity *ActivityEvent, opts PromptWatchdogOptions) (any, string, error) {
	ctx := opts.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.TurnTimeout <= 0 && opts.IdleTimeout <= 0 && opts.ApprovalTimeout <= 0 {
		select {
		case res := <-task:
			return res.Value, "", res.Err
		case <-ctx.Done():
			return nil, "", ctx.Err()
		}
	}

	var remainingTurn, remainingIdle, remainingApproval *time.Duration
	if opts.TurnTimeout > 0 {
		v := opts.TurnTimeout
		remainingTurn = &v
	}
	if opts.IdleTimeout > 0 {
		v := opts.IdleTimeout
		remainingIdle = &v
	}
	if opts.ApprovalTimeout > 0 {
		v := opts.ApprovalTimeout
		remainingApproval = &v
	}
	paused := func() bool { return opts.IdlePaused != nil && opts.IdlePaused() }

	for {
		// 任务可能已完成（避免无超时的最后等待）。
		select {
		case res := <-task:
			return res.Value, "", res.Err
		default:
		}

		pausedBefore := paused()
		var stepTimeout time.Duration
		if pausedBefore {
			if remainingApproval != nil && *remainingApproval <= 0 {
				return nil, "approval", nil
			}
			if remainingIdle != nil {
				*remainingIdle = opts.IdleTimeout
			}
			if remainingApproval != nil {
				stepTimeout = minDuration(500*time.Millisecond, maxDuration(0, *remainingApproval))
			} else {
				stepTimeout = 500 * time.Millisecond
			}
		} else {
			if remainingTurn != nil && *remainingTurn <= 0 {
				return nil, "turn", nil
			}
			if remainingIdle != nil && *remainingIdle <= 0 {
				return nil, "idle", nil
			}
			waits := make([]time.Duration, 0, 2)
			if remainingTurn != nil {
				waits = append(waits, maxDuration(0, *remainingTurn))
			}
			if remainingIdle != nil {
				waits = append(waits, maxDuration(0, *remainingIdle))
			}
			if len(waits) > 0 {
				stepTimeout = waits[0]
				for _, w := range waits[1:] {
					if w < stepTimeout {
						stepTimeout = w
					}
				}
			} else {
				stepTimeout = 500 * time.Millisecond
			}
		}

		waitStarted := time.Now()
		var activityCh <-chan struct{}
		if activity != nil {
			activityCh = activity.Wait()
		}
		timer := time.NewTimer(stepTimeout)
		var taskRes *PromptTaskResult
		activityFired := false
		select {
		case res := <-task:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			taskRes = &res
		case <-activityCh:
			timer.Stop()
			activityFired = true
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return nil, "", ctx.Err()
		}
		if taskRes != nil {
			return taskRes.Value, "", taskRes.Err
		}

		elapsed := time.Since(waitStarted)
		if elapsed < 0 {
			elapsed = 0
		}
		pausedAfter := paused()
		if !pausedBefore {
			if remainingTurn != nil {
				*remainingTurn -= elapsed
			}
			if pausedAfter {
				if remainingIdle != nil {
					*remainingIdle = opts.IdleTimeout
				}
			} else if remainingIdle != nil {
				*remainingIdle -= elapsed
			}
		} else {
			if remainingApproval != nil {
				*remainingApproval -= elapsed
			}
			if remainingIdle != nil {
				*remainingIdle = opts.IdleTimeout
			}
		}

		if pausedBefore && remainingApproval != nil && *remainingApproval <= 0 {
			return nil, "approval", nil
		}
		if !pausedBefore && remainingTurn != nil && *remainingTurn <= 0 {
			return nil, "turn", nil
		}
		if activityFired && remainingIdle != nil {
			*remainingIdle = opts.IdleTimeout
			continue
		}
		if !pausedAfter {
			if remainingTurn != nil && *remainingTurn <= 0 {
				return nil, "turn", nil
			}
			if remainingIdle != nil && *remainingIdle <= 0 {
				return nil, "idle", nil
			}
		}
	}
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

func maxDuration(a, b time.Duration) time.Duration {
	if a > b {
		return a
	}
	return b
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}
