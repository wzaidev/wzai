package core

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// permEvent 构造一个群聊消息事件，用于权限判定。
func permEvent(userID string) *Event {
	return &Event{
		Kind:        KindMessage,
		Type:        "message.group",
		Adapter:     "test",
		BotID:       "bot1",
		MessageType: "group",
		GroupID:     "9000",
		UserID:      userID,
		Sender:      SenderInfo{UserID: userID, Nickname: "u" + userID},
		Message:     AsMessage("hi"),
	}
}

// TestPermissionRoleLadder 覆盖角色阶梯：master > owner > admin > member。
// 受限命令对成员拒绝、对管理员（及以上）放行。
func TestPermissionRoleLadder(t *testing.T) {
	// 1) 角色常量之间的比较（真实 API：Role.Allows）。
	cases := []struct {
		name string
		role Role
		need Role
		want bool
	}{
		{name: "master 满足 master", role: RoleMaster, need: RoleMaster, want: true},
		{name: "master 满足 owner", role: RoleMaster, need: RoleOwner, want: true},
		{name: "master 满足 admin", role: RoleMaster, need: RoleAdmin, want: true},
		{name: "master 满足 member", role: RoleMaster, need: RoleMember, want: true},
		{name: "owner 不满足 master", role: RoleOwner, need: RoleMaster, want: false},
		{name: "owner 满足 owner", role: RoleOwner, need: RoleOwner, want: true},
		{name: "owner 满足 admin", role: RoleOwner, need: RoleAdmin, want: true},
		{name: "owner 满足 member", role: RoleOwner, need: RoleMember, want: true},
		{name: "admin 不满足 master", role: RoleAdmin, need: RoleMaster, want: false},
		{name: "admin 不满足 owner", role: RoleAdmin, need: RoleOwner, want: false},
		{name: "admin 满足 admin", role: RoleAdmin, need: RoleAdmin, want: true},
		{name: "admin 满足 member", role: RoleAdmin, need: RoleMember, want: true},
		{name: "member 不满足 master", role: RoleMember, need: RoleMaster, want: false},
		{name: "member 不满足 owner", role: RoleMember, need: RoleOwner, want: false},
		{name: "member 不满足 admin", role: RoleMember, need: RoleAdmin, want: false},
		{name: "member 满足 member", role: RoleMember, need: RoleMember, want: true},
		{name: "member 满足空要求", role: RoleMember, need: "", want: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.role.Allows(tc.need), "角色比较结果不符")
		})
	}

	// 2) 等级数值严格递减。
	assert.Greater(t, RoleMaster.Level(), RoleOwner.Level(), "master 应高于 owner")
	assert.Greater(t, RoleOwner.Level(), RoleAdmin.Level(), "owner 应高于 admin")
	assert.Greater(t, RoleAdmin.Level(), RoleMember.Level(), "admin 应高于 member")

	// 3) 真实解析路径：Permission.RoleOf / Permission.Allows。
	perm := NewPermission()
	perm.SetOwners([]any{"master-1"})
	perm.SetAdmins([]any{"admin-1"})

	identityCases := []struct {
		name      string
		userID    string
		groupRole string
		wantRole  Role
	}{
		{name: "配置主人是 master", userID: "master-1", wantRole: RoleMaster},
		{name: "配置管理员是 admin", userID: "admin-1", wantRole: RoleAdmin},
		{name: "群主是 owner", userID: "user-1", groupRole: "owner", wantRole: RoleOwner},
		{name: "群管理员是 admin", userID: "user-2", groupRole: "admin", wantRole: RoleAdmin},
		{name: "普通成员是 member", userID: "user-3", wantRole: RoleMember},
	}

	for _, tc := range identityCases {
		t.Run(tc.name, func(t *testing.T) {
			e := permEvent(tc.userID)
			e.Sender.Role = tc.groupRole
			assert.Equal(t, tc.wantRole, perm.RoleOf(e), "角色解析不符")
		})
	}

	// 4) 命令闸门：受限 admin/owner 的命令，成员被拒、管理员及以上放行。
	cmdCases := []struct {
		name       string
		need       Role
		userID     string
		groupRole  string
		wantCalled bool
	}{
		{name: "成员执行 admin 命令被拒", need: RoleAdmin, userID: "user-3", wantCalled: false},
		{name: "管理员执行 admin 命令放行", need: RoleAdmin, userID: "admin-1", wantCalled: true},
		{name: "成员执行 owner 命令被拒", need: RoleOwner, userID: "user-3", wantCalled: false},
		{name: "群主执行 owner 命令放行", need: RoleOwner, userID: "user-1", groupRole: "owner", wantCalled: true},
		{name: "管理员执行 owner 命令被拒", need: RoleOwner, userID: "admin-1", wantCalled: false},
		{name: "主人执行 owner 命令放行", need: RoleOwner, userID: "master-1", wantCalled: true},
	}

	for _, tc := range cmdCases {
		t.Run(tc.name, func(t *testing.T) {
			m := NewCommandManager(perm, func() string { return "." }, nil)
			called := false
			m.Register("demo", &Command{
				Name:       "cmd",
				Permission: tc.need,
				Handler:    func(*CommandContext) { called = true },
			})
			e := permEvent(tc.userID)
			e.Sender.Role = tc.groupRole
			e.Message = AsMessage(".cmd")

			// 无论放行与否，命令行都应被消费（不暴露命令是否存在）。
			require.True(t, m.Dispatch(e), "被拒绝的命令也应消费事件")
			assert.Equal(t, tc.wantCalled, called, "权限闸门结果不符")
		})
	}
}

// TestPermissionOwnerListUpdatesTakeEffect 覆盖主人/管理员名单的增删：
// 更新必须立刻对下一次校验生效，移除后权限立即被收回。
func TestPermissionOwnerListUpdatesTakeEffect(t *testing.T) {
	t.Run("追加主人后立即生效", func(t *testing.T) {
		perm := NewPermission()
		e := permEvent("u1")
		require.False(t, perm.Allows(e, RoleOwner), "初始状态不应放行 owner 级命令")

		perm.SetOwners([]any{"u1"})
		assert.True(t, perm.IsMaster("u1"), "应被登记为主人")
		assert.Equal(t, RoleMaster, perm.RoleOf(e))
		assert.True(t, perm.Allows(e, RoleOwner), "追加主人后应立即放行")
	})

	t.Run("移除主人后立即收回权限", func(t *testing.T) {
		perm := NewPermission()
		perm.SetOwners([]any{"u1"})
		e := permEvent("u1")
		require.True(t, perm.Allows(e, RoleOwner), "前置条件：主人应可执行 owner 级命令")

		perm.SetOwners([]any{})
		assert.False(t, perm.IsMaster("u1"), "应已从主人名单中移除")
		assert.Equal(t, RoleMember, perm.RoleOf(e))
		assert.False(t, perm.Allows(e, RoleOwner), "移除主人后应立即收回权限")
	})

	t.Run("管理员名单更新立即生效", func(t *testing.T) {
		perm := NewPermission()
		e := permEvent("u2")
		require.False(t, perm.Allows(e, RoleAdmin), "初始状态不应放行 admin 级命令")

		perm.SetAdmins([]any{"u2"})
		assert.True(t, perm.IsConfiguredAdmin("u2"), "应被登记为管理员")
		assert.Equal(t, RoleAdmin, perm.RoleOf(e))
		assert.True(t, perm.Allows(e, RoleAdmin), "追加管理员后应立即放行")

		perm.SetAdmins([]any{})
		assert.False(t, perm.IsConfiguredAdmin("u2"), "应已从管理员名单中移除")
		assert.Equal(t, RoleMember, perm.RoleOf(e))
		assert.False(t, perm.Allows(e, RoleAdmin), "移除管理员后应立即收回权限")
	})

	t.Run("AddAdmin 是追加语义", func(t *testing.T) {
		perm := NewPermission()
		perm.SetAdmins([]any{"keep-1"})
		perm.AddAdmin("add-1")

		assert.True(t, perm.IsConfiguredAdmin("keep-1"), "追加不应影响已有管理员")
		assert.True(t, perm.IsConfiguredAdmin("add-1"), "追加的管理员应立即生效")
		assert.True(t, perm.Allows(permEvent("add-1"), RoleAdmin))

		// SetAdmins 是整表替换，会把追加进来的管理员一并清掉。
		perm.SetAdmins([]any{"keep-1"})
		assert.False(t, perm.IsConfiguredAdmin("add-1"), "SetAdmins 是替换语义")
		assert.True(t, perm.IsConfiguredAdmin("keep-1"))
	})

	t.Run("SetOwners 是整表替换", func(t *testing.T) {
		perm := NewPermission()
		perm.SetOwners([]any{"u1", "u2"})
		require.True(t, perm.IsMaster("u1"))
		require.True(t, perm.IsMaster("u2"))

		perm.SetOwners([]any{"u1"})
		assert.True(t, perm.IsMaster("u1"))
		assert.False(t, perm.IsMaster("u2"), "整表替换后未列出的主人应立即失效")
		assert.Equal(t, RoleMember, perm.RoleOf(permEvent("u2")))
	})

	t.Run("数字 id 与字符串 id 等价", func(t *testing.T) {
		perm := NewPermission()
		perm.SetOwners([]any{10001})
		perm.SetAdmins([]any{10002})

		assert.True(t, perm.IsMaster("10001"), "数字 id 应与字符串 id 等价")
		assert.True(t, perm.IsConfiguredAdmin("10002"))
		assert.True(t, perm.Allows(permEvent("10001"), RoleOwner))
		assert.True(t, perm.Allows(permEvent("10002"), RoleAdmin))
	})
}
