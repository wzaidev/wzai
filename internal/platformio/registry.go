package platformio

import (
	"fmt"
	"sort"
	"strings"
	"sync"
)

// DriverRegistry 集中保存已注册的 Platform IO 驱动，并提供基础查询接口。
//
// 对应 Python：registry.py 的 DriverRegistry。
type DriverRegistry struct {
	mu      sync.RWMutex
	drivers map[string]Driver
}

// NewDriverRegistry 初始化一个空的驱动注册表。
func NewDriverRegistry() *DriverRegistry {
	return &DriverRegistry{drivers: make(map[string]Driver)}
}

// Register 注册一个驱动实例。
//
// 对应 Python：DriverRegistry.register。驱动 ID 已存在时报错。
func (r *DriverRegistry) Register(driver Driver) error {
	if driver == nil {
		return fmt.Errorf("驱动实例为空")
	}
	// 只读取一次描述符：部分驱动每次返回的描述可能不同，避免键与校验不一致。
	descriptor := driver.Descriptor()
	driverID := strings.TrimSpace(descriptor.DriverID)
	if driverID == "" {
		return fmt.Errorf("驱动描述缺少 driver_id")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.drivers[driverID]; exists {
		return fmt.Errorf("驱动 %s 已注册", driverID)
	}
	r.drivers[driverID] = driver
	return nil
}

// Unregister 按驱动 ID 注销一个驱动。
//
// 对应 Python：DriverRegistry.unregister。返回被移除的驱动（不存在时为 nil）。
func (r *DriverRegistry) Unregister(driverID string) Driver {
	driverID = strings.TrimSpace(driverID)
	r.mu.Lock()
	defer r.mu.Unlock()
	removed := r.drivers[driverID]
	delete(r.drivers, driverID)
	return removed
}

// Get 按驱动 ID 获取驱动实例。
//
// 对应 Python：DriverRegistry.get。
func (r *DriverRegistry) Get(driverID string) Driver {
	driverID = strings.TrimSpace(driverID)
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.drivers[driverID]
}

// List 列出已注册驱动，并支持可选过滤。
//
// 对应 Python：DriverRegistry.list。kind / platform 为空时表示不过滤。
// 结果按驱动 ID 排序，保证与 Python dict 顺序无关的确定性输出。
func (r *DriverRegistry) List(kind DriverKind, platform string) []Driver {
	r.mu.RLock()
	defer r.mu.RUnlock()

	platform = lowerTrim(platform)
	drivers := make([]Driver, 0, len(r.drivers))
	for _, driver := range r.drivers {
		descriptor := driver.Descriptor()
		if kind != "" && descriptor.Kind != kind {
			continue
		}
		if platform != "" && descriptor.Platform != platform {
			continue
		}
		drivers = append(drivers, driver)
	}
	sort.Slice(drivers, func(i, j int) bool {
		return drivers[i].Descriptor().DriverID < drivers[j].Descriptor().DriverID
	})
	return drivers
}

// Clear 清空全部已注册驱动。
func (r *DriverRegistry) Clear() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.drivers = make(map[string]Driver)
}

// Count 返回当前注册的驱动数量。
func (r *DriverRegistry) Count() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.drivers)
}

func lowerTrim(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}
