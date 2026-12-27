package accounts

import (
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/maibot/maibot/internal/db"
)

// ImportUser imports a legacy account row preserving its existing password
// digest. It is used by the webui users.json migration so existing root and
// user passwords keep working against the database backend.
func (s *Service) ImportUser(username, passwordHash, displayName, group string, isRoot bool) (*db.User, error) {
	username = strings.TrimSpace(username)
	if username == "" {
		return nil, ErrInvalidInput
	}
	if group == "" {
		group = "viewer"
	}
	var g db.UserGroup
	if err := s.db.Where("name = ?", group).First(&g).Error; errors.Is(err, gorm.ErrRecordNotFound) {
		row := db.UserGroup{Name: group, Perms: encodePerms([]string{})}
		if cerr := s.db.Create(&row).Error; cerr != nil {
			return nil, cerr
		}
	} else if err != nil {
		return nil, err
	}
	var existing db.User
	err := s.db.Where("username = ?", username).First(&existing).Error
	if err == nil {
		// Preserve the legacy digest only when the DB account has none yet
		// (e.g. the auto-created passwordless root).
		if existing.PasswordHash == "" && passwordHash != "" {
			updates := map[string]any{"password_hash": passwordHash}
			if isRoot {
				updates["is_root"] = true
				updates["group_name"] = "super"
			}
			if uerr := s.db.Model(&existing).Updates(updates).Error; uerr != nil {
				return nil, uerr
			}
			return s.GetUserByID(existing.ID)
		}
		return &existing, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	if displayName == "" {
		displayName = username
	}
	row := db.User{
		Username: username, DisplayName: displayName, PasswordHash: passwordHash,
		GroupName: group, IsRoot: isRoot, Status: StatusActive,
	}
	if isRoot {
		row.GroupName = "super"
	}
	if cerr := s.db.Create(&row).Error; cerr != nil {
		return nil, cerr
	}
	return &row, nil
}

// TouchLegacyImport records an audit entry for a users.json migration.
func (s *Service) TouchLegacyImport(actorID uint, imported int, path string) {
	s.Audit(AuditEntry{
		ActorID: actorID, ActorName: "system", Action: "legacy.users_import",
		TargetType: "users_file", TargetID: path,
		Detail: map[string]any{"imported": imported, "at": time.Now().UTC().Format(time.RFC3339)},
	})
}
