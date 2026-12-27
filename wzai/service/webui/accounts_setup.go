package webui

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"gorm.io/gorm"

	"github.com/wzai/wzai/internal/accounts"
	dbmodel "github.com/wzai/wzai/internal/db"
)

// EnableAuthDB turns on bearer auth backed by the deployment database. It
// ensures baseline account rows, migrates a legacy users.json (if present) so
// existing credentials keep working, and returns true when this is a fresh
// install with no real accounts yet.
func (s *Service) EnableAuthDB(gdb *gorm.DB, dataDir, keyDir string) (bool, error) {
	if gdb == nil {
		return false, errors.New("webui: nil database")
	}
	if keyDir == "" && dataDir != "" {
		keyDir = filepath.Dir(filepath.Clean(dataDir))
	}
	before, err := countRealAccounts(gdb)
	if err != nil {
		return false, err
	}
	svc, err := accounts.New(gdb, keyDir)
	if err != nil {
		return false, err
	}
	fileExists := false
	imported := 0
	if dataDir != "" {
		legacyPath := filepath.Join(dataDir, "users.json")
		if _, statErr := os.Stat(legacyPath); statErr == nil {
			fileExists = true
			n, merr := migrateLegacyUsersJSON(svc, legacyPath)
			if merr != nil {
				return false, merr
			}
			imported = n
			if imported > 0 {
				svc.TouchLegacyImport(0, imported, legacyPath)
			}
		}
	}
	s.accounts = svc
	s.users = newDBUserManager(svc)
	s.dataDir = dataDir
	return !fileExists && before == 0 && imported == 0, nil
}

func countRealAccounts(gdb *gorm.DB) (int64, error) {
	var count int64
	err := gdb.Model(&dbmodel.User{}).
		Where("password_hash <> '' OR username <> ?", "root").
		Count(&count).Error
	return count, err
}

// migrateLegacyUsersJSON imports users, groups and social bindings from the
// old users.json file into the DB without clobbering existing accounts.
func migrateLegacyUsersJSON(svc *accounts.Service, path string) (int, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	var file usersFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return 0, err
	}
	for name, g := range file.Groups {
		if g == nil || name == "" {
			continue
		}
		if _, err := svc.UpsertGroup(name, g.Perms, g.Rotation); err != nil {
			return 0, err
		}
	}
	imported := 0
	for name, u := range file.Users {
		if u == nil || name == "" {
			continue
		}
		group := u.Group
		if group == "" {
			group = "viewer"
		}
		isRoot := name == "root"
		row, err := svc.ImportUser(name, u.PasswordHash, name, group, isRoot)
		if err != nil {
			return imported, err
		}
		imported++
		for _, b := range u.Bindings {
			if b.Adapter == "" || b.UserID == "" {
				continue
			}
			_, _ = svc.BindIMIdentity(row.ID, b.Adapter, b.UserID, b.Nickname)
		}
	}
	return imported, nil
}
