package person

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/maibot/maibot/internal/db"
)

// openTestDB 打开一个仅用于当前测试的临时数据库。
func openTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dir := t.TempDir()
	gdb, err := db.OpenAt(filepath.Join(dir, db.DBFileName))
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = db.Close()
	})
	return gdb
}

// TestRegisterPersonPersistsCompleteProfile 覆盖注册时档案一次性完整落库。
//
// 回归点：旧实现会先写一次群名片、再写一次完整档案，
// 中途失败会留下只有部分字段的半成品记录。
func TestRegisterPersonPersistsCompleteProfile(t *testing.T) {
	ctx := context.Background()
	gdb := openTestDB(t)

	p := RegisterPerson(ctx, "qq", "user-1", "小明", "group-1", "群里的名字")
	require.NotNil(t, p)

	var record db.PersonInfo
	require.NoError(t, gdb.Where("person_id = ?", p.PersonID).First(&record).Error)
	assert.True(t, record.IsKnown)
	assert.Equal(t, "qq", record.Platform)
	assert.Equal(t, "user-1", record.UserID)
	assert.Equal(t, "小明", record.UserNickname)
	assert.Equal(t, 1, record.KnowCounts)
	require.NotNil(t, record.GroupCardname)
	var cardnames []GroupCardnameRecord
	require.NoError(t, json.Unmarshal([]byte(*record.GroupCardname), &cardnames))
	require.Len(t, cardnames, 1)
	assert.Equal(t, "group-1", cardnames[0].GroupID)
	assert.Equal(t, "群里的名字", cardnames[0].GroupCardname)
}

// TestRegisterPersonTwiceUpdatesCardname 覆盖已认识用户再次发言时更新群名片。
func TestRegisterPersonTwiceUpdatesCardname(t *testing.T) {
	ctx := context.Background()
	gdb := openTestDB(t)

	first := RegisterPerson(ctx, "qq", "user-2", "小红", "group-2", "旧名片")
	require.NotNil(t, first)

	second := RegisterPerson(ctx, "qq", "user-2", "小红", "group-2", "新名片")
	require.NotNil(t, second)
	assert.Equal(t, first.PersonID, second.PersonID)

	var record db.PersonInfo
	require.NoError(t, gdb.Where("person_id = ?", first.PersonID).First(&record).Error)
	require.NotNil(t, record.GroupCardname)
	var cardnames []GroupCardnameRecord
	require.NoError(t, json.Unmarshal([]byte(*record.GroupCardname), &cardnames))
	require.Len(t, cardnames, 1)
	assert.Equal(t, "新名片", cardnames[0].GroupCardname)
}

// TestAddGroupCardnameRollbackOnFailure 覆盖保存失败时的内存回滚。
//
// 回归点：旧实现吞掉同步错误并返回 true，内存与数据库会不一致。
func TestAddGroupCardnameRollbackOnFailure(t *testing.T) {
	ctx := context.Background()
	gdb := openTestDB(t)

	p := RegisterPerson(ctx, "qq", "user-3", "小刚", "", "")
	require.NotNil(t, p)

	// 破坏表结构，使写入以真实错误失败（而不是 not found）。
	require.NoError(t, gdb.Exec("DROP TABLE person_info").Error)

	ok, err := p.AddGroupCardnameWithError(ctx, "group-3", "名片")
	require.Error(t, err)
	assert.False(t, ok)
	assert.Contains(t, err.Error(), "保存群名片失败")

	// 内存状态必须回滚，不能留下未落库的群名片。
	assert.Empty(t, p.GroupCardnameList)
}

// TestAddGroupCardnameUnknownPerson 覆盖未注册人物不能保存群名片。
func TestAddGroupCardnameUnknownPerson(t *testing.T) {
	ctx := context.Background()
	openTestDB(t)

	p := &Person{PersonID: "unknown-person"}
	ok, err := p.AddGroupCardnameWithError(ctx, "group", "名片")
	require.Error(t, err)
	assert.False(t, ok)
	assert.Contains(t, err.Error(), "尚未注册")
}

// TestLoadFromDatabaseResetsStaleFields 覆盖重新加载时清空旧数据。
//
// 回归点：旧实现只覆盖数据库里有的字段，记录被删除后会残留上一次的档案内容。
func TestLoadFromDatabaseResetsStaleFields(t *testing.T) {
	ctx := context.Background()
	gdb := openTestDB(t)

	p := RegisterPerson(ctx, "qq", "user-4", "小李", "group-4", "名片")
	require.NotNil(t, p)
	require.True(t, p.IsKnown)
	require.NotEmpty(t, p.GroupCardnameList)

	require.NoError(t, gdb.Where("person_id = ?", p.PersonID).Delete(&db.PersonInfo{}).Error)

	p.LoadFromDatabase(ctx)
	assert.False(t, p.IsKnown)
	assert.Empty(t, p.Nickname)
	assert.Empty(t, p.PersonName)
	assert.Empty(t, p.MemoryPoints)
	assert.Empty(t, p.GroupCardnameList)
}

// TestLoadFromDatabaseErrSurfacesError 覆盖数据库异常能被调用方感知。
//
// 回归点：旧实现把查询错误与"记录不存在"都当成空数据，错误被完全吞掉。
func TestLoadFromDatabaseErrSurfacesError(t *testing.T) {
	ctx := context.Background()
	gdb := openTestDB(t)

	require.NoError(t, gdb.Exec("DROP TABLE person_info").Error)

	p := &Person{PersonID: "broken"}
	err := p.LoadFromDatabaseErr(ctx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "查询人物信息失败")
}

// TestSyncToDatabaseKeepsKnownTimes 覆盖空时间不会抹掉已有的认识时间。
//
// 回归点：旧实现无条件用内存里的空值覆盖数据库字段。
func TestSyncToDatabaseKeepsKnownTimes(t *testing.T) {
	ctx := context.Background()
	gdb := openTestDB(t)

	p := RegisterPerson(ctx, "qq", "user-5", "小王", "", "")
	require.NotNil(t, p)

	loaded := NewPerson(ctx, p.PersonID)
	require.NotNil(t, loaded.KnowSince)

	loaded.KnowSince = nil
	loaded.LastKnow = nil
	require.NoError(t, loaded.SyncToDatabase(ctx))

	var record db.PersonInfo
	require.NoError(t, gdb.Where("person_id = ?", p.PersonID).First(&record).Error)
	assert.NotNil(t, record.FirstKnownTime)
	assert.NotNil(t, record.LastKnownTime)
}

// TestGetPersonIDByName 覆盖按名称查询的唯一性判断。
func TestGetPersonIDByName(t *testing.T) {
	ctx := context.Background()
	gdb := openTestDB(t)

	require.NoError(t, gdb.Create(&db.PersonInfo{PersonID: "pid-1", PersonName: strPtr("同名"), IsKnown: true}).Error)
	require.NoError(t, gdb.Create(&db.PersonInfo{PersonID: "pid-2", PersonName: strPtr("同名"), IsKnown: true}).Error)

	// 多个同名时返回空字符串。
	assert.Empty(t, GetPersonIDByName(ctx, "同名"))

	require.NoError(t, gdb.Create(&db.PersonInfo{PersonID: "pid-3", PersonName: strPtr("唯一"), IsKnown: true}).Error)
	assert.Equal(t, "pid-3", GetPersonIDByName(ctx, "唯一"))
}

// TestConcurrentAddGroupCardname 覆盖并发更新群名片不丢更新、不产生数据竞争。
func TestConcurrentAddGroupCardname(t *testing.T) {
	ctx := context.Background()
	gdb := openTestDB(t)

	p := RegisterPerson(ctx, "qq", "user-6", "小赵", "", "")
	require.NotNil(t, p)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := p.AddGroupCardnameWithError(ctx, "group-"+string(rune('a'+i)), "名片")
			assert.NoError(t, err)
		}(i)
	}
	wg.Wait()

	var record db.PersonInfo
	require.NoError(t, gdb.Where("person_id = ?", p.PersonID).First(&record).Error)
	require.NotNil(t, record.GroupCardname)
	var cardnames []GroupCardnameRecord
	require.NoError(t, json.Unmarshal([]byte(*record.GroupCardname), &cardnames))
	assert.Len(t, cardnames, 8)
}

// strPtr 返回字符串指针。
func strPtr(s string) *string { return &s }
