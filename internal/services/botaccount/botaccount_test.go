package botaccount

// Bot 平台身份服务的单元测试（botaccount.go）。
//
// 这个包回答的是「这条消息是不是 bot 自己发的」——
// 判错的后果是 bot 把自己说的话当成别人的话。
// 之前该包**没有任何测试**。

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/db"
)

// newTestDB 建立一个临时数据库。
func newTestDB(t *testing.T) {
	t.Helper()
	_, err := db.OpenAt(filepath.Join(t.TempDir(), "botaccount.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
}

// newService 造一个带默认配置的服务。
func newService() *Service {
	cfg := &config.Config{}
	cfg.Bot = config.BotConfig{Platform: "qq", QQAccount: "10001"}
	return NewService(cfg)
}

// TestIsBotSelfFromDatabase 验证数据库里的账号被认作自己。
func TestIsBotSelfFromDatabase(t *testing.T) {
	newTestDB(t)
	gdb, err := db.Get()
	require.NoError(t, err)
	require.NoError(t, gdb.Create(&db.BotPlatformAccount{
		Platform: "onebot", AccountID: "bot-1", FirstSeenAt: time.Now(),
	}).Error)

	svc := newService()
	assert.True(t, svc.IsBotSelf("onebot", "bot-1"))
	assert.False(t, svc.IsBotSelf("onebot", "someone-else"))
}

// TestIsBotSelfPlatformCaseInsensitive 验证平台名大小写不敏感。
func TestIsBotSelfPlatformCaseInsensitive(t *testing.T) {
	newTestDB(t)
	gdb, err := db.Get()
	require.NoError(t, err)
	require.NoError(t, gdb.Create(&db.BotPlatformAccount{
		Platform: "OneBot", AccountID: "bot-1", FirstSeenAt: time.Now(),
	}).Error)

	svc := newService()
	assert.True(t, svc.IsBotSelf("ONEBOT", "bot-1"), "平台名应归一化后比较")
}

// TestIsBotSelfDisabledAccount 验证被禁用的账号不再被认作自己。
func TestIsBotSelfDisabledAccount(t *testing.T) {
	newTestDB(t)
	gdb, err := db.Get()
	require.NoError(t, err)
	now := time.Now()
	require.NoError(t, gdb.Create(&db.BotPlatformAccount{
		Platform: "onebot", AccountID: "bot-off", Disabled: true,
		DisabledAt: &now, FirstSeenAt: time.Now(),
	}).Error)

	svc := newService()
	assert.False(t, svc.IsBotSelf("onebot", "bot-off"), "禁用账号不应被认作自己")
}

// TestIsBotSelfWebUIPlatform 验证 webui/internal 平台的固定身份。
func TestIsBotSelfWebUIPlatform(t *testing.T) {
	newTestDB(t)
	svc := newService()
	assert.True(t, svc.IsBotSelf("webui", WebUIBotUserID))
	assert.True(t, svc.IsBotSelf("internal", WebUIBotUserID))
	assert.False(t, svc.IsBotSelf("webui", "someone"))
}

// TestIsBotSelfEmptyUserID 验证空账号返回 false。
func TestIsBotSelfEmptyUserID(t *testing.T) {
	newTestDB(t)
	svc := newService()
	assert.False(t, svc.IsBotSelf("onebot", ""))
	assert.False(t, svc.IsBotSelf("", "bot-1"))
}

// TestIsBotSelfFallsBackToConfig 验证没有事实记录时用配置里的账号。
func TestIsBotSelfFallsBackToConfig(t *testing.T) {
	newTestDB(t)
	svc := newService()
	// 数据库里没有 onebot 平台的事实记录 → 用配置兜底（platform=qq, account=10001）。
	assert.True(t, svc.IsBotSelf("qq", "10001"))
}

// TestRecordAdapterAccountPersists 验证上报账号会落库并被认作自己。
func TestRecordAdapterAccountPersists(t *testing.T) {
	newTestDB(t)
	svc := newService()
	ctx := context.Background()

	res, err := svc.RecordAdapterAccount(ctx, AdapterAccountIdentity{
		Platform: "onebot", AccountID: "bot-2", AdapterID: "a1", PluginID: "p1",
	}, "adapter")
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.True(t, res.Persisted)
	assert.True(t, res.Enabled)

	// 落库了。
	accounts, err := svc.ListAccounts(ctx)
	require.NoError(t, err)
	require.Len(t, accounts, 1)
	assert.Equal(t, "bot-2", accounts[0].AccountID)

	// 并且被认作自己。
	assert.True(t, svc.IsBotSelf("onebot", "bot-2"))
}

// TestRecordAdapterAccountRejectsEmpty 验证缺少平台或账号时报错。
func TestRecordAdapterAccountRejectsEmpty(t *testing.T) {
	newTestDB(t)
	svc := newService()
	ctx := context.Background()

	_, err := svc.RecordAdapterAccount(ctx, AdapterAccountIdentity{Platform: "", AccountID: "x"}, "adapter")
	assert.Error(t, err)
	_, err = svc.RecordAdapterAccount(ctx, AdapterAccountIdentity{Platform: "onebot", AccountID: ""}, "adapter")
	assert.Error(t, err)
}

// TestSetDisabledUpdatesSelfRecognition 验证禁用/恢复会同步到内存快照。
func TestSetDisabledUpdatesSelfRecognition(t *testing.T) {
	newTestDB(t)
	gdb, err := db.Get()
	require.NoError(t, err)
	require.NoError(t, gdb.Create(&db.BotPlatformAccount{
		Platform: "onebot", AccountID: "bot-3", FirstSeenAt: time.Now(),
	}).Error)

	svc := newService()
	ctx := context.Background()
	assert.True(t, svc.IsBotSelf("onebot", "bot-3"))

	require.NoError(t, svc.SetDisabled(ctx, "onebot", "bot-3", true))
	assert.False(t, svc.IsBotSelf("onebot", "bot-3"), "禁用后不应再被认作自己")

	require.NoError(t, svc.SetDisabled(ctx, "onebot", "bot-3", false))
	assert.True(t, svc.IsBotSelf("onebot", "bot-3"), "恢复后应重新被认作自己")
}

// TestGetBotAccountsReturnsCopy 验证返回的是副本。
//
// 调用方改了返回的 map，不能影响服务内部状态 ——
// 否则外部一次误操作就能让 bot 认不出自己。
func TestGetBotAccountsReturnsCopy(t *testing.T) {
	newTestDB(t)
	gdb, err := db.Get()
	require.NoError(t, err)
	require.NoError(t, gdb.Create(&db.BotPlatformAccount{
		Platform: "onebot", AccountID: "bot-4", FirstSeenAt: time.Now(),
	}).Error)

	svc := newService()
	accounts := svc.GetBotAccounts("onebot")
	require.Contains(t, accounts, "bot-4")
	delete(accounts, "bot-4")
	accounts["injected"] = struct{}{}

	assert.True(t, svc.IsBotSelf("onebot", "bot-4"), "外部修改不应影响内部状态")
	assert.False(t, svc.IsBotSelf("onebot", "injected"), "外部注入的账号不应被认作自己")
}

// TestDeleteByIDRemovesSelfRecognition 验证删除账号后不再被认作自己。
func TestDeleteByIDRemovesSelfRecognition(t *testing.T) {
	newTestDB(t)
	gdb, err := db.Get()
	require.NoError(t, err)
	acc := db.BotPlatformAccount{Platform: "onebot", AccountID: "bot-5", FirstSeenAt: time.Now()}
	require.NoError(t, gdb.Create(&acc).Error)

	svc := newService()
	ctx := context.Background()
	assert.True(t, svc.IsBotSelf("onebot", "bot-5"))

	require.NoError(t, svc.DeleteByID(ctx, acc.ID))
	assert.False(t, svc.IsBotSelf("onebot", "bot-5"))
}
