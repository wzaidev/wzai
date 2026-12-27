package accounts

import (
	"errors"
	"strings"

	"gorm.io/gorm"

	"github.com/maibot/maibot/internal/db"
)

// PeekToken returns token metadata without consuming it. It is used by the
// redeem endpoint to dispatch on purpose before redeeming.
func (s *Service) PeekToken(raw string) (*db.OneTimeToken, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, ErrTokenInvalid
	}
	var row db.OneTimeToken
	if err := s.db.Where("token_hash = ?", hashToken(raw)).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrTokenInvalid
		}
		return nil, err
	}
	if row.UsedAt != nil {
		return nil, ErrTokenUsed
	}
	if strings.TrimSpace(row.Payload) == "" {
		row.Payload = "{}"
	}
	return &row, nil
}

// SetUserRoot promotes or demotes a root account (root actor only). The last
// remaining root cannot be demoted.
func (s *Service) SetUserRoot(userID uint, isRoot bool, actor *db.User) (*db.User, error) {
	if actor == nil || !actor.IsRoot {
		return nil, ErrForbidden
	}
	u, err := s.GetUserByID(userID)
	if err != nil {
		return nil, err
	}
	if !isRoot && u.IsRoot {
		var count int64
		if err := s.db.Model(&db.User{}).Where("is_root = ? AND id <> ?", true, u.ID).Count(&count).Error; err != nil {
			return nil, err
		}
		if count == 0 {
			return nil, ErrRootImmutable
		}
	}
	updates := map[string]any{"is_root": isRoot}
	if isRoot {
		updates["group_name"] = "super"
		updates["disabled"] = false
		updates["status"] = StatusActive
	}
	if err := s.db.Model(u).Updates(updates).Error; err != nil {
		return nil, err
	}
	return s.GetUserByID(userID)
}

// ListAuditLogsScoped returns audit rows visible to a non-root actor: rows
// they performed, plus rows for agents they own/administer.
func (s *Service) ListAuditLogsScoped(actorID uint, agentIDs []uint, f AuditFilter) ([]db.AuditLog, error) {
	limit := f.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	if f.Offset < 0 {
		f.Offset = 0
	}
	q := s.db.Model(&db.AuditLog{})
	if f.AgentID != 0 {
		q = q.Where("agent_id = ?", f.AgentID)
	}
	if f.ActorID != 0 {
		q = q.Where("actor_id = ?", f.ActorID)
	}
	if f.Action != "" {
		q = q.Where("action = ?", f.Action)
	}
	if len(agentIDs) > 0 {
		q = q.Where("actor_id = ? OR agent_id IN ?", actorID, agentIDs)
	} else {
		q = q.Where("actor_id = ?", actorID)
	}
	var out []db.AuditLog
	err := q.Order("id DESC").Limit(limit).Offset(f.Offset).Find(&out).Error
	return out, err
}
