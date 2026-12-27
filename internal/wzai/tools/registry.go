package tools

// 本文件实现 deferred tools 的**线程安全注册表**与工具声明校验。
//
// 为什么需要：
//   - 工具目录是**运行时可变**的：插件/子系统可以在会话运行期间
//     登记或注销工具（tool_search 也要在运行时发现 deferred 工具）。
//     如果注册表没有锁，"注册"与"列目录"并发时会触发 map 读写竞争
//     （Go 的并发 map 读写是 fatal error，不是可恢复的错误）。
//   - 工具声明会直接进 prompt。**非法 schema 必须被拒绝**：
//     空名字、参数没有 type、parameters 不是 object——这些一旦
//     流到模型侧，提供方会报难以定位的 400，或者让模型拿到
//     无法调用的工具定义。
//
// 设计：注册失败**不落盘**（fail closed）——非法声明绝不进入目录。

import (
	"fmt"
	"sort"
	"strings"
	"sync"
)

// ValidateSpec 校验工具声明是否合法。
//
// 校验项：
//   - 名称必须非空；
//   - parameters 的 type 必须是 "object"（缺 type 也算非法）；
//   - 每个参数（property）必须有非空的 type。
//
// 返回的错误信息里带上工具名与出问题的字段，便于定位。
func ValidateSpec(spec Spec) error {
	name := strings.TrimSpace(spec.Name)
	if name == "" {
		return fmt.Errorf("工具声明缺少名称（name 不能为空）")
	}
	// 没有参数的工具是合法的（parameters 整体缺省）。
	if len(spec.Parameters) == 0 {
		return nil
	}
	rawType, hasType := spec.Parameters["type"]
	if !hasType {
		return fmt.Errorf("工具 %s 的参数 schema 缺少 type 字段", name)
	}
	schemaType, ok := rawType.(string)
	if !ok || strings.TrimSpace(schemaType) == "" {
		return fmt.Errorf("工具 %s 的参数 schema type 必须是非空字符串", name)
	}
	if schemaType != "object" {
		return fmt.Errorf("工具 %s 的参数 schema type 必须是 object，实际是 %q", name, schemaType)
	}
	rawProps, hasProps := spec.Parameters["properties"]
	if !hasProps || rawProps == nil {
		// object 但没有 properties：等价于无参数，合法。
		return nil
	}
	props, ok := rawProps.(map[string]any)
	if !ok {
		return fmt.Errorf("工具 %s 的参数 schema properties 必须是对象", name)
	}
	for propName, raw := range props {
		prop, ok := raw.(map[string]any)
		if !ok {
			return fmt.Errorf("工具 %s 的参数 %s 定义必须是对象", name, propName)
		}
		propType, _ := prop["type"].(string)
		if strings.TrimSpace(propType) == "" {
			return fmt.Errorf("工具 %s 的参数 %s 缺少 type", name, propName)
		}
	}
	return nil
}

// ToolRegistry 是 deferred tools 的线程安全注册表。
//
// 线程安全：Register / Unregister / Get / List / Search / Discover
// 全部持锁。并发注册与列目录是安全的（这是本类型的核心保证）。
//
// 目录语义：
//   - 按名称去重：同名注册是**替换**（不是追加），List 里同名工具
//     永远只有一条；
//   - List 按注册顺序返回（先注册的在前），保证输出稳定可测；
//   - Search 只搜 deferred 工具（tool_search 的语义）。
type ToolRegistry struct {
	mu    sync.RWMutex
	specs map[string]Spec
	// order 记录注册顺序（与 specs 的 key 一一对应）。
	order []string
	// discovered 记录已经被 tool_search 发现过的工具名。
	discovered map[string]bool
}

// NewToolRegistry 创建注册表。
func NewToolRegistry() *ToolRegistry {
	return &ToolRegistry{
		specs:      make(map[string]Spec),
		discovered: make(map[string]bool),
	}
}

var _ DeferredToolSearch = (*ToolRegistry)(nil)

// Register 注册工具声明。
//
// 非法声明会被**拒绝**：返回清晰的错误，且**不进入目录**
// （fail closed——绝不注册半成品 schema）。
// 同名注册是替换，目录里不会出现重复项。
func (r *ToolRegistry) Register(spec Spec) error {
	if err := ValidateSpec(spec); err != nil {
		return err
	}
	name := strings.TrimSpace(spec.Name)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.specs == nil {
		r.specs = make(map[string]Spec)
	}
	if _, exists := r.specs[name]; !exists {
		r.order = append(r.order, name)
	}
	r.specs[name] = spec
	return nil
}

// Sync 用一份最新目录快照原子替换注册表，并返回逐条声明错误。
//
// 与逐个 Register 不同，Sync 也会删除本次快照里已经消失的工具，适用于
// 插件热卸载、按会话停用和 MCP 清单刷新。非法声明不会进入新快照；如果它
// 与旧工具同名，旧声明同样会被移除，避免把上一版 schema 错当成当前契约。
// 单条声明失败不影响其他有效条目。保留下来的工具维持原顺序和发现状态，
// 新工具按快照顺序追加。
func (r *ToolRegistry) Sync(specs []Spec) []error {
	desired := make(map[string]Spec, len(specs))
	candidateOrder := make([]string, 0, len(specs))
	seen := make(map[string]struct{}, len(specs))
	var errs []error
	for _, spec := range specs {
		name := strings.TrimSpace(spec.Name)
		if _, ok := seen[name]; !ok {
			candidateOrder = append(candidateOrder, name)
			seen[name] = struct{}{}
		}
		if err := ValidateSpec(spec); err != nil {
			// 同名声明以最后一条为准：最后一条非法时也必须 fail closed，
			// 不能让前面或上一轮的同名单元继续留在目录里。
			delete(desired, name)
			errs = append(errs, err)
			continue
		}
		if _, duplicate := desired[name]; duplicate {
			// 同名不是“新 schema 覆盖旧 schema”，而是两个调用面抢同一个入口。
			// 保留快照中先到来源；后到来源必须显式报错，让调用面与检索面一致。
			errs = append(errs, fmt.Errorf(
				"工具 %s 出现重复 deferred 声明，拒绝后到来源 %q", name, spec.ProviderType))
			continue
		}
		desired[name] = spec
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	order := make([]string, 0, len(desired))
	inOrder := make(map[string]struct{}, len(desired))
	for _, name := range r.order {
		if _, ok := desired[name]; !ok {
			continue
		}
		order = append(order, name)
		inOrder[name] = struct{}{}
	}
	for _, name := range candidateOrder {
		if _, ok := desired[name]; !ok {
			continue
		}
		if _, ok := inOrder[name]; ok {
			continue
		}
		order = append(order, name)
		inOrder[name] = struct{}{}
	}
	for name := range r.discovered {
		if _, ok := desired[name]; !ok {
			delete(r.discovered, name)
		}
	}
	r.specs = desired
	r.order = order
	return errs
}

// Unregister 移除工具；工具不存在时静默返回。
func (r *ToolRegistry) Unregister(name string) {
	name = strings.TrimSpace(name)
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.specs[name]; !ok {
		return
	}
	delete(r.specs, name)
	for i, existing := range r.order {
		if existing == name {
			r.order = append(r.order[:i], r.order[i+1:]...)
			break
		}
	}
	delete(r.discovered, name)
}

// Get 按名称查找工具声明。
func (r *ToolRegistry) Get(name string) (Spec, bool) {
	name = strings.TrimSpace(name)
	r.mu.RLock()
	defer r.mu.RUnlock()
	spec, ok := r.specs[name]
	return spec, ok
}

// List 列出全部已注册的工具声明（按注册顺序，同名只有一条）。
func (r *ToolRegistry) List() []Spec {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Spec, 0, len(r.order))
	for _, name := range r.order {
		if spec, ok := r.specs[name]; ok {
			out = append(out, spec)
		}
	}
	return out
}

// Len 返回已注册的工具数量。
func (r *ToolRegistry) Len() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.specs)
}

// Search 按名称或关键词搜索 **deferred** 工具。
//
// 只搜 deferred 是 tool_search 的语义：可见工具本来就在 prompt 里，
// 不需要再"发现"一次。
// limit <= 0 表示不限制条数。
func (r *ToolRegistry) Search(query string, limit int) []Spec {
	query = strings.ToLower(strings.TrimSpace(query))
	r.mu.RLock()
	defer r.mu.RUnlock()

	deferred := make([]Spec, 0, len(r.order))
	for _, name := range r.order {
		spec, ok := r.specs[name]
		if !ok {
			continue
		}
		if GetBuiltinToolVisibility(spec) != VisibilityDeferred {
			continue
		}
		deferred = append(deferred, spec)
	}
	// 空查询保留目录浏览语义；非空查询用 BM25 相关度而不是注册顺序。
	return searchSpecsByBM25(deferred, query, limit)
}

// Discover 标记这些工具为"已发现"，并返回**本次新发现**的名称。
//
// 同一工具重复发现时不会重复出现在返回值里（调用方据此标注
// "本次新发现" / "此前已发现"）。
func (r *ToolRegistry) Discover(names []string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.discovered == nil {
		r.discovered = make(map[string]bool)
	}
	fresh := make([]string, 0, len(names))
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if r.discovered[name] {
			continue
		}
		r.discovered[name] = true
		fresh = append(fresh, name)
	}
	sort.Strings(fresh)
	return fresh
}
