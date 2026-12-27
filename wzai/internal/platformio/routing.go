package platformio

import (
	"sort"
	"strings"
	"sync"
)

// RouteTable 维护单张路由绑定表。
//
// 对应 Python：routing.py 的 RouteTable。
//
// 该实现不负责裁决“唯一 owner”，只负责保存绑定，并按
// RouteKey.ResolutionOrder() 解析出候选绑定列表。
type RouteTable struct {
	mu sync.RWMutex
	// bindings 以路由键字符串为键，内层 map 以驱动 ID 为键。
	bindings map[string]map[string]RouteBinding
}

// NewRouteTable 初始化空路由绑定表。
func NewRouteTable() *RouteTable {
	return &RouteTable{bindings: make(map[string]map[string]RouteBinding)}
}

// Bind 注册或更新一条路由绑定。
//
// 对应 Python：RouteTable.bind。
func (t *RouteTable) Bind(binding RouteBinding) {
	t.mu.Lock()
	defer t.mu.Unlock()
	// 路由键的平台名统一转小写，避免 "QQ" 与 "qq" 绑定到不同桶导致路由匹配不到。
	key := normalizeRouteKey(binding.RouteKey)
	binding.RouteKey = key
	bucket, ok := t.bindings[key.String()]
	if !ok {
		bucket = make(map[string]RouteBinding)
		t.bindings[key.String()] = bucket
	}
	bucket[binding.DriverID] = binding
}

// normalizeRouteKey 规范化路由键：平台转小写、账号与作用域去空白。
func normalizeRouteKey(key RouteKey) RouteKey {
	key.Platform = lowerTrim(key.Platform)
	key.AccountID = strings.TrimSpace(key.AccountID)
	key.Scope = strings.TrimSpace(key.Scope)
	return key
}

// Unbind 移除指定路由键上的绑定。
//
// 对应 Python：RouteTable.unbind。driverID 为空时移除该路由键下全部绑定。
// 返回被移除的绑定列表（按优先级降序排列）。
func (t *RouteTable) Unbind(routeKey RouteKey, driverID string) []RouteBinding {
	t.mu.Lock()
	defer t.mu.Unlock()

	routeKey = normalizeRouteKey(routeKey)
	bucket := t.bindings[routeKey.String()]
	if len(bucket) == 0 {
		return nil
	}

	if driverID == "" {
		removed := make([]RouteBinding, 0, len(bucket))
		for _, binding := range bucket {
			removed = append(removed, binding)
		}
		delete(t.bindings, routeKey.String())
		return sortBindings(removed)
	}

	removedBinding, ok := bucket[driverID]
	if !ok {
		return nil
	}
	delete(bucket, driverID)
	if len(bucket) == 0 {
		delete(t.bindings, routeKey.String())
	}
	return []RouteBinding{removedBinding}
}

// RemoveBindingsByDriver 移除某个驱动在整张表上的全部绑定。
//
// 对应 Python：RouteTable.remove_bindings_by_driver。
func (t *RouteTable) RemoveBindingsByDriver(driverID string) []RouteBinding {
	t.mu.Lock()
	defer t.mu.Unlock()

	var removedBindings []RouteBinding
	var emptyRouteKeys []string
	for routeKey, bucket := range t.bindings {
		removedBinding, ok := bucket[driverID]
		if ok {
			removedBindings = append(removedBindings, removedBinding)
			delete(bucket, driverID)
		}
		if len(bucket) == 0 {
			emptyRouteKeys = append(emptyRouteKeys, routeKey)
		}
	}
	for _, routeKey := range emptyRouteKeys {
		delete(t.bindings, routeKey)
	}
	return sortBindings(removedBindings)
}

// ListBindings 列出当前路由表中的绑定。
//
// 对应 Python：RouteTable.list_bindings。routeKey 为 nil 时返回全部绑定。
func (t *RouteTable) ListBindings(routeKey *RouteKey) []RouteBinding {
	t.mu.RLock()
	defer t.mu.RUnlock()

	if routeKey == nil {
		var bindings []RouteBinding
		for _, bucket := range t.bindings {
			for _, binding := range bucket {
				bindings = append(bindings, binding)
			}
		}
		return sortBindings(bindings)
	}

	normalized := normalizeRouteKey(*routeKey)
	bucket := t.bindings[normalized.String()]
	bindings := make([]RouteBinding, 0, len(bucket))
	for _, binding := range bucket {
		bindings = append(bindings, binding)
	}
	return sortBindings(bindings)
}

// ResolveBindings 按从具体到宽泛的顺序解析路由候选绑定。
//
// 对应 Python：RouteTable.resolve_bindings。同一驱动只保留首次命中的绑定。
func (t *RouteTable) ResolveBindings(routeKey RouteKey) []RouteBinding {
	resolvedBindings := make([]RouteBinding, 0, 4)
	seenDriverIDs := make(map[string]struct{})
	for _, candidateKey := range normalizeRouteKey(routeKey).ResolutionOrder() {
		for _, binding := range t.ListBindings(&candidateKey) {
			if _, seen := seenDriverIDs[binding.DriverID]; seen {
				continue
			}
			seenDriverIDs[binding.DriverID] = struct{}{}
			resolvedBindings = append(resolvedBindings, binding)
		}
	}
	return resolvedBindings
}

// HasBindingForDriver 判断指定驱动是否在当前路由键解析结果中。
//
// 对应 Python：RouteTable.has_binding_for_driver。
func (t *RouteTable) HasBindingForDriver(routeKey RouteKey, driverID string) bool {
	for _, binding := range t.ResolveBindings(routeKey) {
		if binding.DriverID == driverID {
			return true
		}
	}
	return false
}

// sortBindings 按优先级降序排列绑定列表。
//
// 对应 Python：RouteTable._sort_bindings。优先级相同时按驱动 ID 稳定排序，
// 保证跨运行输出一致。
func sortBindings(bindings []RouteBinding) []RouteBinding {
	if bindings == nil {
		return nil
	}
	sort.SliceStable(bindings, func(i, j int) bool {
		if bindings[i].Priority != bindings[j].Priority {
			return bindings[i].Priority > bindings[j].Priority
		}
		return bindings[i].DriverID < bindings[j].DriverID
	})
	return bindings
}
