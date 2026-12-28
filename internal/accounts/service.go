// Package accounts implements local deployment accounts, multi-agent
// ownership/membership, IM identity binding, group overrides, SSH sandbox
// targets, audit logging and one-time tokens on top of the internal/db store.
package accounts

import (
	"encoding/json"
	"errors"
	"strings"
	"sync"

	"gorm.io/gorm"

	secretcrypto "github.com/maibot/maibot/internal/crypto"
	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/paths"
)

// Sentinel errors returned by the account service.
var (
	ErrNotFound          = errors.New("not found")
	ErrForbidden         = errors.New("forbidden")
	ErrUnauthorized      = errors.New("unauthorized")
	ErrInvalidInput      = errors.New("invalid input")
	ErrUserExists        = errors.New("user already exists")
	ErrUserNotFound      = errors.New("user not found")
	ErrBadCredentials    = errors.New("invalid credentials")
	ErrUserDisabled      = errors.New("user is disabled")
	ErrUserPending       = errors.New("user is pending approval")
	ErrGroupNotFound     = errors.New("group not found")
	ErrGroupExists       = errors.New("group already exists")
	ErrGroupInUse        = errors.New("group has members")
	ErrRootImmutable     = errors.New("root cannot be deleted or demoted")
	ErrRegistrationMode  = errors.New("registration mode is closed")
	ErrInviteInvalid     = errors.New("invite code invalid or revoked")
	ErrInviteExhausted   = errors.New("invite code exhausted or expired")
	ErrTokenInvalid      = errors.New("token invalid")
	ErrTokenUsed         = errors.New("token already used")
	ErrTokenExpired      = errors.New("token expired")
	ErrIdentityBound     = errors.New("im identity already bound to another user")
	ErrBotBound          = errors.New("bot account already bound to another agent")
	ErrMemberExists      = errors.New("agent member already exists")
	ErrLastOwner         = errors.New("agent must keep at least one owner")
	ErrSandboxExists     = errors.New("sandbox target already exists")
	ErrQuotaExceeded     = errors.New("quota exceeded")
	ErrSecretUnavailable = errors.New("secret key unavailable")
)

// Service is the DB-backed account & agent control-plane service.
type Service struct {
	db     *gorm.DB
	keyDir string

	mu  sync.Mutex
	box *secretcrypto.Box

	groupCacheMu sync.RWMutex
	groupCache   map[string]*groupSettingCacheEntry
}

// New creates a Service and ensures baseline rows (default groups, default
// registration settings, an initial passwordless root account if no root
// exists yet).
func New(gdb *gorm.DB, keyDir string) (*Service, error) {
	if gdb == nil {
		return nil, errors.New("accounts: nil database")
	}
	if strings.TrimSpace(keyDir) == "" {
		keyDir = paths.Data()
	}
	s := &Service{db: gdb, keyDir: keyDir}
	if err := s.ensureDefaults(); err != nil {
		return nil, err
	}
	return s, nil
}

// DB returns the underlying database handle.
func (s *Service) DB() *gorm.DB { return s.db }

// KeyDir returns the directory holding the generated master key file.
func (s *Service) KeyDir() string { return s.keyDir }

// Box lazily loads the AES-GCM master key (env var or generated key file).
func (s *Service) Box() (*secretcrypto.Box, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.box != nil {
		return s.box, nil
	}
	key, err := secretcrypto.LoadKey(s.keyDir)
	if err != nil {
		return nil, err
	}
	box, err := secretcrypto.NewBox(key)
	if err != nil {
		return nil, err
	}
	s.box = box
	return box, nil
}

func (s *Service) encrypt(plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	box, err := s.Box()
	if err != nil {
		return "", err
	}
	return box.Encrypt(plain)
}

func (s *Service) decrypt(stored string) (string, error) {
	if stored == "" {
		return "", nil
	}
	box, err := s.Box()
	if err != nil {
		return "", err
	}
	return box.Decrypt(stored)
}

// DefaultGroups mirrors the webui built-in permission groups.
func DefaultGroups() map[string]db.UserGroup {
	return map[string]db.UserGroup{
		"super":  {Name: "super", Perms: `["*"]`, BuiltIn: true},
		"op":     {Name: "op", Perms: `["overview","plugins","config","cache","files","logs","adapters","ai","framework","bus"]`, BuiltIn: true},
		"viewer": {Name: "viewer", Perms: `["overview","logs"]`, BuiltIn: true},
	}
}

func (s *Service) ensureDefaults() error {
	for name, g := range DefaultGroups() {
		var existing db.UserGroup
		err := s.db.Where("name = ?", name).First(&existing).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			if cerr := s.db.Create(&g).Error; cerr != nil {
				return cerr
			}
		} else if err != nil {
			return err
		}
	}
	var reg db.RegistrationSetting
	err := s.db.Order("id ASC").First(&reg).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		reg = db.RegistrationSetting{Mode: ModeClosed, DefaultGroup: "viewer", IMDefaultGroup: "viewer"}
		if cerr := s.db.Create(&reg).Error; cerr != nil {
			return cerr
		}
	} else if err != nil {
		return err
	}
	var rootCount int64
	if err := s.db.Model(&db.User{}).Where("is_root = ?", true).Count(&rootCount).Error; err != nil {
		return err
	}
	if rootCount == 0 {
		var byName db.User
		err := s.db.Where("username = ?", "root").First(&byName).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			root := db.User{Username: "root", DisplayName: "root", GroupName: "super", IsRoot: true, Status: StatusActive}
			if cerr := s.db.Create(&root).Error; cerr != nil {
				return cerr
			}
		} else if err != nil {
			return err
		} else if !byName.IsRoot {
			if uerr := s.db.Model(&byName).Updates(map[string]any{"is_root": true, "group_name": "super"}).Error; uerr != nil {
				return uerr
			}
		}
	}
	return nil
}

// sanitizeDetail recursively redacts sensitive keys before persisting an
// audit detail blob.
func sanitizeDetail(detail any) string {
	if detail == nil {
		return ""
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		return ""
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return ""
	}
	clean := redactValue(v)
	out, err := json.Marshal(clean)
	if err != nil {
		return ""
	}
	return string(out)
}

func isSensitiveKey(key string) bool {
	k := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(key, "-", "_"), " ", "_"))
	switch k {
	case "password", "passwd", "secret", "token", "api_key", "apikey", "private_key", "privatekey",
		"password_hash", "password_enc", "private_key_enc", "model_api_key", "model_api_key_enc",
		"authorization", "credential", "credentials", "access_token", "refresh_token", "raw_token":
		return true
	}
	for _, part := range []string{"password", "secret", "private_key", "api_key", "apikey", "token"} {
		if strings.Contains(k, part) {
			return true
		}
	}
	return false
}

func sensitiveConfigKey(key string) bool {
	k := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(key, "-", "_"), " ", "_"))
	switch k {
	case "api_key", "apikey", "token", "secret", "password", "private_key", "privatekey",
		"access_token", "client_secret", "webhook_secret", "ssh_private_key":
		return true
	}
	for _, part := range []string{"password", "secret", "private_key", "api_key", "apikey", "access_token"} {
		if strings.Contains(k, part) {
			return true
		}
	}
	return false
}

func redactValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			if isSensitiveKey(k) {
				if val == nil || val == "" {
					out[k] = val
				} else {
					out[k] = secretcrypto.Mask
				}
				continue
			}
			out[k] = redactValue(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = redactValue(val)
		}
		return out
	default:
		return v
	}
}
