// Package replydedup 提供跨进程/跨重启的回复去重持久层。
//
// 语义与 replyer 保持一致：
//   - Reserve 原子占位，成功后记录“已尝试”；
//   - definite 投递失败由调用方 Release，允许稍后重发；
//   - ambiguous 投递失败保留记录，防止重复送达；
//   - 记录有界，淘汰最老键，避免长期运行时无界增长。
//
// 这个包只依赖数据库与共享词汇，不依赖 replyer，避免形成策略反向耦合。
package replydedup

import (
	"context"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/maibot/maibot/internal/db"
)

// MaxKeys 是持久去重记录上限，与 replyer 内存 FIFO 的量级一致。
const MaxKeys = 1024

// Store 是 gorm 实现的持久化去重存储。
type Store struct {
	gdb   *gorm.DB
	limit int
	now   func() time.Time
}

// New 使用默认有界容量创建存储。
func New(gdb *gorm.DB) *Store {
	if gdb == nil {
		return nil
	}
	return &Store{gdb: gdb, limit: MaxKeys, now: time.Now}
}

// NewWithLimit 供测试注入容量与容量上限；limit<=0 回退默认值。
func NewWithLimit(gdb *gorm.DB, limit int) *Store {
	if gdb == nil {
		return nil
	}
	if limit <= 0 {
		limit = MaxKeys
	}
	return &Store{gdb: gdb, limit: limit, now: time.Now}
}

// newTestStore 供本包测试建立隔离数据库。
// （实现移至测试文件，避免生产包依赖测试库。）

// Reserve 原子占位一个去重键；返回 false 表示已被其他进程占位。
//
// 数据库错误不会伪装成“未占位”或“已占位”，由调用方 fail closed。
func (s *Store) Reserve(ctx context.Context, sessionID, key string) (bool, error) {
	if s == nil || s.gdb == nil {
		return false, fmt.Errorf("回复去重存储未初始化")
	}
	if key == "" {
		// 无键时不持久化，也不断言重复；与既有“宁可多回，不可漏回”一致。
		return true, nil
	}
	record := db.ReplyDedupKey{
		SessionID: sessionID,
		DedupKey:  key,
		CreatedAt: s.now().UTC(),
	}
	result := s.gdb.WithContext(ctx).
		Clauses(clause.OnConflict{DoNothing: true}).
		Create(&record)
	if result.Error != nil {
		return false, fmt.Errorf("写入回复去重键失败: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return false, nil
	}
	if err := s.prune(ctx); err != nil {
		return false, fmt.Errorf("淘汰回复去重键失败: %w", err)
	}
	return true, nil
}

// Release 删除 definite 失败后的去重键，恢复“可安全重发”。
func (s *Store) Release(ctx context.Context, sessionID, key string) error {
	if s == nil || s.gdb == nil {
		return fmt.Errorf("回复去重存储未初始化")
	}
	if key == "" {
		return nil
	}
	if err := s.gdb.WithContext(ctx).
		Where("session_id = ? AND dedup_key = ?", sessionID, key).
		Delete(&db.ReplyDedupKey{}).Error; err != nil {
		return fmt.Errorf("删除回复去重键失败: %w", err)
	}
	return nil
}

// ForgetSession 清空一个会话的持久化去重键。
func (s *Store) ForgetSession(ctx context.Context, sessionID string) error {
	if s == nil || s.gdb == nil {
		return fmt.Errorf("回复去重存储未初始化")
	}
	if sessionID == "" {
		return nil
	}
	if err := s.gdb.WithContext(ctx).
		Where("session_id = ?", sessionID).
		Delete(&db.ReplyDedupKey{}).Error; err != nil {
		return fmt.Errorf("清空会话回复去重键失败: %w", err)
	}
	return nil
}

// Reset 清空全部持久化去重键（测试/显式重启用）。
func (s *Store) Reset(ctx context.Context) error {
	if s == nil || s.gdb == nil {
		return fmt.Errorf("回复去重存储未初始化")
	}
	if err := s.gdb.WithContext(ctx).
		Where("1 = 1").
		Delete(&db.ReplyDedupKey{}).Error; err != nil {
		return fmt.Errorf("清空回复去重键失败: %w", err)
	}
	return nil
}

// Count 返回当前持久化键数（观测与测试用）。
func (s *Store) Count(ctx context.Context) (int64, error) {
	if s == nil || s.gdb == nil {
		return 0, fmt.Errorf("回复去重存储未初始化")
	}
	var count int64
	if err := s.gdb.WithContext(ctx).
		Model(&db.ReplyDedupKey{}).Count(&count).Error; err != nil {
		return 0, fmt.Errorf("统计回复去重键失败: %w", err)
	}
	return count, nil
}

// prune 淘汰最老记录。limit 是硬上限；超限时精确删除超出部分。
func (s *Store) prune(ctx context.Context) error {
	var count int64
	if err := s.gdb.WithContext(ctx).
		Model(&db.ReplyDedupKey{}).Count(&count).Error; err != nil {
		return fmt.Errorf("统计回复去重键失败: %w", err)
	}
	if count <= int64(s.limit) {
		return nil
	}
	excess := count - int64(s.limit)
	// 先按 created_at 再按 id 破平：同一秒插入时也不留下随机残留。
	if err := s.gdb.WithContext(ctx).
		Where("id IN (?)", s.gdb.Model(&db.ReplyDedupKey{}).
			Select("id").
			Order("created_at ASC, id ASC").
			Limit(int(excess))).
		Delete(&db.ReplyDedupKey{}).Error; err != nil {
		return fmt.Errorf("删除最老回复去重键失败: %w", err)
	}
	return nil
}
