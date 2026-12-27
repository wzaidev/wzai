// registry.go 实现 provider 的注册与 per-agent 实例绑定。
//
// 对应 Hermes plugins/memory/__init__.py 的"按名激活、一次一个"语义 +
// MemoryProvider ABC docstring 的多路复用契约：每个 agent 的 MemoryManager
// 持有自己的 provider 实例；管理器拒绝接受已被其它 manager 绑定的实例，
// 而不是重新绑定（rebind）。
package provider

import (
	"fmt"
	"sort"
	"sync"
)

// Factory 按 name 构造一个全新的 Provider 实例。
//
// 对应 Python loader 的"hand every load a NEW instance"：Factory 必须每次
// 返回独立实例，注册表靠这一点保证多会话/多 profile 隔离。
type Factory func(name string) (Provider, error)

// Registry 是 provider 注册表：
//   - Register/Get/List 管理可用的 provider 类型（名字 -> 工厂）；
//   - SetActive 声明默认激活的 provider 名（memory.provider，一次一个）；
//   - Bind 把一个全新实例绑定到唯一的 agentKey（session/agent 标识），
//     重复绑定同一实例或复用已绑定实例都会得到明确错误。
type Registry struct {
	mu sync.Mutex
	// factories 是名字 -> 工厂表。
	factories map[string]Factory
	// active 是当前激活的 provider 名（空 = 未配置）。
	active string
	// bindings 记录 agentKey -> 已绑定实例，强制 one-instance-per-agent。
	bindings map[string]Provider
	// boundInstances 记录 Provider -> agentKey，拒绝一个实例被两个 agent 共用。
	boundInstances map[Provider]string
}

// NewRegistry 创建空注册表。
func NewRegistry() *Registry {
	return &Registry{
		factories:      make(map[string]Factory),
		bindings:       make(map[string]Provider),
		boundInstances: make(map[Provider]string),
	}
}

// Register 登记一个 provider 工厂；同名覆盖（后注册者胜，对应 model-provider
// 的 last-writer-wins 语义）。
func (r *Registry) Register(name string, fn Factory) {
	if name == "" || fn == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.factories[name] = fn
}

// Unregister 移除一个 provider 工厂；若它是激活项则一并取消激活。
func (r *Registry) Unregister(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.factories, name)
	if r.active == name {
		r.active = ""
	}
}

// Get 构造一个全新的 provider 实例（不绑定）。
func (r *Registry) Get(name string) (Provider, error) {
	r.mu.Lock()
	fn, ok := r.factories[name]
	r.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("memory provider %q 未注册", name)
	}
	p, err := fn(name)
	if err != nil {
		return nil, fmt.Errorf("构造 memory provider %q 失败: %w", name, err)
	}
	if p == nil {
		return nil, fmt.Errorf("memory provider %q 的工厂返回 nil", name)
	}
	return p, nil
}

// List 返回已注册的 provider 名（升序）。
func (r *Registry) List() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.factories))
	for name := range r.factories {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// SetActive 声明默认激活的 provider 名；名字必须已注册。
func (r *Registry) SetActive(name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.factories[name]; !ok {
		return fmt.Errorf("无法激活未注册的 memory provider %q", name)
	}
	r.active = name
	return nil
}

// Active 返回当前激活的 provider 名（空 = 未配置）。
func (r *Registry) Active() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.active
}

// AgentBinding 是一次绑定的结果。
type AgentBinding struct {
	Provider Provider
	// Created 为 true 表示本次通过工厂新建了实例；为 false 表示复用了
	// 该 agent 已有的绑定（幂等）。
	Created bool
}

// Bind 为 agentKey 绑定一个 provider 实例：
//   - 已绑定：直接复用（幂等），不重复 Initialize；
//   - 未绑定：用激活的 provider 构造新实例并记录绑定。
//
// 双重绑定防护（per-agent instance binding）体现在两层：
//  1. 同一 agentKey 只保留一个实例——重复调用返回已有实例；
//  2. 同一实例不允许被第二个 agentKey 复用——用 NewInstanceForAgent
//     显式注入实例时，若实例已属于别的 agent，返回明确错误。
func (r *Registry) Bind(agentKey string, name string) (*AgentBinding, error) {
	if agentKey == "" {
		return nil, fmt.Errorf("agentKey 不能为空")
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	if p, ok := r.bindings[agentKey]; ok {
		// 幂等：同一 agent 重复取绑定时复用既有实例。
		if name == "" || r.active == "" || name == r.active {
			return &AgentBinding{Provider: p, Created: false}, nil
		}
		return nil, fmt.Errorf("agent %s 已绑定 provider %q，无法改绑 %q", agentKey, p.Name(), name)
	}

	if name == "" {
		name = r.active
	}
	if name == "" {
		return nil, fmt.Errorf("未指定 provider 且注册表没有激活项")
	}
	fn, ok := r.factories[name]
	if !ok {
		return nil, fmt.Errorf("memory provider %q 未注册", name)
	}
	p, err := fn(name)
	if err != nil {
		return nil, fmt.Errorf("构造 memory provider %q 失败: %w", name, err)
	}
	if p == nil {
		return nil, fmt.Errorf("memory provider %q 的工厂返回 nil", name)
	}
	if owner, taken := r.boundInstances[p]; taken {
		return nil, fmt.Errorf("provider 实例已被 agent %s 绑定，拒绝重复绑定", owner)
	}
	r.bindings[agentKey] = p
	r.boundInstances[p] = agentKey
	return &AgentBinding{Provider: p, Created: true}, nil
}

// NewInstanceForAgent 把一个外部构造的实例绑定到 agentKey。
//
// 用于实例由调用方构造（例如内置 provider 需要注入 kernel/notes）的场景。
// 实例已被其它 agent 绑定时返回错误——绝不悄悄 rebind。
func (r *Registry) NewInstanceForAgent(agentKey string, p Provider) error {
	if agentKey == "" {
		return fmt.Errorf("agentKey 不能为空")
	}
	if p == nil {
		return fmt.Errorf("provider 实例不能为 nil")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if existing, ok := r.bindings[agentKey]; ok {
		if existing == p {
			return nil // 幂等
		}
		return fmt.Errorf("agent %s 已绑定 provider %q，无法改绑 %q", agentKey, existing.Name(), p.Name())
	}
	if owner, taken := r.boundInstances[p]; taken {
		return fmt.Errorf("provider 实例已被 agent %s 绑定，拒绝双重绑定", owner)
	}
	r.bindings[agentKey] = p
	r.boundInstances[p] = agentKey
	return nil
}

// Bound 返回 agentKey 当前绑定的实例（无则 nil, false）。
func (r *Registry) Bound(agentKey string) (Provider, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.bindings[agentKey]
	return p, ok
}

// Unbind 解除 agentKey 的绑定（实例随之丢弃；下次 Bind 构造新实例）。
func (r *Registry) Unbind(agentKey string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p, ok := r.bindings[agentKey]; ok {
		delete(r.boundInstances, p)
		delete(r.bindings, agentKey)
	}
}
