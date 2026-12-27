// Package serviceai is the mioku-service-ai port: a multi-provider,
// OpenAI-compatible AI service with role bindings, model listing, usage
// tracking, and a skill/tool registry.
package serviceai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// ErrToolLoopLimit 表示工具循环达到 MaxIter 上限仍未结束：模型还在请求
// 工具调用，尚未给出最终答复。Complete 会同时返回已经拿到的响应，调用方
// 据此判断结果是否完整。
var ErrToolLoopLimit = errors.New("ai: tool loop exceeded max iterations")

// ToolCall describes a model tool invocation.
type ToolCall struct {
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments"`
}

// ToolResult carries the output of a tool call back to the model.
type ToolResult struct {
	ToolCallID string `json:"tool_call_id"`
	Content    string `json:"content"`
	// Followup carries extra text/images into the conversation
	// (mioku TOOL_RESULT_FOLLOWUP_KEY equivalent).
	Followup string `json:"__wzaiFollowup,omitempty"`
}

// AITool is an invokable model tool.
type AITool struct {
	Name        string
	Description string
	Parameters  map[string]any // JSON schema object
	Handler     func(ctx context.Context, args map[string]any, ev any) (string, error)
}

// AISkill groups tools under one permission scope.
type AISkill struct {
	Name        string
	Description string
	Permission  string // master|owner|admin|member
	Tools       []AITool
}

// Instance is a configured AI provider/model binding.
type Instance struct {
	ID       string
	Provider string
	Model    string
	APIKey   string
	BaseURL  string
	Thinking string // off|low|medium|high

	mu       sync.Mutex
	prompts  map[string]string
	skillSet map[string]*AISkill
	owner    *Service // 归属的 Service，用于 Instance.Complete 委派调用
}

// Service is the AIService contract.
type Service struct {
	mu         sync.RWMutex
	instances  map[string]*Instance
	defaultID  string
	roles      map[string]string // role -> instanceID
	fallbacks  []string          // instance IDs for main-role fallback chain
	skills     map[string]*AISkill
	tools      map[string]*AITool // flattened index
	skillTools map[string]map[string]*AITool
	usage      *usageStore
	httpClient *http.Client
}

type usageEntry struct {
	BotID                          string
	Instance                       string
	PromptTokens, CompletionTokens int
	Cost                           float64
	Time                           time.Time
}

// maxUsageEntries 限制用量明细条数，避免长时间运行后内存无限增长。
const maxUsageEntries = 10000

type usageStore struct {
	mu      sync.Mutex
	entries []usageEntry
}

func New() *Service {
	s := &Service{}
	s.ensure()
	return s
}

// ensure 惰性初始化内部状态，使零值 Service 也能安全使用。
func (s *Service) ensure() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLocked()
}

func (s *Service) ensureLocked() {
	if s.instances == nil {
		s.instances = map[string]*Instance{}
	}
	if s.roles == nil {
		s.roles = map[string]string{}
	}
	if s.skills == nil {
		s.skills = map[string]*AISkill{}
	}
	if s.tools == nil {
		s.tools = map[string]*AITool{}
	}
	if s.skillTools == nil {
		s.skillTools = map[string]map[string]*AITool{}
	}
	if s.usage == nil {
		s.usage = &usageStore{}
	}
	if s.httpClient == nil {
		s.httpClient = &http.Client{Timeout: 120 * time.Second}
	}
}

// ---------- instance CRUD ----------

func (s *Service) CreateInstance(id, provider, model, apiKey, baseURL string) (*Instance, error) {
	if provider == "" && model == "" {
		return nil, fmt.Errorf("provider and model are required")
	}
	if id == "" {
		id = provider + ":" + model
	}
	if id == "" {
		return nil, fmt.Errorf("instance id must not be empty")
	}
	inst := &Instance{ID: id, Provider: provider, Model: model, APIKey: apiKey, BaseURL: strings.TrimSuffix(baseURL, "/")}
	inst.prompts = map[string]string{}
	inst.owner = s
	s.mu.Lock()
	s.ensureLocked()
	s.instances[id] = inst
	if s.defaultID == "" {
		s.defaultID = id
	}
	s.mu.Unlock()
	return inst, nil
}

func (s *Service) GetInstance(id string) (*Instance, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	i, ok := s.instances[id]
	return i, ok
}

func (s *Service) GetDefault() (*Instance, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	i, ok := s.instances[s.defaultID]
	return i, ok
}

func (s *Service) SetDefault(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.instances[id]; !ok {
		return fmt.Errorf("instance %q not found", id)
	}
	s.defaultID = id
	return nil
}

func (s *Service) ListInstances() []*Instance {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*Instance, 0, len(s.instances))
	for _, i := range s.instances {
		out = append(out, i)
	}
	return out
}

func (s *Service) RemoveInstance(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.instances[id]; !ok {
		return false
	}
	delete(s.instances, id)
	for role, iid := range s.roles {
		if iid == id {
			delete(s.roles, role)
		}
	}
	if s.defaultID == id {
		s.defaultID = ""
	}
	return true
}

// BindRole maps a role (main|working|vision) to an instance.
func (s *Service) BindRole(role, instanceID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.instances[instanceID]; !ok {
		return fmt.Errorf("instance %q not found", instanceID)
	}
	s.roles[role] = instanceID
	return nil
}

// GetInstanceByRole resolves the bound instance for a role, falling back to default.
func (s *Service) GetInstanceByRole(role string) (*Instance, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if id, ok := s.roles[role]; ok {
		if i, ok := s.instances[id]; ok {
			return i, true
		}
	}
	i, ok := s.instances[s.defaultID]
	return i, ok
}

// SetFallbackChain sets the fallback instance IDs.
//
// 首选实例失败（网络错误、非 200 等）时，Complete 会按这里的顺序尝试后续
// 实例；一旦某家成功就不再调用后面的实例。链里指向不存在实例的条目会被
// 跳过，首选实例自身也不会被重复尝试。
func (s *Service) SetFallbackChain(ids []string) {
	s.mu.Lock()
	s.fallbacks = append([]string{}, ids...)
	s.mu.Unlock()
}

func (s *Service) FallbackChain() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]string{}, s.fallbacks...)
}

// ---------- skill/tool registry ----------

func (s *Service) RegisterSkill(skill AISkill) error {
	if skill.Name == "" {
		return fmt.Errorf("skill name must not be empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLocked()
	// 重新注册同名技能时，先释放它之前占用的工具，避免留下孤儿工具。
	s.removeSkillToolsLocked(skill.Name)
	cp := skill
	cp.Tools = append([]AITool{}, skill.Tools...)
	s.skills[skill.Name] = &cp
	owned := map[string]*AITool{}
	for i := range cp.Tools {
		t := cp.Tools[i]
		if t.Name == "" {
			continue
		}
		tool := t
		s.tools[t.Name] = &tool
		owned[t.Name] = &tool
	}
	s.skillTools[skill.Name] = owned
	return nil
}

// removeSkillToolsLocked 仅删除由该技能注册的工具，避免误删同名但属于
// 其它技能的工具。
func (s *Service) removeSkillToolsLocked(skillName string) {
	owned, ok := s.skillTools[skillName]
	if !ok {
		return
	}
	for name, tool := range owned {
		if cur, ok := s.tools[name]; ok && cur == tool {
			delete(s.tools, name)
		}
	}
	delete(s.skillTools, skillName)
}

func (s *Service) RemoveSkill(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	sk, ok := s.skills[name]
	if !ok {
		return false
	}
	delete(s.skills, name)
	s.removeSkillToolsLocked(name)
	_ = sk
	return true
}

func (s *Service) GetSkill(name string) (*AISkill, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	sk, ok := s.skills[name]
	if !ok {
		return nil, false
	}
	return cloneSkill(sk), true
}

func (s *Service) GetAllSkills() []*AISkill {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*AISkill, 0, len(s.skills))
	for _, sk := range s.skills {
		out = append(out, cloneSkill(sk))
	}
	return out
}

func (s *Service) GetTool(name string) (*AITool, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	t, ok := s.tools[name]
	if !ok {
		return nil, false
	}
	return cloneTool(t), true
}

func (s *Service) GetAllTools() []*AITool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*AITool, 0, len(s.tools))
	for _, t := range s.tools {
		out = append(out, cloneTool(t))
	}
	return out
}

// cloneSkill / cloneTool 返回深拷贝，避免调用方直接改写服务内部状态。
func cloneSkill(sk *AISkill) *AISkill {
	if sk == nil {
		return nil
	}
	out := *sk
	out.Tools = make([]AITool, len(sk.Tools))
	for i, t := range sk.Tools {
		ct := cloneTool(&t)
		out.Tools[i] = *ct
	}
	return &out
}

func cloneTool(t *AITool) *AITool {
	if t == nil {
		return nil
	}
	out := *t
	if t.Parameters != nil {
		out.Parameters = make(map[string]any, len(t.Parameters))
		for k, v := range t.Parameters {
			out.Parameters[k] = v
		}
	}
	return &out
}

// ---------- usage stats ----------

func (s *Service) RecordUsage(botID, instanceID string, prompt, completion int, cost float64) {
	s.ensure()
	s.usage.mu.Lock()
	defer s.usage.mu.Unlock()
	s.usage.entries = append(s.usage.entries, usageEntry{BotID: botID, Instance: instanceID, PromptTokens: prompt, CompletionTokens: completion, Cost: cost, Time: time.Now()})
	// 环形裁剪：超过上限时丢弃最旧的记录，避免明细表无限增长。
	if len(s.usage.entries) > maxUsageEntries {
		drop := len(s.usage.entries) - maxUsageEntries
		s.usage.entries = append(s.usage.entries[:0], s.usage.entries[drop:]...)
	}
}

type UsageSummary struct {
	Range                 string         `json:"range"`
	TotalCalls            int            `json:"total_calls"`
	TotalPromptTokens     int            `json:"total_prompt_tokens"`
	TotalCompletionTokens int            `json:"total_completion_tokens"`
	TotalCost             float64        `json:"total_cost"`
	ByInstance            map[string]int `json:"by_instance"`
	ByBot                 map[string]int `json:"by_bot"`
}

func (s *Service) GetUsageSummary(rangeKey string, botID string) UsageSummary {
	s.ensure()
	s.usage.mu.Lock()
	defer s.usage.mu.Unlock()
	now := time.Now()
	if rangeKey == "" {
		rangeKey = "today"
	}
	var since time.Time
	switch rangeKey {
	case "7d":
		since = now.AddDate(0, 0, -7)
	case "30d":
		since = now.AddDate(0, 0, -30)
	default:
		since = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	}
	sum := UsageSummary{Range: rangeKey, ByInstance: map[string]int{}, ByBot: map[string]int{}}
	for _, e := range s.usage.entries {
		if e.Time.Before(since) {
			continue
		}
		if botID != "" && e.BotID != botID {
			continue
		}
		sum.TotalCalls++
		sum.TotalPromptTokens += e.PromptTokens
		sum.TotalCompletionTokens += e.CompletionTokens
		sum.TotalCost += e.Cost
		sum.ByInstance[e.Instance]++
		sum.ByBot[e.BotID]++
	}
	return sum
}

// ---------- completion (OpenAI-compatible) ----------

type ChatMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"` // string or []map[string]any for multimodal
}

// requestMessage 是发给 OpenAI 兼容端点的消息格式。工具调用需要把参数
// 以 JSON 字符串发送，因此单独定义内部结构，不污染对外的 ChatMessage。
type requestMessage struct {
	Role       string         `json:"role"`
	Content    any            `json:"content,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
	ToolCalls  []wireToolCall `json:"tool_calls,omitempty"`
}

type CompleteOptions struct {
	Messages    []ChatMessage
	Tools       []AITool
	MaxIter     int // tool-loop iterations (default 1)
	System      string
	OnTextDelta func(delta string)
}

type CompleteResponse struct {
	Text      string
	ToolCalls []ToolCall
	// ToolErrors 记录本轮工具调用中失败的工具及其原因。
	// 工具出错不会中断对话：失败信息会回喂给模型继续推理，但调用方必须
	// 能看到失败详情，不能被静默吞掉。
	ToolErrors []string
	Usage      struct {
		PromptTokens, CompletionTokens int
	}
}

// Complete performs one chat-completion round trip with optional tool loop.
//
// 首选实例失败（网络错误、非 200 等）时，会按回退链（SetFallbackChain）的
// 顺序尝试后续实例；一旦某个实例成功就不再调用后面的实例，避免白白消耗
// 额度。
//
// 工具循环最多执行 opts.MaxIter 轮（<=0 时按 1 轮处理）。若预算用尽时
// 模型仍在请求工具，Complete 会返回 ErrToolLoopLimit（同时给出已拿到的
// 响应）：此时响应里的 ToolCalls 已经被本服务执行过，调用方不得重复执行。
func (s *Service) Complete(ctx context.Context, inst *Instance, opts CompleteOptions) (*CompleteResponse, error) {
	if ctx == nil {
		return nil, fmt.Errorf("ai: context must not be nil")
	}
	if inst == nil {
		return nil, fmt.Errorf("ai: instance must not be nil")
	}

	candidates := s.providerCandidates(inst)
	var lastErr error
	for _, candidate := range candidates {
		resp, err := s.completeWith(ctx, candidate, opts)
		if err == nil {
			return resp, nil
		}
		if errors.Is(err, ErrToolLoopLimit) {
			// 工具循环被截断说明实例本身是通的，只是模型没给出最终答复：
			// 这不是供应商故障，换一家供应商只会白花额度（而且工具可能已经
			// 执行过一轮，再跑一次会重复产生副作用）。
			return resp, err
		}
		lastErr = err
	}
	if len(candidates) == 1 {
		return nil, lastErr
	}
	return nil, fmt.Errorf("ai: all %d providers failed: %w", len(candidates), lastErr)
}

// providerCandidates 返回本次调用要依次尝试的实例：首选实例 + 回退链里的
// 实例（按链的顺序）。未知实例、重复实例和首选实例自身都会被跳过。
func (s *Service) providerCandidates(primary *Instance) []*Instance {
	s.mu.RLock()
	chain := append([]string{}, s.fallbacks...)
	byID := make(map[string]*Instance, len(s.instances))
	for id, inst := range s.instances {
		byID[id] = inst
	}
	s.mu.RUnlock()

	out := []*Instance{primary}
	seen := make(map[string]bool, len(chain)+1)
	if primary != nil {
		seen[primary.ID] = true
	}
	for _, id := range chain {
		if seen[id] {
			continue
		}
		inst, ok := byID[id]
		if !ok {
			// 回退链里指向已删除实例的条目直接跳过。
			continue
		}
		seen[id] = true
		out = append(out, inst)
	}
	return out
}

// completeWith 只调用一个实例完成一次对话（不含回退逻辑）。
func (s *Service) completeWith(ctx context.Context, inst *Instance, opts CompleteOptions) (*CompleteResponse, error) {
	if opts.MaxIter <= 0 {
		opts.MaxIter = 1
	}
	messages := make([]requestMessage, 0, len(opts.Messages)+2)
	for _, m := range opts.Messages {
		messages = append(messages, requestMessage{Role: m.Role, Content: m.Content})
	}
	if opts.System != "" && (len(messages) == 0 || messages[0].Role != "system") {
		messages = append([]requestMessage{{Role: "system", Content: opts.System}}, messages...)
	}

	var resp *CompleteResponse
	var toolErrs []string
	for iter := 0; iter < opts.MaxIter; iter++ {
		raw, err := s.chatRequest(ctx, inst, messages, opts.Tools)
		if err != nil {
			return nil, err
		}
		if len(raw.ToolCalls) == 0 {
			resp = raw
			break
		}
		// execute tools and continue
		// 先回填助手消息（含 tool_calls），否则 OpenAI 兼容端会拒绝后续的
		// tool 消息。
		messages = append(messages, requestMessage{Role: "assistant", Content: raw.Text, ToolCalls: wireToolCalls(raw.ToolCalls)})
		for _, tc := range raw.ToolCalls {
			tool, ok := s.GetTool(tc.Name)
			var content string
			switch {
			case !ok:
				content = fmt.Sprintf("tool %q not found", tc.Name)
				toolErrs = append(toolErrs, content)
			case tool.Handler == nil:
				content = fmt.Sprintf("tool %q has no handler", tc.Name)
				toolErrs = append(toolErrs, content)
			default:
				res, err := tool.Handler(ctx, tc.Arguments, nil)
				if err != nil {
					content = "error: " + err.Error()
					toolErrs = append(toolErrs, fmt.Sprintf("tool %q: %v", tc.Name, err))
				} else {
					content = res
				}
			}
			messages = append(messages, requestMessage{Role: "tool", Content: content, ToolCallID: tc.ID})
		}
		resp = raw
	}
	if resp == nil {
		return nil, fmt.Errorf("ai: no response")
	}
	resp.ToolErrors = toolErrs
	if len(resp.ToolCalls) > 0 {
		// 预算用尽时模型仍在请求工具：结果并不完整，必须明确报错，
		// 否则调用方会把"被截断"误当成"模型已给出最终答复"。
		return resp, fmt.Errorf("%w: %d", ErrToolLoopLimit, opts.MaxIter)
	}
	return resp, nil
}

// wireToolCall 是发给 OpenAI 兼容端点的工具调用格式。
type wireToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// wireToolCalls 把内部工具调用转换成 OpenAI 兼容端点的格式（参数是
// JSON 字符串，不是对象）。
func wireToolCalls(calls []ToolCall) []wireToolCall {
	if len(calls) == 0 {
		return nil
	}
	out := make([]wireToolCall, 0, len(calls))
	for _, tc := range calls {
		var w wireToolCall
		w.ID = tc.ID
		w.Type = "function"
		w.Function.Name = tc.Name
		if tc.Arguments != nil {
			if raw, err := json.Marshal(tc.Arguments); err == nil {
				w.Function.Arguments = string(raw)
			} else {
				w.Function.Arguments = "{}"
			}
		} else {
			w.Function.Arguments = "{}"
		}
		out = append(out, w)
	}
	return out
}

func (s *Service) chatRequest(ctx context.Context, inst *Instance, messages []requestMessage, tools []AITool) (*CompleteResponse, error) {
	s.ensure()
	type oaiTool struct {
		Type     string `json:"type"`
		Function struct {
			Name        string         `json:"name"`
			Description string         `json:"description"`
			Parameters  map[string]any `json:"parameters"`
		} `json:"function"`
	}
	var toolDefs []oaiTool
	for _, t := range tools {
		var d oaiTool
		d.Type = "function"
		d.Function.Name = t.Name
		d.Function.Description = t.Description
		d.Function.Parameters = t.Parameters
		toolDefs = append(toolDefs, d)
	}

	body := map[string]any{
		"model":    inst.Model,
		"messages": messages,
	}
	if len(toolDefs) > 0 {
		body["tools"] = toolDefs
	}

	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}

	url := inst.BaseURL + "/chat/completions"
	if inst.BaseURL == "" {
		url = "https://api.openai.com/v1/chat/completions"
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if inst.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+inst.APIKey)
	}

	res, err := s.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("openai api %d: %s", res.StatusCode, truncate(string(data), 200))
	}

	var parsed struct {
		Choices []struct {
			Message struct {
				Role      string `json:"role"`
				Content   any    `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, err
	}
	if parsed.Error != nil {
		return nil, fmt.Errorf("openai error: %s", parsed.Error.Message)
	}
	if len(parsed.Choices) == 0 {
		return nil, fmt.Errorf("openai: no choices")
	}
	choice := parsed.Choices[0]
	resp := &CompleteResponse{}
	resp.Usage.PromptTokens = parsed.Usage.PromptTokens
	resp.Usage.CompletionTokens = parsed.Usage.CompletionTokens
	if txt, ok := choice.Message.Content.(string); ok {
		resp.Text = txt
	}
	for _, tc := range choice.Message.ToolCalls {
		var args map[string]any
		if raw := strings.TrimSpace(tc.Function.Arguments); raw != "" {
			if err := json.Unmarshal([]byte(raw), &args); err != nil {
				// 参数解析失败必须上报，否则模型拿到的参数是空的。
				return nil, fmt.Errorf("openai: invalid tool arguments for %q: %w", tc.Function.Name, err)
			}
		}
		resp.ToolCalls = append(resp.ToolCalls, ToolCall{ID: tc.ID, Name: tc.Function.Name, Arguments: args})
	}
	return resp, nil
}

// ---------- instance-level helpers ----------

// Complete 委派给归属的 Service 执行；未归属时返回明确错误。
func (i *Instance) Complete(ctx context.Context, opts CompleteOptions) (*CompleteResponse, error) {
	if i == nil {
		return nil, fmt.Errorf("ai: instance must not be nil")
	}
	i.mu.Lock()
	owner := i.owner
	i.mu.Unlock()
	if owner == nil {
		return nil, fmt.Errorf("instance not attached to a service; use service.Complete")
	}
	return owner.Complete(ctx, i, opts)
}

// truncate 按 UTF-8 字符边界截断，避免切出半个多字节字符。
func truncate(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n]) + "..."
}

// ListModels returns the model list from the provider (best-effort).
func (s *Service) ListModels(ctx context.Context, inst *Instance) ([]string, error) {
	if ctx == nil {
		return nil, fmt.Errorf("ai: context must not be nil")
	}
	if inst == nil {
		return nil, fmt.Errorf("ai: instance must not be nil")
	}
	s.ensure()
	url := inst.BaseURL + "/models"
	if inst.BaseURL == "" {
		url = "https://api.openai.com/v1/models"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if inst.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+inst.APIKey)
	}
	res, err := s.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("openai api %d: %s", res.StatusCode, truncate(string(data), 200))
	}
	var parsed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, fmt.Errorf("models: bad response: %w", err)
	}
	ids := make([]string, 0, len(parsed.Data))
	for _, m := range parsed.Data {
		ids = append(ids, m.ID)
	}
	return ids, nil
}

// Prompt registry per instance.
func (i *Instance) RegisterPrompt(name, text string) {
	i.mu.Lock()
	if i.prompts == nil {
		i.prompts = map[string]string{}
	}
	i.prompts[name] = text
	i.mu.Unlock()
}
func (i *Instance) GetPrompt(name string) (string, bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	p, ok := i.prompts[name]
	return p, ok
}
func (i *Instance) GetAllPrompts() map[string]string {
	i.mu.Lock()
	defer i.mu.Unlock()
	out := make(map[string]string, len(i.prompts))
	for k, v := range i.prompts {
		out[k] = v
	}
	return out
}
func (i *Instance) RemovePrompt(name string) {
	i.mu.Lock()
	delete(i.prompts, name)
	i.mu.Unlock()
}
