// Package platformio 的路由键、驱动描述与路由表单元测试。
//
// 对应 Python 版 src/platform_io/types.py / routing.py 的行为验证。
package platformio

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestNewRouteKeyNormalization 验证 RouteKey 构造时的规范化规则：
// platform 去空白并转小写，account/scope 去空白，空值等价于 Python 的 None。
func TestNewRouteKeyNormalization(t *testing.T) {
	accountID := "  account-1  "
	scope := "  scope-1 "
	key, err := NewRouteKey("  QQ  ", &accountID, &scope)
	require.NoError(t, err)
	require.Equal(t, RouteKey{Platform: "qq", AccountID: "account-1", Scope: "scope-1"}, key)
	require.True(t, key.HasAccount())
	require.True(t, key.HasScope())
	require.False(t, key.IsZero())

	// 平台规范化后为空必须报错（对应 Python 的 ValueError）。
	_, err = NewRouteKey("   ", nil, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "platform")

	// 空字符串等价于 None：规范化为空串。
	key, err = NormalizeRouteKey("qq", "   ", "")
	require.NoError(t, err)
	require.Equal(t, RouteKey{Platform: "qq"}, key)
	require.False(t, key.HasAccount())
	require.False(t, key.HasScope())

	// MustRouteKey 在平台为空时返回零值而不是 panic。
	require.True(t, MustRouteKey("", "a", "b").IsZero())
}

// TestRouteKeyResolutionOrder 验证从最具体到最宽泛的精确匹配顺序。
func TestRouteKeyResolutionOrder(t *testing.T) {
	// 同时带账号与作用域：四级回退。
	full := MustRouteKey("qq", "acc", "scope")
	require.Equal(t, []RouteKey{
		{Platform: "qq", AccountID: "acc", Scope: "scope"},
		{Platform: "qq", AccountID: "acc"},
		{Platform: "qq", Scope: "scope"},
		{Platform: "qq"},
	}, full.ResolutionOrder())

	// 仅账号：两级。
	accountOnly := MustRouteKey("qq", "acc", "")
	require.Equal(t, []RouteKey{
		{Platform: "qq", AccountID: "acc"},
		{Platform: "qq"},
	}, accountOnly.ResolutionOrder())

	// 仅作用域：两级。
	scopeOnly := MustRouteKey("qq", "", "scope")
	require.Equal(t, []RouteKey{
		{Platform: "qq", Scope: "scope"},
		{Platform: "qq"},
	}, scopeOnly.ResolutionOrder())

	// 仅平台：一级。
	platformOnly := MustRouteKey("qq", "", "")
	require.Equal(t, []RouteKey{{Platform: "qq"}}, platformOnly.ResolutionOrder())
}

// TestRouteKeyDedupeScope 验证去重作用域字符串格式 platform:account:scope，
// 缺失维度用 "*" 占位。
func TestRouteKeyDedupeScope(t *testing.T) {
	require.Equal(t, "qq:acc:scope", MustRouteKey("qq", "acc", "scope").DedupeScope())
	require.Equal(t, "qq:acc:*", MustRouteKey("qq", "acc", "").DedupeScope())
	require.Equal(t, "qq:*:scope", MustRouteKey("qq", "", "scope").DedupeScope())
	require.Equal(t, "qq:*:*", MustRouteKey("qq", "", "").DedupeScope())
	// 平台大小写在构造时已统一为小写。
	require.Equal(t, "wx:*:*", MustRouteKey("WX", "", "").DedupeScope())
}

// TestDriverDescriptorNormalize 验证驱动描述规范化与默认路由键。
func TestDriverDescriptorNormalize(t *testing.T) {
	desc, err := NewDriverDescriptor(" drv-1 ", DriverKindPlugin, " QQ ")
	require.NoError(t, err)
	require.Equal(t, "drv-1", desc.DriverID)
	require.Equal(t, DriverKindPlugin, desc.Kind)
	require.Equal(t, "qq", desc.Platform)
	require.NotNil(t, desc.Metadata)

	// 空 kind 默认为 legacy。
	desc2, err := NewDriverDescriptor("drv-2", "", "qq")
	require.NoError(t, err)
	require.Equal(t, DriverKindLegacy, desc2.Kind)

	// driver_id / platform 为空时报错。
	_, err = NewDriverDescriptor("", DriverKindLegacy, "qq")
	require.Error(t, err)
	_, err = NewDriverDescriptor("drv", DriverKindLegacy, "  ")
	require.Error(t, err)

	// Normalize 会补齐账号/作用域并生成默认路由键。
	raw := DriverDescriptor{
		DriverID:  "drv-3",
		Platform:  "QQ",
		AccountID: " acc ",
		Scope:     " scope ",
	}
	normalized, err := raw.Normalize()
	require.NoError(t, err)
	require.Equal(t, RouteKey{Platform: "qq", AccountID: "acc", Scope: "scope"}, normalized.RouteKey())
}

// TestRouteBindingAndDeliveryBatch 验证路由绑定校验与投递批量统计。
func TestRouteBindingAndDeliveryBatch(t *testing.T) {
	binding, err := NewRouteBinding(MustRouteKey("qq", "", ""), "drv-1", "", 3)
	require.NoError(t, err)
	require.Equal(t, DriverKindLegacy, binding.DriverKind)
	require.Equal(t, 3, binding.Priority)
	require.NotNil(t, binding.Metadata)

	_, err = NewRouteBinding(MustRouteKey("qq", "", ""), "  ", DriverKindLegacy, 0)
	require.Error(t, err)

	batch := DeliveryBatch{Receipts: []DeliveryReceipt{
		{Status: DeliverySent},
		{Status: DeliveryFailed},
		{Status: DeliveryDropped},
	}}
	require.Len(t, batch.SentReceipts(), 1)
	require.Len(t, batch.FailedReceipts(), 2)
	require.True(t, batch.HasSuccess())
	require.True(t, DeliveryReceipt{Status: DeliverySent}.IsSuccess())
	require.False(t, DeliveryReceipt{Status: DeliveryPending}.IsSuccess())
}

// TestRouteTableBindResolveFallback 验证路由表按“具体 → 宽泛”回退解析，
// 同一驱动只保留首次命中的绑定，并按优先级降序排列。
func TestRouteTableBindResolveFallback(t *testing.T) {
	table := NewRouteTable()

	keyFull := MustRouteKey("qq", "acc1", "scope1")
	keyAccount := RouteKey{Platform: "qq", AccountID: "acc1"}
	keyPlatform := RouteKey{Platform: "qq"}

	table.Bind(RouteBinding{RouteKey: keyFull, DriverID: "drv-a", DriverKind: DriverKindLegacy})
	table.Bind(RouteBinding{RouteKey: keyAccount, DriverID: "drv-b", DriverKind: DriverKindLegacy})
	table.Bind(RouteBinding{RouteKey: keyPlatform, DriverID: "drv-c", DriverKind: DriverKindLegacy})

	resolved := table.ResolveBindings(keyFull)
	require.Len(t, resolved, 3)
	require.Equal(t, "drv-a", resolved[0].DriverID) // 精确键优先
	require.Equal(t, "drv-b", resolved[1].DriverID) // 账号级
	require.Equal(t, "drv-c", resolved[2].DriverID) // 平台级

	// 同一键上的多条绑定按优先级降序排列。
	table.Bind(RouteBinding{RouteKey: keyAccount, DriverID: "drv-b2", DriverKind: DriverKindLegacy, Priority: 10})
	resolved = table.ResolveBindings(keyFull)
	require.Equal(t, []string{"drv-a", "drv-b2", "drv-b", "drv-c"},
		[]string{resolved[0].DriverID, resolved[1].DriverID, resolved[2].DriverID, resolved[3].DriverID})

	// 同一驱动挂在多个层级时只出现一次（首次命中）。
	table.Bind(RouteBinding{RouteKey: keyPlatform, DriverID: "drv-a", DriverKind: DriverKindLegacy})
	resolved = table.ResolveBindings(keyFull)
	seen := map[string]int{}
	for _, b := range resolved {
		seen[b.DriverID]++
	}
	require.Equal(t, 1, seen["drv-a"])
	require.True(t, table.HasBindingForDriver(keyFull, "drv-a"))
	require.False(t, table.HasBindingForDriver(keyFull, "drv-x"))
}

// TestRouteTableUnbind 验证按驱动解绑与整键解绑。
func TestRouteTableUnbind(t *testing.T) {
	table := NewRouteTable()
	key := MustRouteKey("qq", "acc1", "")
	table.Bind(RouteBinding{RouteKey: key, DriverID: "drv-a", Priority: 1})
	table.Bind(RouteBinding{RouteKey: key, DriverID: "drv-b", Priority: 5})

	// 解绑单个驱动。
	removed := table.Unbind(key, "drv-a")
	require.Len(t, removed, 1)
	require.Equal(t, "drv-a", removed[0].DriverID)
	require.Nil(t, table.Unbind(key, "drv-a"))

	// driverID 为空时移除该路由键下全部绑定，并按优先级降序返回。
	table.Bind(RouteBinding{RouteKey: key, DriverID: "drv-a", Priority: 1})
	removed = table.Unbind(key, "")
	require.Len(t, removed, 2)
	require.Equal(t, "drv-b", removed[0].DriverID) // 优先级 5 在前
	require.Empty(t, table.ListBindings(&key))

	// 不存在的路由键返回 nil。
	require.Nil(t, table.Unbind(MustRouteKey("wx", "", ""), ""))
}

// TestRouteTableRemoveBindingsByDriver 验证跨路由键移除某驱动的全部绑定。
func TestRouteTableRemoveBindingsByDriver(t *testing.T) {
	table := NewRouteTable()
	table.Bind(RouteBinding{RouteKey: MustRouteKey("qq", "acc1", ""), DriverID: "drv-a"})
	table.Bind(RouteBinding{RouteKey: MustRouteKey("qq", "", ""), DriverID: "drv-a"})
	table.Bind(RouteBinding{RouteKey: MustRouteKey("qq", "", ""), DriverID: "drv-b"})

	removed := table.RemoveBindingsByDriver("drv-a")
	require.Len(t, removed, 2)

	all := table.ListBindings(nil)
	require.Len(t, all, 1)
	require.Equal(t, "drv-b", all[0].DriverID)
	require.Empty(t, table.RemoveBindingsByDriver("drv-missing"))
}
