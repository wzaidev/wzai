// Package person 提供人物信息 CRUD。
//
// 对应 Python 版 src/person_info/person_info.py：
//   - get_person_id 生成唯一人物 ID
//   - is_person_known 判断是否已认识
//   - Person 结构的数据库加载与同步
//   - 字符串相似度计算（Levenshtein 距离）
package person

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/db"
)

// 日志器。
var log = logger.Get("person_info")

// GetPersonID 生成唯一人物 ID，对应 Python 版 get_person_id。
func GetPersonID(platform, userID string) string {
	platform = strings.TrimSpace(platform)
	// 处理 platform-xxx 格式。
	if idx := strings.Index(platform, "-"); idx > 0 {
		platform = platform[idx+1:]
	}
	key := platform + "_" + strings.TrimSpace(userID)
	sum := md5.Sum([]byte(key))
	return hex.EncodeToString(sum[:])
}

// GroupCardnameRecord 是群名片记录。
type GroupCardnameRecord struct {
	GroupID       string `json:"group_id"`
	GroupCardname string `json:"group_cardname"`
}

// Person 是人物信息，对应 Python 版 Person。
type Person struct {
	mu                sync.Mutex
	PersonID          string
	Platform          string
	UserID            string
	Nickname          string
	IsKnown           bool
	PersonName        string
	NameReason        string
	KnowTimes         int
	KnowSince         *time.Time
	LastKnow          *time.Time
	MemoryPoints      []string
	GroupCardnameList []GroupCardnameRecord
}

// NewPerson 按 person_id 加载人物，对应 Python 版 Person.__init__。
func NewPerson(ctx context.Context, personID string) *Person {
	p := &Person{PersonID: personID}
	p.LoadFromDatabase(ctx)
	return p
}

// NewPersonByPlatform 按 platform + user_id 创建。
func NewPersonByPlatform(ctx context.Context, platform, userID string) *Person {
	return NewPerson(ctx, GetPersonID(platform, userID))
}

// LoadFromDatabase 从数据库加载，对应 Python 版 load_from_database。
func (p *Person) LoadFromDatabase(ctx context.Context) {
	if err := p.LoadFromDatabaseErr(ctx); err != nil {
		log.Warnf("加载用户 %s 失败: %v", p.PersonID, err)
	}
}

// LoadFromDatabaseErr 从数据库加载并返回错误。
//
// 旧实现把查询失败与"记录不存在"都当成空数据，且不会清空上一次加载的残留字段，
// 调用方无法区分错误，也可能出现新旧数据混在一起的半成品档案。
func (p *Person) LoadFromDatabaseErr(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	// 先清空旧状态，避免上一次加载的数据残留。
	p.Platform = ""
	p.UserID = ""
	p.Nickname = ""
	p.IsKnown = false
	p.PersonName = ""
	p.NameReason = ""
	p.KnowTimes = 0
	p.KnowSince = nil
	p.LastKnow = nil
	p.MemoryPoints = nil
	p.GroupCardnameList = nil

	gdb, err := db.Get()
	if err != nil {
		return fmt.Errorf("获取数据库连接失败: %w", err)
	}
	var record db.PersonInfo
	result := gdb.WithContext(ctx).Where("person_id = ?", p.PersonID).First(&record)
	if result.Error != nil {
		if db.IsNotFound(result.Error) {
			return nil
		}
		return fmt.Errorf("查询人物信息失败: %w", result.Error)
	}
	p.UserID = record.UserID
	p.Platform = record.Platform
	p.IsKnown = record.IsKnown
	p.Nickname = record.UserNickname
	if record.PersonName != nil && *record.PersonName != "" {
		p.PersonName = *record.PersonName
	} else {
		p.PersonName = p.Nickname
	}
	if record.NameReason != nil {
		p.NameReason = *record.NameReason
	}
	p.KnowTimes = record.KnowCounts
	p.KnowSince = record.FirstKnownTime
	p.LastKnow = record.LastKnownTime
	// 解析 memory_points。
	if record.MemoryPoints != nil && *record.MemoryPoints != "" {
		if err := json.Unmarshal([]byte(*record.MemoryPoints), &p.MemoryPoints); err != nil {
			log.Warnf("解析人物 %s 的记忆点失败: %v", p.PersonID, err)
			p.MemoryPoints = nil
		}
	}
	// 解析 group_cardname。
	if record.GroupCardname != nil && *record.GroupCardname != "" {
		p.GroupCardnameList = parseGroupCardname(*record.GroupCardname)
	}
	return nil
}

// SyncToDatabase 同步到数据库，对应 Python 版 sync_to_database。
func (p *Person) SyncToDatabase(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.syncToDatabase(ctx)
}

// syncToDatabase 是加锁后的同步实现，调用方必须自行持有 p.mu。
func (p *Person) syncToDatabase(ctx context.Context) error {
	if !p.IsKnown {
		return nil
	}
	gdb, err := db.Get()
	if err != nil {
		return fmt.Errorf("获取数据库连接失败: %w", err)
	}
	pointsJSON := "[]"
	if len(p.MemoryPoints) > 0 {
		data, err := json.Marshal(p.MemoryPoints)
		if err != nil {
			return fmt.Errorf("序列化人物记忆点失败: %w", err)
		}
		pointsJSON = string(data)
	}
	cardnameJSON, err := dumpGroupCardname(p.GroupCardnameList)
	if err != nil {
		return err
	}
	var existing db.PersonInfo
	result := gdb.WithContext(ctx).Where("person_id = ?", p.PersonID).First(&existing)
	if result.Error == nil {
		// 更新。
		existing.IsKnown = p.IsKnown
		existing.Platform = p.Platform
		existing.UserID = p.UserID
		existing.UserNickname = p.Nickname
		personName := p.PersonName
		existing.PersonName = &personName
		nameReason := p.NameReason
		existing.NameReason = &nameReason
		existing.KnowCounts = p.KnowTimes
		// 时间字段为空时保留原值，避免把已知的首次/最近认识时间抹掉。
		if p.KnowSince != nil {
			existing.FirstKnownTime = p.KnowSince
		}
		if p.LastKnow != nil {
			existing.LastKnownTime = p.LastKnow
		}
		existing.MemoryPoints = &pointsJSON
		existing.GroupCardname = &cardnameJSON
		if err := gdb.WithContext(ctx).Save(&existing).Error; err != nil {
			return fmt.Errorf("更新用户 %s 失败: %w", p.PersonID, err)
		}
		return nil
	}
	if !db.IsNotFound(result.Error) {
		return fmt.Errorf("查询人物信息失败: %w", result.Error)
	}
	// 创建。
	personName := p.PersonName
	nameReason := p.NameReason
	record := db.PersonInfo{
		IsKnown:        p.IsKnown,
		PersonID:       p.PersonID,
		PersonName:     &personName,
		NameReason:     &nameReason,
		Platform:       p.Platform,
		UserID:         p.UserID,
		UserNickname:   p.Nickname,
		MemoryPoints:   &pointsJSON,
		GroupCardname:  &cardnameJSON,
		KnowCounts:     p.KnowTimes,
		FirstKnownTime: p.KnowSince,
		LastKnownTime:  p.LastKnow,
	}
	if err := gdb.WithContext(ctx).Create(&record).Error; err != nil {
		return fmt.Errorf("创建用户失败: %w", err)
	}
	log.Infof("已创建用户: %s", p.PersonID)
	return nil
}

// AddGroupCardname 添加或更新群昵称，对应 Python 版 add_group_nick_name。
//
// 保存失败时返回 false，并把内存状态回滚，避免出现"内存里有、库里没有"的半成品档案。
func (p *Person) AddGroupCardname(ctx context.Context, groupID, cardname string) bool {
	ok, err := p.AddGroupCardnameWithError(ctx, groupID, cardname)
	if err != nil {
		log.Errorf("更新群名片失败: %v", err)
		return false
	}
	return ok
}

// AddGroupCardnameWithError 添加或更新群昵称，并返回持久化错误。
func (p *Person) AddGroupCardnameWithError(ctx context.Context, groupID, cardname string) (bool, error) {
	if groupID == "" || cardname == "" {
		return false, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.IsKnown {
		return false, fmt.Errorf("人物 %s 尚未注册，无法保存群名片", p.PersonID)
	}
	for i := range p.GroupCardnameList {
		if p.GroupCardnameList[i].GroupID == groupID {
			old := p.GroupCardnameList[i].GroupCardname
			p.GroupCardnameList[i].GroupCardname = cardname
			if err := p.syncToDatabase(ctx); err != nil {
				p.GroupCardnameList[i].GroupCardname = old
				return false, fmt.Errorf("保存群名片失败: %w", err)
			}
			return true, nil
		}
	}
	p.GroupCardnameList = append(p.GroupCardnameList, GroupCardnameRecord{GroupID: groupID, GroupCardname: cardname})
	if err := p.syncToDatabase(ctx); err != nil {
		// 回滚内存状态，避免与数据库不一致。
		p.GroupCardnameList = p.GroupCardnameList[:len(p.GroupCardnameList)-1]
		return false, fmt.Errorf("保存群名片失败: %w", err)
	}
	return true, nil
}

// RegisterPerson 注册新用户，对应 Python 版 Person.register_person。
func RegisterPerson(ctx context.Context, platform, userID, nickname string, groupID, groupNickName string) *Person {
	if platform == "" || userID == "" || nickname == "" {
		log.Error("注册用户失败：platform、user_id 和 nickname 都是必需参数")
		return nil
	}
	personID := GetPersonID(platform, userID)
	p := NewPerson(ctx, personID)
	if p.IsKnown {
		if groupID != "" && groupNickName != "" {
			if _, err := p.AddGroupCardnameWithError(ctx, groupID, groupNickName); err != nil {
				log.Errorf("更新群名片失败: %v", err)
				return nil
			}
		}
		return p
	}
	p.PersonID = personID
	p.Platform = platform
	p.UserID = userID
	p.Nickname = nickname
	p.IsKnown = true
	p.PersonName = nickname
	p.NameReason = "用户注册时设置的昵称"
	p.KnowTimes = 1
	now := time.Now()
	p.KnowSince = &now
	p.LastKnow = &now
	p.MemoryPoints = []string{}
	p.GroupCardnameList = []GroupCardnameRecord{}
	if groupID != "" && groupNickName != "" {
		// 先在内存里组装完整档案，再一次性落库：
		// 旧实现会在最终同步之前先写一次库，一旦后续同步失败就会留下半成品记录。
		p.GroupCardnameList = append(p.GroupCardnameList, GroupCardnameRecord{GroupID: groupID, GroupCardname: groupNickName})
	}
	if err := p.SyncToDatabase(ctx); err != nil {
		log.Errorf("同步用户到数据库失败: %v", err)
		return nil
	}
	log.Infof("成功注册新用户: %s 平台: %s 昵称: %s", personID, platform, nickname)
	return p
}

// IsPersonKnown 判断是否已认识，对应 Python 版 is_person_known。
func IsPersonKnown(ctx context.Context, personID string) bool {
	gdb, err := db.Get()
	if err != nil {
		return false
	}
	var record db.PersonInfo
	result := gdb.WithContext(ctx).Where("person_id = ?", personID).First(&record)
	if result.Error != nil {
		return false
	}
	return record.IsKnown
}

// GetPersonIDByName 根据用户名获取 person_id，对应 Python 版 get_person_id_by_person_name。
func GetPersonIDByName(ctx context.Context, personName string) string {
	gdb, err := db.Get()
	if err != nil {
		return ""
	}
	var ids []string
	if err := gdb.WithContext(ctx).Model(&db.PersonInfo{}).Where("person_name = ?", personName).Limit(2).Pluck("person_id", &ids).Error; err != nil {
		// 查询失败不能与"没有匹配的人"混为一谈，这里至少要留下日志。
		log.Warnf("按名称查询人物失败: %v", err)
		return ""
	}
	if len(ids) == 1 {
		return ids[0]
	}
	return ""
}

// CalculateStringSimilarity 计算字符串相似度，对应 Python 版 calculate_string_similarity。
func CalculateStringSimilarity(s1, s2 string) float64 {
	if s1 == s2 {
		return 1.0
	}
	if s1 == "" || s2 == "" {
		return 0.0
	}
	distance := LevenshteinDistance(s1, s2)
	maxLen := len([]rune(s1))
	if len([]rune(s2)) > maxLen {
		maxLen = len([]rune(s2))
	}
	if maxLen == 0 {
		return 0
	}
	return 1 - float64(distance)/float64(maxLen)
}

// LevenshteinDistance 计算编辑距离，对应 Python 版 levenshtein_distance。
func LevenshteinDistance(s1, s2 string) int {
	r1 := []rune(s1)
	r2 := []rune(s2)
	if len(r1) < len(r2) {
		r1, r2 = r2, r1
	}
	if len(r2) == 0 {
		return len(r1)
	}
	previous := make([]int, len(r2)+1)
	for i := range previous {
		previous[i] = i
	}
	for i, c1 := range r1 {
		current := make([]int, len(r2)+1)
		current[0] = i + 1
		for j, c2 := range r2 {
			insert := previous[j+1] + 1
			delete := current[j] + 1
			substitute := previous[j]
			if c1 != c2 {
				substitute++
			}
			current[j+1] = min3(insert, delete, substitute)
		}
		previous = current
	}
	return previous[len(r2)]
}

// parseGroupCardname 解析群名片 JSON。
func parseGroupCardname(raw string) []GroupCardnameRecord {
	var records []GroupCardnameRecord
	if err := json.Unmarshal([]byte(raw), &records); err != nil {
		log.Warnf("解析群名片失败: %v", err)
		return nil
	}
	return records
}

// dumpGroupCardname 序列化群名片列表。
func dumpGroupCardname(records []GroupCardnameRecord) (string, error) {
	if len(records) == 0 {
		return "[]", nil
	}
	data, err := json.Marshal(records)
	if err != nil {
		return "", fmt.Errorf("序列化群名片失败: %w", err)
	}
	return string(data), nil
}

func min3(a, b, c int) int {
	if b < a {
		a = b
	}
	if c < a {
		a = c
	}
	return a
}
