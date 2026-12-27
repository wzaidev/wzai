package accounts

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/db"
)

func newTestService(t *testing.T) *Service {
	t.Helper()
	t.Setenv("WZAI_SECRET_KEY", "")
	gdb, err := db.OpenAt(filepath.Join(t.TempDir(), "accounts-test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	svc, err := New(gdb, t.TempDir())
	require.NoError(t, err)
	return svc
}

func TestBootstrapRootPasswordAndSessions(t *testing.T) {
	svc := newTestService(t)
	assert.True(t, svc.RootNeedsPassword())

	u, err := svc.BootstrapRoot("root", "Root#Pass1")
	require.NoError(t, err)
	assert.True(t, u.IsRoot)
	assert.Equal(t, "super", u.GroupName)
	assert.False(t, svc.RootNeedsPassword())
	assert.False(t, svc.VerifyUserPassword(u, "wrong"))
	assert.True(t, svc.VerifyUserPassword(u, "Root#Pass1"))

	// create/update with new password
	_, err = svc.BootstrapRoot("root", "Root#Pass2")
	require.NoError(t, err)
	assert.True(t, svc.VerifyUserPassword(u, "Root#Pass2"))

	sess, logged, err := svc.LoginUser("root", "Root#Pass2")
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.True(t, logged.IsRoot)
	got, ok := svc.ValidateSession(sess.Token)
	require.True(t, ok)
	assert.Equal(t, "root", got.Username)
	assert.Empty(t, got.PasswordHash, "validated user must not expose hash")

	// refresh invalidates old token
	refreshed, err := svc.RefreshSession(sess.Token)
	require.NoError(t, err)
	_, ok = svc.ValidateSession(sess.Token)
	assert.False(t, ok)
	_, ok = svc.ValidateSession(refreshed.Token)
	assert.True(t, ok)

	// list shows masked token prefix only
	list, err := svc.ListSessions()
	require.NoError(t, err)
	require.NotEmpty(t, list)
	found := false
	for _, info := range list {
		assert.NotEqual(t, refreshed.Token, info.Token)
		if info.Token == refreshed.Token[:12] {
			found = true
		}
	}
	assert.True(t, found)

	// drop by prefix
	require.NoError(t, svc.DropSession(refreshed.Token[:12]))
	_, ok = svc.ValidateSession(refreshed.Token)
	assert.False(t, ok)

	_, _, err = svc.LoginUser("root", "wrong")
	require.ErrorIs(t, err, ErrBadCredentials)
}

func TestRegistrationModesApprovalAndInvites(t *testing.T) {
	svc := newTestService(t)
	_, err := svc.BootstrapRoot("root", "Root#Pass1")
	require.NoError(t, err)
	root, err := svc.GetUserByUsername("root")
	require.NoError(t, err)

	// closed by default
	_, _, err = svc.Register(RegisterRequest{Username: "u1", Password: "pw"})
	require.ErrorIs(t, err, ErrRegistrationMode)
	_, err = svc.UpdateRegistrationSettings(RegistrationSettings{Mode: "bogus"}, root.ID)
	require.ErrorIs(t, err, ErrInvalidInput)

	// invite mode
	reg, err := svc.UpdateRegistrationSettings(RegistrationSettings{Mode: ModeInvite, RequireApproval: true, DefaultGroup: "viewer"}, root.ID)
	require.NoError(t, err)
	assert.Equal(t, ModeInvite, reg.Mode)
	inv, err := svc.CreateInvite(root.ID, 1, nil, "test")
	require.NoError(t, err)
	_, _, err = svc.Register(RegisterRequest{Username: "u1", Password: "pw", InviteCode: "WRONG"})
	require.ErrorIs(t, err, ErrInviteInvalid)
	u, sess, err := svc.Register(RegisterRequest{Username: "u1", Password: "pw", InviteCode: inv.Code})
	require.NoError(t, err)
	assert.Nil(t, sess)
	assert.Equal(t, StatusPending, u.Status)
	// pending cannot login
	_, _, err = svc.LoginUser("u1", "pw")
	require.ErrorIs(t, err, ErrUserPending)
	// invite exhausted
	_, _, err = svc.Register(RegisterRequest{Username: "u2", Password: "pw", InviteCode: inv.Code})
	require.ErrorIs(t, err, ErrInviteExhausted)
	// approve then login succeeds
	_, err = svc.SetUserStatus(u.ID, StatusActive)
	require.NoError(t, err)
	_, _, err = svc.LoginUser("u1", "pw")
	require.NoError(t, err)

	// revoke / list / delete invites
	inv2, err := svc.CreateInvite(root.ID, 2, nil, "second")
	require.NoError(t, err)
	revoked, err := svc.RevokeInvite(inv2.ID)
	require.NoError(t, err)
	require.NotNil(t, revoked.RevokedAt)
	_, _, err = svc.Register(RegisterRequest{Username: "u3", Password: "pw", InviteCode: inv2.Code})
	require.ErrorIs(t, err, ErrInviteInvalid)
	invites, err := svc.ListInvites()
	require.NoError(t, err)
	assert.GreaterOrEqual(t, len(invites), 2)
	require.NoError(t, svc.DeleteInvite(inv2.ID))
	require.ErrorIs(t, svc.DeleteInvite(inv2.ID), ErrNotFound)

	// open mode
	_, err = svc.UpdateRegistrationSettings(RegistrationSettings{Mode: ModeOpen, DefaultGroup: "viewer"}, root.ID)
	require.NoError(t, err)
	uOpen, sessOpen, err := svc.Register(RegisterRequest{Username: "open-user", Password: "pw"})
	require.NoError(t, err)
	require.NotNil(t, sessOpen)
	assert.Equal(t, StatusActive, uOpen.Status)

	// im_auto with approval + identity binding after activation
	_, err = svc.UpdateRegistrationSettings(RegistrationSettings{Mode: ModeIMAuto, IMRequireApproval: true, IMDefaultGroup: "viewer"}, root.ID)
	require.NoError(t, err)
	uIM, sessIM, err := svc.Register(RegisterRequest{Username: "im-user", Password: "pw", Platform: "qq", IMUserID: "providers-1", IMAuto: true})
	require.NoError(t, err)
	assert.Nil(t, sessIM)
	assert.Equal(t, StatusPending, uIM.Status)
	_, err = svc.SetUserStatus(uIM.ID, StatusActive)
	require.NoError(t, err)
	_, _, err = svc.Register(RegisterRequest{Username: "im-user2", Password: "pw", IMAuto: true})
	require.ErrorIs(t, err, ErrInvalidInput)
}

func TestAccountDisableEnableRoleAndDelete(t *testing.T) {
	svc := newTestService(t)
	_, err := svc.BootstrapRoot("root", "Root#Pass1")
	require.NoError(t, err)
	root, _ := svc.GetUserByUsername("root")
	alice, err := svc.CreateUser("alice", "alice-pass", "viewer")
	require.NoError(t, err)
	_, err = svc.CreateUser("alice", "x", "viewer")
	require.ErrorIs(t, err, ErrUserExists)
	_, err = svc.CreateUser("badgroup", "x", "nope")
	require.ErrorIs(t, err, ErrGroupNotFound)

	sess, _, err := svc.LoginUser("alice", "alice-pass")
	require.NoError(t, err)
	_, err = svc.SetUserDisabled(alice.ID, true)
	require.NoError(t, err)
	_, ok := svc.ValidateSession(sess.Token)
	assert.False(t, ok, "disabling must revoke sessions")
	_, _, err = svc.LoginUser("alice", "alice-pass")
	require.ErrorIs(t, err, ErrUserDisabled)
	_, err = svc.SetUserDisabled(alice.ID, false)
	require.NoError(t, err)
	_, _, err = svc.LoginUser("alice", "alice-pass")
	require.NoError(t, err)

	// roles
	require.NoError(t, svc.SetUserGroup("alice", "op"))
	err = svc.SetUserGroup("alice", "missing")
	require.ErrorIs(t, err, ErrGroupNotFound)
	assert.Contains(t, svc.PermsForUser("alice"), "config")
	err = svc.SetUserGroup("root", "viewer")
	require.ErrorIs(t, err, ErrRootImmutable)
	// non-root cannot grant super
	lvl := "super"
	_, err = svc.UpdateUserProfile(alice.ID, nil, &lvl, alice)
	require.ErrorIs(t, err, ErrForbidden)
	_, err = svc.UpdateUserProfile(alice.ID, nil, &lvl, root)
	require.NoError(t, err)
	// root promotes alice to root then demotes
	_, err = svc.SetUserRoot(alice.ID, true, root)
	require.NoError(t, err)
	alice, _ = svc.GetUserByID(alice.ID)
	assert.True(t, alice.IsRoot)
	// cannot demote last root? root still root so allowed
	_, err = svc.SetUserRoot(alice.ID, false, root)
	require.NoError(t, err)
	_, err = svc.SetUserRoot(root.ID, false, root)
	require.ErrorIs(t, err, ErrRootImmutable)

	// delete root forbidden; delete normal user ok
	require.ErrorIs(t, svc.DeleteUser("root"), ErrRootImmutable)
	require.NoError(t, svc.DeleteUser("alice"))
	_, err = svc.GetUserByUsername("alice")
	require.ErrorIs(t, err, ErrUserNotFound)
}

func TestAgentRoleMatrixMembersTransferAndBots(t *testing.T) {
	svc := newTestService(t)
	_, err := svc.BootstrapRoot("root", "Root#Pass1")
	require.NoError(t, err)
	root, _ := svc.GetUserByUsername("root")
	owner, _ := svc.CreateUser("owner", "pw", "viewer")
	admin, _ := svc.CreateUser("admin", "pw", "viewer")
	viewer, _ := svc.CreateUser("viewer", "pw", "viewer")
	stranger, _ := svc.CreateUser("stranger", "pw", "viewer")

	agent, err := svc.CreateAgent(owner.ID, "Agent One", "desc", map[string]any{"api_key": "sk-secret-owner", "model": "gpt"})
	require.NoError(t, err)
	// stored config encrypted, masked view hides secret
	var stored db.Agent
	require.NoError(t, svc.DB().First(&stored, agent.ID).Error)
	assert.NotContains(t, stored.Config, "sk-secret-owner")
	assert.True(t, strings.Contains(stored.Config, "enc:v1:"))
	masked, err := svc.GetAgent(agent.ID, owner.ID, false)
	require.NoError(t, err)
	assert.Equal(t, "********", masked.Config["api_key"])
	assert.Equal(t, "gpt", masked.Config["model"])
	revealed, err := svc.RevealAgent(agent.ID, owner.ID, false)
	require.NoError(t, err)
	assert.Equal(t, "sk-secret-owner", revealed.Config["api_key"])

	// stranger forbidden
	_, _, err = svc.GetAgentRole(agent.ID, stranger.ID, false)
	require.ErrorIs(t, err, ErrForbidden)
	_, err = svc.UpdateAgent(agent.ID, stranger, AgentPatch{})
	require.ErrorIs(t, err, ErrForbidden)

	// add admin + viewer
	_, err = svc.AddMember(agent.ID, owner, "admin", RoleAdmin)
	require.NoError(t, err)
	_, err = svc.AddMember(agent.ID, owner, "viewer", RoleViewer)
	require.NoError(t, err)
	_, err = svc.AddMember(agent.ID, owner, "viewer", RoleViewer)
	require.ErrorIs(t, err, ErrMemberExists)
	_, err = svc.AddMember(agent.ID, admin, "stranger", RoleViewer)
	require.ErrorIs(t, err, ErrForbidden, "admin cannot manage members")

	// viewer read only
	_, err = svc.GetAgent(agent.ID, viewer.ID, false)
	require.NoError(t, err)
	_, err = svc.UpdateAgent(agent.ID, viewer, AgentPatch{})
	require.ErrorIs(t, err, ErrForbidden)
	_, err = svc.CreateSandbox(agent.ID, viewer, SandboxInput{Name: "s1", Host: "h"})
	require.ErrorIs(t, err, ErrForbidden)
	_, err = svc.AddAgentBot(agent.ID, viewer, "qq", "qq", "bot1", nil, true)
	require.ErrorIs(t, err, ErrForbidden)

	// admin can update config, bind bots, group overrides, sandbox
	desc := "new desc"
	updated, err := svc.UpdateAgent(agent.ID, admin, AgentPatch{Description: &desc, Config: map[string]any{"token": "tok-123"}})
	require.NoError(t, err)
	assert.NotContains(t, updated.Config, "tok-123")
	assert.Equal(t, "new desc", updated.Description)

	bot, err := svc.AddAgentBot(agent.ID, admin, "onebot", "qq", "12345", map[string]any{"secret": "bot-secret"}, true)
	require.NoError(t, err)
	assert.Equal(t, "********", bot.Config["secret"])
	// duplicate globally rejected even on another agent owned by owner
	agent2, err := svc.CreateAgent(owner.ID, "Agent Two", "", nil)
	require.NoError(t, err)
	_, err = svc.AddAgentBot(agent2.ID, owner, "onebot", "qq", "12345", nil, true)
	require.ErrorIs(t, err, ErrBotBound)
	// different platform/adaptor same bot id allowed
	_, err = svc.AddAgentBot(agent2.ID, owner, "discord", "discord", "12345", nil, true)
	require.NoError(t, err)
	bots, err := svc.ListAgentBots(agent.ID, viewer.ID, false)
	require.NoError(t, err)
	require.Len(t, bots, 1)
	require.NoError(t, svc.DeleteAgentBot(agent.ID, bot.ID, admin))
	_, err = svc.AddAgentBot(agent.ID, admin, "onebot", "qq", "12345", nil, true)
	require.NoError(t, err)

	// member role update
	_, err = svc.UpdateMemberRole(agent.ID, owner, viewer.ID, RoleAdmin)
	require.NoError(t, err)
	_, err = svc.UpdateMemberRole(agent.ID, owner, owner.ID, RoleViewer)
	require.ErrorIs(t, err, ErrLastOwner)
	require.NoError(t, svc.RemoveMember(agent.ID, owner, viewer.ID))
	require.ErrorIs(t, svc.RemoveMember(agent.ID, owner, owner.ID), ErrLastOwner)

	// agent invite token
	raw, _, err := svc.CreateAgentInvite(agent.ID, owner, RoleViewer, time.Minute)
	require.NoError(t, err)
	_, err = svc.AcceptAgentInvite(raw, stranger)
	require.NoError(t, err)
	_, err = svc.AcceptAgentInvite(raw, stranger)
	require.Error(t, err)
	// transfer ownership to admin
	transferred, err := svc.TransferOwnership(agent.ID, owner, "admin")
	require.NoError(t, err)
	assert.Equal(t, admin.ID, transferred.OwnerUserID)
	_, oldRole, err := svc.GetAgentRole(agent.ID, owner.ID, false)
	require.NoError(t, err)
	assert.Equal(t, RoleAdmin, oldRole)
	_, newRole, err := svc.GetAgentRole(agent.ID, admin.ID, false)
	require.NoError(t, err)
	assert.Equal(t, RoleOwner, newRole)
	// old owner no longer can delete; new owner can
	require.ErrorIs(t, svc.DeleteAgent(agent.ID, owner), ErrForbidden)
	// root can see all and delete
	all, err := svc.ListAgentsForUser(root.ID, true)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, len(all), 2)
	require.NoError(t, svc.DeleteAgent(agent.ID, root))
	// user owning agents cannot be deleted
	require.ErrorIs(t, svc.DeleteUser("owner"), ErrForbidden)
}

func TestIMIdentityMergingAndPlatformScoping(t *testing.T) {
	svc := newTestService(t)
	_, err := svc.BootstrapRoot("root", "Root#Pass1")
	require.NoError(t, err)
	alice, _ := svc.CreateUser("alice", "pw", "viewer")
	bob, _ := svc.CreateUser("bob", "pw", "viewer")

	// same user id on different platforms does not collide
	id1, err := svc.BindIMIdentity(alice.ID, "qq", "10001", "AliceQQ")
	require.NoError(t, err)
	id2, err := svc.BindIMIdentity(alice.ID, "discord", "10001", "AliceDC")
	require.NoError(t, err)
	assert.NotEqual(t, id1.ID, id2.ID)
	// same (platform, user) on another user conflicts
	_, err = svc.BindIMIdentity(bob.ID, "qq", "10001", "")
	require.ErrorIs(t, err, ErrIdentityBound)
	// idempotent re-bind to same user
	_, err = svc.BindIMIdentity(alice.ID, "qq", "10001", "AliceQQ2")
	require.NoError(t, err)
	// merged identity: bob's telegram identity moved to alice
	_, err = svc.BindIMIdentity(bob.ID, "telegram", "777", "BobTG")
	require.NoError(t, err)
	merged, err := svc.MergeIMIdentity(alice.ID, "telegram", "777", "BobTG-merged")
	require.NoError(t, err)
	assert.Equal(t, alice.ID, merged.UserID)
	ids, err := svc.ListIMIdentities(alice.ID)
	require.NoError(t, err)
	assert.Len(t, ids, 3)
	u, ident, err := svc.ResolveIMIdentity("telegram", "777")
	require.NoError(t, err)
	assert.Equal(t, alice.ID, u.ID)
	assert.Equal(t, "BobTG-merged", ident.Nickname)
	// bob cannot unbind alice's identity
	require.ErrorIs(t, svc.UnbindIMIdentity(bob.ID, "telegram", "777"), ErrForbidden)
	require.NoError(t, svc.UnbindIMIdentity(alice.ID, "discord", "10001"))
	_, err = svc.FindIMIdentity("discord", "10001")
	require.ErrorIs(t, err, ErrNotFound)
	// link identity one-time token
	raw, _, err := svc.IssueLinkIdentityToken(bob.ID, "wechat", "wx-1", "BobWX", time.Minute)
	require.NoError(t, err)
	bound, err := svc.RedeemLinkIdentityToken(raw, bob)
	require.NoError(t, err)
	assert.Equal(t, "wx-1", bound.IMUserID)
	_, err = svc.RedeemToken(raw, PurposeLinkIdentity)
	require.ErrorIs(t, err, ErrTokenUsed)
}

func TestGroupSettingsWhitelistEncryptionVersionAndAdminCheck(t *testing.T) {
	svc := newTestService(t)
	_, err := svc.BootstrapRoot("root", "Root#Pass1")
	require.NoError(t, err)
	owner, _ := svc.CreateUser("owner", "pw", "viewer")
	admin, _ := svc.CreateUser("admin", "pw", "viewer")
	viewer, _ := svc.CreateUser("viewer", "pw", "viewer")
	stranger, _ := svc.CreateUser("stranger", "pw", "viewer")
	agent, err := svc.CreateAgent(owner.ID, "A", "", nil)
	require.NoError(t, err)
	_, _ = svc.AddMember(agent.ID, owner, "admin", RoleAdmin)
	_, _ = svc.AddMember(agent.ID, owner, "viewer", RoleViewer)

	// unknown key rejected
	_, err = svc.UpsertGroupSetting(agent.ID, "qq", "g1", owner, false, GroupSettingInput{
		Settings: map[string]any{"unknown_key": 1},
	})
	require.ErrorIs(t, err, ErrInvalidInput)
	// invalid probability rejected
	_, err = svc.UpsertGroupSetting(agent.ID, "qq", "g1", owner, false, GroupSettingInput{
		Settings: map[string]any{"trigger_probability": 2.5},
	})
	require.ErrorIs(t, err, ErrInvalidInput)

	// viewer cannot write
	_, err = svc.UpsertGroupSetting(agent.ID, "qq", "g1", viewer, false, GroupSettingInput{
		Settings: map[string]any{"enabled": true},
	})
	require.ErrorIs(t, err, ErrForbidden)

	// admin writes with model api key
	v1, err := svc.UpsertGroupSetting(agent.ID, "qq", "g1", admin, false, GroupSettingInput{
		Settings: map[string]any{
			"personality": "group_persona", "reply_style": "brief", "trigger_probability": 0.3,
			"trigger_keywords": []string{"hello", "wzai"}, "enabled": true, "group_memory_enabled": true,
		},
		Model: &GroupModelInput{Provider: "deepseek", BaseURL: "https://api.example", Model: "deepseek-chat", APIKey: "sk-group-secret"},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, v1.Version)
	assert.Equal(t, "********", v1.Model.APIKey)
	assert.True(t, v1.Model.HasAPIKey)
	assert.Equal(t, "group_persona", v1.Settings["personality"])
	// stored encrypted
	var row db.GroupSetting
	require.NoError(t, svc.DB().Where("agent_id = ? AND platform = ? AND group_id = ?", agent.ID, "qq", "g1").First(&row).Error)
	assert.NotContains(t, row.ModelAPIKeyEnc, "sk-group-secret")
	assert.True(t, strings.HasPrefix(row.ModelAPIKeyEnc, "enc:v1:"))

	// update with masked key keeps existing key, bumps version & records revision
	v2, err := svc.UpsertGroupSetting(agent.ID, "qq", "g1", owner, false, GroupSettingInput{
		Settings: map[string]any{"enabled": false},
		Model:    &GroupModelInput{Provider: "deepseek", BaseURL: "https://api.example", Model: "deepseek-chat", APIKey: "********"},
	})
	require.NoError(t, err)
	assert.Equal(t, 2, v2.Version)
	assert.False(t, v2.Settings["enabled"].(bool))
	var revs int64
	require.NoError(t, svc.DB().Model(&db.GroupSettingRevision{}).Where("agent_id = ?", agent.ID).Count(&revs).Error)
	assert.EqualValues(t, 2, revs)

	// reveal requires agent admin/root
	_, err = svc.RevealGroupSetting(agent.ID, "qq", "g1", viewer)
	require.ErrorIs(t, err, ErrForbidden)
	rev, err := svc.RevealGroupSetting(agent.ID, "qq", "g1", admin)
	require.NoError(t, err)
	assert.Equal(t, "sk-group-secret", rev.Model.APIKey)

	// group admin verification: platform role param
	ok, reason := svc.VerifyGroupAdmin(agent.ID, "qq", "g1", "im-999", "owner")
	assert.True(t, ok)
	assert.Equal(t, "platform_role", reason)
	ok, _ = svc.VerifyGroupAdmin(agent.ID, "qq", "g1", "im-999", "")
	assert.False(t, ok)
	// fallback via bound IM identity of agent admin
	_, err = svc.BindIMIdentity(admin.ID, "qq", "admin-im", "Admin")
	require.NoError(t, err)
	ok, reason = svc.VerifyGroupAdmin(agent.ID, "qq", "g1", "admin-im", "")
	assert.True(t, ok)
	assert.Contains(t, reason, "bound_agent")
	// bound viewer is not group admin
	_, err = svc.BindIMIdentity(viewer.ID, "qq", "viewer-im", "Viewer")
	require.NoError(t, err)
	ok, _ = svc.VerifyGroupAdmin(agent.ID, "qq", "g1", "viewer-im", "")
	assert.False(t, ok)

	// verified group admin (stranger) can configure this group only
	_, err = svc.UpsertGroupSetting(agent.ID, "qq", "g2", stranger, true, GroupSettingInput{Settings: map[string]any{"enabled": true}})
	require.NoError(t, err)
	// stranger without group admin proof cannot
	_, err = svc.UpsertGroupSetting(agent.ID, "qq", "g3", stranger, false, GroupSettingInput{Settings: map[string]any{"enabled": true}})
	require.ErrorIs(t, err, ErrForbidden)

	// delete
	require.ErrorIs(t, svc.DeleteGroupSetting(agent.ID, "qq", "g2", viewer, false), ErrForbidden)
	require.NoError(t, svc.DeleteGroupSetting(agent.ID, "qq", "g2", owner, false))
	_, err = svc.GetGroupSetting(agent.ID, "qq", "g2", owner, false)
	require.ErrorIs(t, err, ErrNotFound)

	// group admin token
	raw, _, err := svc.IssueGroupAdminToken(agent.ID, "qq", "g1", "im-999", "admin", owner.ID, time.Minute)
	require.NoError(t, err)
	tok, err := svc.RedeemToken(raw, PurposeGroupAdmin)
	require.NoError(t, err)
	assert.Equal(t, accountsPurposeGroupAdminForTest, tok.Purpose)
}

const accountsPurposeGroupAdminForTest = PurposeGroupAdmin

func TestSandboxEncryptionMaskingPermissionsAndQuotas(t *testing.T) {
	svc := newTestService(t)
	_, err := svc.BootstrapRoot("root", "Root#Pass1")
	require.NoError(t, err)
	owner, _ := svc.CreateUser("owner", "pw", "viewer")
	admin, _ := svc.CreateUser("admin", "pw", "viewer")
	viewer, _ := svc.CreateUser("viewer", "pw", "viewer")
	agent, err := svc.CreateAgent(owner.ID, "A", "", nil)
	require.NoError(t, err)
	_, _ = svc.AddMember(agent.ID, owner, "admin", RoleAdmin)
	_, _ = svc.AddMember(agent.ID, owner, "viewer", RoleViewer)

	key := "-----BEGIN OPENSSH PRIVATE KEY-----\nSECRETKEYMATERIAL\n-----END OPENSSH PRIVATE KEY-----"
	pw := "ssh-password-secret"
	created, err := svc.CreateSandbox(agent.ID, admin, SandboxInput{
		Name: "prod", Host: "10.0.0.5", Port: 2222, User: "deploy", AuthType: "key",
		PrivateKey: key, Password: pw, WorkingDir: "/srv", AllowNetwork: true, AllowedTools: []string{"bash", "read_file"},
	})
	require.NoError(t, err)
	assert.Equal(t, "********", created.PrivateKey)
	assert.Equal(t, "********", created.Password)
	assert.True(t, created.HasPrivateKey)
	assert.True(t, created.HasPassword)
	// DB ciphertext has no plaintext
	var row db.SandboxTarget
	require.NoError(t, svc.DB().First(&row, created.ID).Error)
	assert.NotContains(t, row.PrivateKeyEnc, "SECRETKEYMATERIAL")
	assert.NotContains(t, row.PasswordEnc, pw)
	assert.True(t, strings.HasPrefix(row.PrivateKeyEnc, "enc:v1:"))
	assert.Equal(t, 2222, row.Port)
	assert.Equal(t, `["bash","read_file"]`, row.AllowedTools)

	// duplicate name on same agent
	_, err = svc.CreateSandbox(agent.ID, admin, SandboxInput{Name: "prod", Host: "other"})
	require.ErrorIs(t, err, ErrSandboxExists)

	// viewer read masked, cannot write/reveal/delete
	list, err := svc.ListSandboxes(agent.ID, viewer.ID, false)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, "********", list[0].PrivateKey)
	_, err = svc.CreateSandbox(agent.ID, viewer, SandboxInput{Name: "x", Host: "y"})
	require.ErrorIs(t, err, ErrForbidden)
	_, err = svc.UpdateSandbox(agent.ID, created.ID, viewer, SandboxPatch{})
	require.ErrorIs(t, err, ErrForbidden)
	_, err = svc.RevealSandbox(agent.ID, created.ID, viewer)
	require.ErrorIs(t, err, ErrForbidden)
	require.ErrorIs(t, svc.DeleteSandbox(agent.ID, created.ID, viewer), ErrForbidden)

	// update with mask keeps old secret; new password replaces
	host := "10.0.0.6"
	mask := "********"
	newPw := "new-ssh-pw"
	updated, err := svc.UpdateSandbox(agent.ID, created.ID, admin, SandboxPatch{Host: &host, PrivateKey: &mask, Password: &newPw, Enabled: boolPtrFalse()})
	require.NoError(t, err)
	assert.Equal(t, "10.0.0.6", updated.Host)
	assert.False(t, updated.Enabled)

	// reveal returns plaintext
	rev, err := svc.RevealSandbox(agent.ID, created.ID, admin)
	require.NoError(t, err)
	assert.Equal(t, key, rev.PrivateKey)
	assert.Equal(t, newPw, rev.Password)

	// quotas via global policy
	require.NoError(t, svc.SetPolicy(PolicyQuotas, map[string]any{"max_sandboxes_per_agent": float64(2)}, owner.ID))
	_, err = svc.CreateSandbox(agent.ID, owner, SandboxInput{Name: "second", Host: "h2"})
	require.NoError(t, err)
	_, err = svc.CreateSandbox(agent.ID, owner, SandboxInput{Name: "third", Host: "h3"})
	require.ErrorIs(t, err, ErrQuotaExceeded)
	gotPolicy, err := svc.GetPolicy(PolicyQuotas)
	require.NoError(t, err)
	assert.EqualValues(t, 2, gotPolicy["max_sandboxes_per_agent"])

	// delete
	require.NoError(t, svc.DeleteSandbox(agent.ID, created.ID, admin))
	_, err = svc.GetSandbox(agent.ID, created.ID, owner.ID, false)
	require.ErrorIs(t, err, ErrNotFound)
}

func boolPtrFalse() *bool { b := false; return &b }

func TestAuditLogsAndOneTimeTokens(t *testing.T) {
	svc := newTestService(t)
	root, err := svc.BootstrapRoot("root", "Root#Pass1")
	require.NoError(t, err)
	owner, _ := svc.CreateUser("owner", "pw", "viewer")
	agent, err := svc.CreateAgent(owner.ID, "A", "", nil)
	require.NoError(t, err)
	_, err = svc.CreateSandbox(agent.ID, owner, SandboxInput{Name: "s", Host: "h", AuthType: "password", Password: "top-secret-pw"})
	require.NoError(t, err)
	svc.Audit(AuditEntry{ActorID: owner.ID, ActorName: "owner", AgentID: agent.ID, Action: "test.sensitive", TargetType: "x", TargetID: "1",
		Detail: map[string]any{"password": "p1", "api_key": "k1", "nested": map[string]any{"private_key": "pk"}, "ok": "visible"}, IP: "127.0.0.1"})
	logs, err := svc.ListAuditLogs(AuditFilter{AgentID: agent.ID, Limit: 100})
	require.NoError(t, err)
	found := false
	for _, l := range logs {
		assert.NotContains(t, l.Detail, "top-secret-pw")
		assert.NotContains(t, l.Detail, "\"p1\"")
		assert.NotContains(t, l.Detail, "\"k1\"")
		assert.NotContains(t, l.Detail, "pk")
		if l.Action == "test.sensitive" {
			found = true
			assert.Contains(t, l.Detail, "visible")
			assert.Equal(t, "127.0.0.1", l.IP)
		}
	}
	assert.True(t, found)
	actions := map[string]bool{}
	for _, l := range logs {
		actions[l.Action] = true
	}
	assert.True(t, actions["agent.create"])
	assert.True(t, actions["sandbox.create"])

	// scoped listing for non-root: only own actions or administered agents
	other, _ := svc.CreateUser("other", "pw", "viewer")
	otherAgent, _ := svc.CreateAgent(other.ID, "B", "", nil)
	_, _ = svc.AddMember(otherAgent.ID, other, "owner", RoleAdmin)
	scopedOther, err := svc.ListAuditLogsScoped(other.ID, []uint{otherAgent.ID}, AuditFilter{Limit: 100})
	require.NoError(t, err)
	for _, l := range scopedOther {
		assert.True(t, l.ActorID == other.ID || l.AgentID == otherAgent.ID)
	}
	scopedOwner, err := svc.ListAuditLogsScoped(owner.ID, []uint{agent.ID}, AuditFilter{Limit: 200})
	require.NoError(t, err)
	assert.NotEmpty(t, scopedOwner)
	for _, l := range scopedOwner {
		assert.True(t, l.ActorID == owner.ID || l.AgentID == agent.ID)
	}
	_ = root

	// one-time tokens: once, purpose, expiry
	raw, tok, err := svc.IssueToken(PurposeIMLogin, TokenScope{UserID: owner.ID}, 0, nil, root.ID)
	require.NoError(t, err)
	assert.NotEmpty(t, raw)
	peek, err := svc.PeekToken(raw)
	require.NoError(t, err)
	assert.Equal(t, PurposeIMLogin, peek.Purpose)
	// wrong purpose does not consume
	_, err = svc.RedeemToken(raw, PurposeLinkIdentity)
	require.ErrorIs(t, err, ErrTokenInvalid)
	_, err = svc.RedeemToken(raw, PurposeIMLogin)
	require.NoError(t, err)
	_, err = svc.RedeemToken(raw, PurposeIMLogin)
	require.ErrorIs(t, err, ErrTokenUsed)
	// stored token is hashed
	var row db.OneTimeToken
	require.NoError(t, svc.DB().First(&row, tok.ID).Error)
	assert.NotEqual(t, raw, row.TokenHash)
	assert.NotContains(t, row.TokenHash, raw)

	// expired token
	rawExp, tokExp, err := svc.IssueToken(PurposeRevealSecret, TokenScope{AgentID: agent.ID}, time.Minute, nil, root.ID)
	require.NoError(t, err)
	require.NoError(t, svc.DB().Model(&db.OneTimeToken{}).Where("id = ?", tokExp.ID).Update("expires_at", time.Now().Add(-time.Minute)).Error)
	_, err = svc.RedeemToken(rawExp, PurposeRevealSecret)
	require.ErrorIs(t, err, ErrTokenExpired)
	_, _ = svc.RedeemToken(rawExp, PurposeRevealSecret)

	// im_login token redemption issues a valid session
	rawLogin, _, err := svc.IssueIMLoginToken(owner.ID, "qq", "im-1", time.Minute)
	require.NoError(t, err)
	sess, u, err := svc.RedeemIMLoginToken(rawLogin)
	require.NoError(t, err)
	assert.Equal(t, "owner", u.Username)
	_, ok := svc.ValidateSession(sess.Token)
	assert.True(t, ok)
}

func TestLegacyImportPreservesPassword(t *testing.T) {
	svc := newTestService(t)
	hash, err := HashPassword("legacy-root-pw")
	require.NoError(t, err)
	imported, err := svc.ImportUser("root", hash, "root", "super", true)
	require.NoError(t, err)
	assert.True(t, imported.IsRoot)
	assert.False(t, svc.RootNeedsPassword())
	_, _, err = svc.LoginUser("root", "legacy-root-pw")
	require.NoError(t, err)
	// importing again does not clobber an existing password
	_, err = svc.ImportUser("root", "other", "root", "super", true)
	require.NoError(t, err)
	_, _, err = svc.LoginUser("root", "legacy-root-pw")
	require.NoError(t, err)
}
