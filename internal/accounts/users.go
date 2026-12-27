package accounts

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"
	"gorm.io/gorm"

	"github.com/maibot/maibot/internal/db"
)

// Account statuses.
const (
	StatusActive   = "active"
	StatusPending  = "pending"
	StatusRejected = "rejected"
)

// Registration modes.
const (
	ModeClosed = "closed"
	ModeInvite = "invite"
	ModeOpen   = "open"
	ModeIMAuto = "im_auto"
)

// One-time token purposes.
const (
	PurposeIMLogin      = "im_login"
	PurposeGroupAdmin   = "group_admin"
	PurposeLinkIdentity = "link_identity"
	PurposeRevealSecret = "reveal_secret"
	PurposeBotRegister  = "bot_register"
	PurposeAgentInvite  = "agent_invite"
)

// Session TTLs, matching the legacy webui user manager.
const (
	RotationTTL = 5 * time.Minute
	FixedTTL    = 7 * 24 * time.Hour
)

// Password hashing parameters (argon2id), identical to the legacy webui format
// "$argon2id$v=19$m=<mem>,t=<time>,p=<par>$<salt>$<hash>".
const (
	argon2Time    = 1
	argon2Memory  = 64 * 1024
	argon2Threads = 4
	argon2KeyLen  = 32
	argon2SaltLen = 16
	argon2Prefix  = "$argon2id$"
)

// HashPassword creates an argon2id digest with a random salt.
func HashPassword(password string) (string, error) {
	salt := make([]byte, argon2SaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argon2.IDKey([]byte(password), salt, argon2Time, argon2Memory, argon2Threads, argon2KeyLen)
	return fmt.Sprintf("%sv=19$m=%d,t=%d,p=%d$%s$%s",
		argon2Prefix, argon2Memory, argon2Time, argon2Threads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key),
	), nil
}

// VerifyPassword checks a password against an argon2id digest.
func VerifyPassword(password, stored string) bool {
	if !strings.HasPrefix(stored, argon2Prefix) {
		return false
	}
	parts := strings.Split(stored, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return false
	}
	var mem, tm uint32
	var threads uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &mem, &tm, &threads); err != nil {
		return false
	}
	if mem < 8*1024 || mem > 256*1024 || tm < 1 || tm > 10 || threads < 1 || threads > 16 {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil {
		return false
	}
	got := argon2.IDKey([]byte(password), salt, tm, mem, threads, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// NeedsRehash reports whether a stored digest predates argon2id.
func NeedsRehash(stored string) bool {
	return stored != "" && !strings.HasPrefix(stored, argon2Prefix)
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func hashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// ---------------------------------------------------------------------------
// audit
// ---------------------------------------------------------------------------

// AuditEntry describes one audit log row. Detail is sanitized before storage.
type AuditEntry struct {
	ActorID    uint
	ActorName  string
	AgentID    uint
	Action     string
	TargetType string
	TargetID   string
	Detail     any
	IP         string
}

// Audit persists a sanitized audit log entry. Failures are ignored so a
// logging problem never breaks the primary operation.
func (s *Service) Audit(e AuditEntry) {
	if strings.TrimSpace(e.Action) == "" {
		return
	}
	row := db.AuditLog{
		ActorID:    e.ActorID,
		ActorName:  e.ActorName,
		AgentID:    e.AgentID,
		Action:     e.Action,
		TargetType: e.TargetType,
		TargetID:   e.TargetID,
		Detail:     sanitizeDetail(e.Detail),
		IP:         e.IP,
		CreatedAt:  time.Now(),
	}
	_ = s.db.Create(&row).Error
}

// AuditFilter filters ListAuditLogs results.
type AuditFilter struct {
	AgentID uint
	ActorID uint
	Action  string
	Limit   int
	Offset  int
}

// ListAuditLogs returns audit rows newest first.
func (s *Service) ListAuditLogs(f AuditFilter) ([]db.AuditLog, error) {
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
	limit := f.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	if f.Offset < 0 {
		f.Offset = 0
	}
	var out []db.AuditLog
	err := q.Order("id DESC").Limit(limit).Offset(f.Offset).Find(&out).Error
	return out, err
}

// ---------------------------------------------------------------------------
// groups
// ---------------------------------------------------------------------------

func decodePerms(raw string) []string {
	var perms []string
	if raw == "" {
		return []string{}
	}
	if err := json.Unmarshal([]byte(raw), &perms); err != nil {
		return []string{}
	}
	return perms
}

func encodePerms(perms []string) string {
	if perms == nil {
		perms = []string{}
	}
	b, _ := json.Marshal(perms)
	return string(b)
}

// GroupView is the public view of a permission group.
type GroupView struct {
	Name     string   `json:"name"`
	Perms    []string `json:"perms"`
	BuiltIn  bool     `json:"builtIn"`
	Rotation bool     `json:"rotation"`
}

// ListGroups lists all permission groups.
func (s *Service) ListGroups() ([]GroupView, error) {
	var rows []db.UserGroup
	if err := s.db.Order("name ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]GroupView, 0, len(rows))
	for _, g := range rows {
		out = append(out, GroupView{Name: g.Name, Perms: decodePerms(g.Perms), BuiltIn: g.BuiltIn, Rotation: g.Rotation})
	}
	return out, nil
}

// UpsertGroup creates or updates a permission group.
func (s *Service) UpsertGroup(name string, perms []string, rotation bool) (*GroupView, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("%w: group name required", ErrInvalidInput)
	}
	var g db.UserGroup
	err := s.db.Where("name = ?", name).First(&g).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		g = db.UserGroup{Name: name, Perms: encodePerms(perms), Rotation: rotation}
		if cerr := s.db.Create(&g).Error; cerr != nil {
			return nil, cerr
		}
	} else if err != nil {
		return nil, err
	} else {
		g.Perms = encodePerms(perms)
		g.Rotation = rotation
		if uerr := s.db.Save(&g).Error; uerr != nil {
			return nil, uerr
		}
	}
	return &GroupView{Name: g.Name, Perms: decodePerms(g.Perms), BuiltIn: g.BuiltIn, Rotation: g.Rotation}, nil
}

// DeleteGroup removes a custom, unused group.
func (s *Service) DeleteGroup(name string) error {
	var g db.UserGroup
	if err := s.db.Where("name = ?", name).First(&g).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrGroupNotFound
		}
		return err
	}
	if g.BuiltIn {
		return errors.New("built-in group cannot be deleted")
	}
	var count int64
	if err := s.db.Model(&db.User{}).Where("group_name = ?", name).Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return ErrGroupInUse
	}
	return s.db.Delete(&g).Error
}

// PermsForUser resolves a username's effective permissions.
func (s *Service) PermsForUser(username string) []string {
	var u db.User
	if err := s.db.Where("username = ?", username).First(&u).Error; err != nil {
		return nil
	}
	var g db.UserGroup
	if err := s.db.Where("name = ?", u.GroupName).First(&g).Error; err != nil {
		return nil
	}
	return decodePerms(g.Perms)
}

// RotationForUser reports whether a username's sessions auto-expire quickly.
func (s *Service) RotationForUser(username string) bool {
	var u db.User
	if err := s.db.Where("username = ?", username).First(&u).Error; err != nil {
		return false
	}
	var g db.UserGroup
	if err := s.db.Where("name = ?", u.GroupName).First(&g).Error; err != nil {
		return false
	}
	return g.Rotation
}

// ---------------------------------------------------------------------------
// users
// ---------------------------------------------------------------------------

// CreateUser creates an active local account.
func (s *Service) CreateUser(username, password, group string) (*db.User, error) {
	return s.createUser(username, password, group, false, StatusActive)
}

func (s *Service) createUser(username, password, group string, isRoot bool, status string) (*db.User, error) {
	username = strings.TrimSpace(username)
	if username == "" {
		return nil, fmt.Errorf("%w: username required", ErrInvalidInput)
	}
	if group == "" {
		group = "viewer"
	}
	var existing db.User
	err := s.db.Where("username = ?", username).First(&existing).Error
	if err == nil {
		return nil, ErrUserExists
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	var g db.UserGroup
	if err := s.db.Where("name = ?", group).First(&g).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrGroupNotFound
		}
		return nil, err
	}
	hash := ""
	if password != "" {
		var herr error
		hash, herr = HashPassword(password)
		if herr != nil {
			return nil, herr
		}
	}
	if status == "" {
		status = StatusActive
	}
	u := &db.User{
		Username: username, DisplayName: username, PasswordHash: hash,
		GroupName: group, IsRoot: isRoot, Status: status,
	}
	if err := s.db.Create(u).Error; err != nil {
		return nil, err
	}
	return u, nil
}

// SetPassword updates a username's password (empty clears it).
func (s *Service) SetPassword(username, password string) error {
	var u db.User
	if err := s.db.Where("username = ?", username).First(&u).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrUserNotFound
		}
		return err
	}
	return s.setPasswordModel(&u, password)
}

func (s *Service) setPasswordModel(u *db.User, password string) error {
	hash := ""
	if password != "" {
		var err error
		hash, err = HashPassword(password)
		if err != nil {
			return err
		}
	}
	return s.db.Model(u).Updates(map[string]any{"password_hash": hash}).Error
}

// DeleteUser removes a non-root account and its sessions, memberships and IM
// identities. An account that still owns agents cannot be deleted.
func (s *Service) DeleteUser(username string) error {
	var u db.User
	if err := s.db.Where("username = ?", username).First(&u).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrUserNotFound
		}
		return err
	}
	if u.IsRoot {
		return ErrRootImmutable
	}
	var owned int64
	if err := s.db.Model(&db.Agent{}).Where("owner_user_id = ?", u.ID).Count(&owned).Error; err != nil {
		return err
	}
	if owned > 0 {
		return fmt.Errorf("%w: user still owns agents", ErrForbidden)
	}
	return s.deleteUserModel(&u)
}

func (s *Service) deleteUserModel(u *db.User) error {
	if u.IsRoot {
		return ErrRootImmutable
	}
	return s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("username = ?", u.Username).Delete(&db.UserSession{}).Error; err != nil {
			return err
		}
		if err := tx.Where("user_id = ?", u.ID).Delete(&db.AgentMember{}).Error; err != nil {
			return err
		}
		if err := tx.Where("user_id = ?", u.ID).Delete(&db.IMIdentity{}).Error; err != nil {
			return err
		}
		return tx.Delete(u).Error
	})
}

// SetUserGroup changes a non-root user's permission group.
func (s *Service) SetUserGroup(username, group string) error {
	var u db.User
	if err := s.db.Where("username = ?", username).First(&u).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrUserNotFound
		}
		return err
	}
	if u.IsRoot {
		return ErrRootImmutable
	}
	var g db.UserGroup
	if err := s.db.Where("name = ?", group).First(&g).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrGroupNotFound
		}
		return err
	}
	return s.db.Model(&u).Update("group_name", group).Error
}

// ListUsers returns all accounts (with password hashes cleared in copies).
func (s *Service) ListUsers() ([]db.User, error) {
	var out []db.User
	if err := s.db.Order("id ASC").Find(&out).Error; err != nil {
		return nil, err
	}
	for i := range out {
		out[i].PasswordHash = ""
	}
	return out, nil
}

// GetUserByUsername returns a full user record.
func (s *Service) GetUserByUsername(username string) (*db.User, error) {
	var u db.User
	if err := s.db.Where("username = ?", username).First(&u).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrUserNotFound
		}
		return nil, err
	}
	return &u, nil
}

// GetUserByID returns a full user record by numeric id.
func (s *Service) GetUserByID(id uint) (*db.User, error) {
	var u db.User
	if err := s.db.First(&u, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrUserNotFound
		}
		return nil, err
	}
	return &u, nil
}

// FindUser resolves a user by numeric id or username.
func (s *Service) FindUser(ref string) (*db.User, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, ErrUserNotFound
	}
	if id, err := strconv.ParseUint(ref, 10, 64); err == nil {
		if u, err := s.GetUserByID(uint(id)); err == nil {
			return u, nil
		}
	}
	return s.GetUserByUsername(ref)
}

// RootUser returns the primary root account ("root" preferred).
func (s *Service) RootUser() (*db.User, error) {
	var u db.User
	err := s.db.Where("is_root = ?", true).Order("id ASC").First(&u).Error
	if err != nil {
		return nil, ErrUserNotFound
	}
	return &u, nil
}

// RootNeedsPassword reports whether root still has no password configured.
func (s *Service) RootNeedsPassword() bool {
	u, err := s.RootUser()
	if err != nil {
		return true
	}
	return u.PasswordHash == ""
}

// BootstrapRoot creates or updates root account credentials. Existing root
// accounts keep their identity; the target username is promoted to root.
func (s *Service) BootstrapRoot(username, password string) (*db.User, error) {
	username = strings.TrimSpace(username)
	if username == "" {
		return nil, fmt.Errorf("%w: username required", ErrInvalidInput)
	}
	if password == "" {
		return nil, fmt.Errorf("%w: password required", ErrInvalidInput)
	}
	hash, err := HashPassword(password)
	if err != nil {
		return nil, err
	}
	var u db.User
	err = s.db.Where("username = ?", username).First(&u).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		u = db.User{
			Username: username, DisplayName: username, GroupName: "super",
			IsRoot: true, Status: StatusActive, PasswordHash: hash,
		}
		if cerr := s.db.Create(&u).Error; cerr != nil {
			return nil, cerr
		}
	} else if err != nil {
		return nil, err
	} else {
		// Make sure super group exists.
		var g db.UserGroup
		if gerr := s.db.Where("name = ?", "super").First(&g).Error; gerr != nil {
			return nil, gerr
		}
		if uerr := s.db.Model(&u).Updates(map[string]any{
			"password_hash": hash, "is_root": true, "group_name": "super",
			"disabled": false, "status": StatusActive,
		}).Error; uerr != nil {
			return nil, uerr
		}
		if rerr := s.db.First(&u, u.ID).Error; rerr != nil {
			return nil, rerr
		}
	}
	s.Audit(AuditEntry{ActorID: u.ID, ActorName: u.Username, Action: "auth.bootstrap_root", TargetType: "user", TargetID: formatID(u.ID), Detail: map[string]any{"username": username}})
	return &u, nil
}

// VerifyUserPassword checks the given password against the user's digest.
func (s *Service) VerifyUserPassword(user *db.User, password string) bool {
	if user == nil || password == "" {
		return false
	}
	var fresh db.User
	if err := s.db.First(&fresh, user.ID).Error; err != nil {
		return false
	}
	return fresh.PasswordHash != "" && VerifyPassword(password, fresh.PasswordHash)
}

// SetUserDisabled enables or disables an account (root is immutable).
func (s *Service) SetUserDisabled(userID uint, disabled bool) (*db.User, error) {
	u, err := s.GetUserByID(userID)
	if err != nil {
		return nil, err
	}
	if u.IsRoot && disabled {
		return nil, ErrRootImmutable
	}
	if err := s.db.Model(u).Update("disabled", disabled).Error; err != nil {
		return nil, err
	}
	if disabled {
		_ = s.db.Model(&db.UserSession{}).Where("username = ? AND revoked_at IS NULL", u.Username).Update("revoked_at", time.Now()).Error
	}
	u.Disabled = disabled
	return u, nil
}

// SetUserStatus changes approval status (active/pending/rejected).
func (s *Service) SetUserStatus(userID uint, status string) (*db.User, error) {
	switch status {
	case StatusActive, StatusPending, StatusRejected:
	default:
		return nil, fmt.Errorf("%w: invalid status", ErrInvalidInput)
	}
	u, err := s.GetUserByID(userID)
	if err != nil {
		return nil, err
	}
	if err := s.db.Model(u).Update("status", status).Error; err != nil {
		return nil, err
	}
	u.Status = status
	return u, nil
}

// UpdateUserProfile updates display name and/or permission group. Only root
// may grant the "super" group or root flag.
func (s *Service) UpdateUserProfile(userID uint, displayName, group *string, actor *db.User) (*db.User, error) {
	u, err := s.GetUserByID(userID)
	if err != nil {
		return nil, err
	}
	updates := map[string]any{}
	if displayName != nil {
		updates["display_name"] = *displayName
	}
	if group != nil {
		if *group == "" {
			return nil, ErrGroupNotFound
		}
		var g db.UserGroup
		if gerr := s.db.Where("name = ?", *group).First(&g).Error; gerr != nil {
			if errors.Is(gerr, gorm.ErrRecordNotFound) {
				return nil, ErrGroupNotFound
			}
			return nil, gerr
		}
		if u.IsRoot && *group != "super" {
			return nil, ErrRootImmutable
		}
		if (actor == nil || !actor.IsRoot) && *group == "super" && u.GroupName != "super" {
			return nil, ErrForbidden
		}
		updates["group_name"] = *group
	}
	if len(updates) == 0 {
		return u, nil
	}
	if err := s.db.Model(u).Updates(updates).Error; err != nil {
		return nil, err
	}
	return s.GetUserByID(userID)
}

func formatID(id uint) string {
	return strconv.FormatUint(uint64(id), 10)
}

// ---------------------------------------------------------------------------
// sessions
// ---------------------------------------------------------------------------

// Session is an issued bearer session.
type Session struct {
	Token     string
	UserName  string
	CreatedAt time.Time
	ExpiresAt time.Time
}

// TokenInfo is the masked administrative view of a live session.
type TokenInfo struct {
	Token     string    `json:"token"`
	UserName  string    `json:"userName"`
	ExpiresAt time.Time `json:"expiresAt"`
	Remaining int       `json:"remaining"`
}

// CreateSession mints a bearer token for username and persists its hash.
func (s *Service) CreateSession(username string, rotation bool) (*Session, error) {
	raw, err := randomHex(24)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	ttl := FixedTTL
	if rotation {
		ttl = RotationTTL
	}
	sess := &Session{Token: raw, UserName: username, CreatedAt: now, ExpiresAt: now.Add(ttl)}
	row := db.UserSession{
		TokenHash: hashToken(raw), TokenPrefix: raw[:sessionTokenMaskLen], Username: username,
		Kind: "web", CreatedAt: now, ExpiresAt: sess.ExpiresAt,
	}
	if err := s.db.Create(&row).Error; err != nil {
		return nil, err
	}
	// Opportunistic cleanup of expired/revoked rows.
	_ = s.db.Where("expires_at < ?", now.Add(-24*time.Hour)).Delete(&db.UserSession{}).Error
	return sess, nil
}

const sessionTokenMaskLen = 12

// ValidateSession authenticates a raw bearer token. It returns a copy of the
// user with the password hash cleared.
func (s *Service) ValidateSession(token string) (*db.User, bool) {
	if token == "" {
		return nil, false
	}
	now := time.Now()
	var row db.UserSession
	if err := s.db.Where("token_hash = ?", hashToken(token)).First(&row).Error; err != nil {
		return nil, false
	}
	if row.RevokedAt != nil || now.After(row.ExpiresAt) {
		if row.RevokedAt == nil {
			_ = s.db.Delete(&row).Error
		}
		return nil, false
	}
	u, err := s.GetUserByUsername(row.Username)
	if err != nil || u.Disabled || u.Status == StatusPending || u.Status == StatusRejected {
		return nil, false
	}
	u.PasswordHash = ""
	return u, true
}

// RefreshSession invalidates oldToken and issues a fresh session for the same
// user.
func (s *Service) RefreshSession(oldToken string) (*Session, error) {
	if oldToken == "" {
		return nil, ErrBadCredentials
	}
	var row db.UserSession
	if err := s.db.Where("token_hash = ?", hashToken(oldToken)).First(&row).Error; err != nil {
		return nil, ErrBadCredentials
	}
	if row.RevokedAt != nil || time.Now().After(row.ExpiresAt) {
		return nil, ErrBadCredentials
	}
	u, err := s.GetUserByUsername(row.Username)
	if err != nil || u.Disabled || u.Status != StatusActive || u.Status == "" {
		return nil, ErrBadCredentials
	}
	if err := s.db.Delete(&row).Error; err != nil {
		return nil, err
	}
	return s.CreateSession(row.Username, s.RotationForUser(row.Username))
}

// ListSessions returns masked live sessions.
func (s *Service) ListSessions() ([]TokenInfo, error) {
	now := time.Now()
	var rows []db.UserSession
	if err := s.db.Where("revoked_at IS NULL AND expires_at > ?", now).Order("id DESC").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]TokenInfo, 0, len(rows))
	for _, r := range rows {
		prefix := r.TokenPrefix
		if prefix == "" {
			prefix = "********"
		}
		out = append(out, TokenInfo{
			Token: prefix, UserName: r.Username, ExpiresAt: r.ExpiresAt,
			Remaining: int(r.ExpiresAt.Sub(now).Seconds()),
		})
	}
	return out, nil
}

// DropSession revokes a session by full token or unique prefix.
func (s *Service) DropSession(token string) error {
	if token == "" {
		return nil
	}
	var row db.UserSession
	if err := s.db.Where("token_hash = ?", hashToken(token)).First(&row).Error; err == nil {
		return s.db.Delete(&row).Error
	}
	var rows []db.UserSession
	if err := s.db.Where("token_prefix LIKE ?", token+"%").Find(&rows).Error; err != nil {
		return err
	}
	if len(rows) == 1 {
		return s.db.Delete(&rows[0]).Error
	}
	return nil
}

// RevokeAllUserSessions revokes every session for a username.
func (s *Service) RevokeAllUserSessions(username string) (int64, error) {
	res := s.db.Model(&db.UserSession{}).Where("username = ? AND revoked_at IS NULL", username).Update("revoked_at", time.Now())
	return res.RowsAffected, res.Error
}

// LoginUser verifies username/password and issues a session.
func (s *Service) LoginUser(username, password string) (*Session, *db.User, error) {
	u, err := s.GetUserByUsername(username)
	if err != nil {
		return nil, nil, ErrBadCredentials
	}
	if u.Disabled {
		return nil, nil, ErrUserDisabled
	}
	if u.Status == StatusPending || u.Status == StatusRejected {
		return nil, nil, ErrUserPending
	}
	if u.PasswordHash == "" || !VerifyPassword(password, u.PasswordHash) {
		return nil, nil, ErrBadCredentials
	}
	if NeedsRehash(u.PasswordHash) {
		// Legacy digests cannot be upgraded without the plaintext; only
		// argon2id digests are produced by this package.
		_ = password
	}
	now := time.Now()
	_ = s.db.Model(u).Update("last_login_at", &now).Error
	sess, err := s.CreateSession(u.Username, s.RotationForUser(u.Username))
	if err != nil {
		return nil, nil, err
	}
	s.Audit(AuditEntry{ActorID: u.ID, ActorName: u.Username, Action: "auth.login", TargetType: "user", TargetID: formatID(u.ID)})
	return sess, u, nil
}

// ---------------------------------------------------------------------------
// registration & invites
// ---------------------------------------------------------------------------

// RegistrationSettings is the public shape of the singleton settings row.
type RegistrationSettings struct {
	Mode              string `json:"mode"`
	RequireApproval   bool   `json:"require_approval"`
	IMRequireApproval bool   `json:"im_require_approval"`
	DefaultGroup      string `json:"default_group"`
	IMDefaultGroup    string `json:"im_default_group"`
}

// NormalizeRegistrationMode validates and normalises a registration mode.
func NormalizeRegistrationMode(mode string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case ModeClosed:
		return ModeClosed, nil
	case ModeInvite:
		return ModeInvite, nil
	case ModeOpen:
		return ModeOpen, nil
	case ModeIMAuto:
		return ModeIMAuto, nil
	default:
		return "", fmt.Errorf("%w: invalid registration mode %q", ErrInvalidInput, mode)
	}
}

// GetRegistrationSettings loads the singleton settings (creating defaults if
// needed).
func (s *Service) GetRegistrationSettings() (*db.RegistrationSetting, error) {
	var row db.RegistrationSetting
	err := s.db.Order("id ASC").First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		row = db.RegistrationSetting{Mode: ModeClosed, DefaultGroup: "viewer", IMDefaultGroup: "viewer"}
		if cerr := s.db.Create(&row).Error; cerr != nil {
			return nil, cerr
		}
		return &row, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// UpdateRegistrationSettings replaces the singleton settings row.
func (s *Service) UpdateRegistrationSettings(in RegistrationSettings, actorID uint) (*db.RegistrationSetting, error) {
	mode, err := NormalizeRegistrationMode(in.Mode)
	if err != nil {
		return nil, err
	}
	if in.DefaultGroup == "" {
		in.DefaultGroup = "viewer"
	}
	if in.IMDefaultGroup == "" {
		in.IMDefaultGroup = in.DefaultGroup
	}
	for _, grp := range []string{in.DefaultGroup, in.IMDefaultGroup} {
		var g db.UserGroup
		if gerr := s.db.Where("name = ?", grp).First(&g).Error; gerr != nil {
			return nil, ErrGroupNotFound
		}
	}
	row, err := s.GetRegistrationSettings()
	if err != nil {
		return nil, err
	}
	row.Mode = mode
	row.RequireApproval = in.RequireApproval
	row.IMRequireApproval = in.IMRequireApproval
	row.DefaultGroup = in.DefaultGroup
	row.IMDefaultGroup = in.IMDefaultGroup
	row.UpdatedBy = actorID
	row.UpdatedAt = time.Now()
	if err := s.db.Save(row).Error; err != nil {
		return nil, err
	}
	return row, nil
}

func randomInviteCode() (string, error) {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	b := make([]byte, 10)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b), nil
}

// CreateInvite issues a new invite code.
func (s *Service) CreateInvite(createdBy uint, maxUses int, expiresAt *time.Time, note string) (*db.InviteCode, error) {
	if maxUses <= 0 {
		maxUses = 1
	}
	code, err := randomInviteCode()
	if err != nil {
		return nil, err
	}
	row := db.InviteCode{Code: code, CreatedBy: createdBy, MaxUses: maxUses, ExpiresAt: expiresAt, Note: note}
	if err := s.db.Create(&row).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

// ListInvites lists all invite codes newest first.
func (s *Service) ListInvites() ([]db.InviteCode, error) {
	var rows []db.InviteCode
	err := s.db.Order("id DESC").Find(&rows).Error
	return rows, err
}

// RevokeInvite marks an invite revoked.
func (s *Service) RevokeInvite(id uint) (*db.InviteCode, error) {
	var row db.InviteCode
	if err := s.db.First(&row, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	now := time.Now()
	if err := s.db.Model(&row).Update("revoked_at", &now).Error; err != nil {
		return nil, err
	}
	row.RevokedAt = &now
	return &row, nil
}

// DeleteInvite deletes an invite row.
func (s *Service) DeleteInvite(id uint) error {
	res := s.db.Delete(&db.InviteCode{}, id)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// RegisterRequest describes a self-service registration attempt.
type RegisterRequest struct {
	Username   string
	Password   string
	InviteCode string
	Platform   string
	IMUserID   string
	Nickname   string
	IMAuto     bool
}

// Register creates an account according to the deployment registration mode.
// Active accounts get a session; pending accounts are returned without one.
func (s *Service) Register(req RegisterRequest) (*db.User, *Session, error) {
	settings, err := s.GetRegistrationSettings()
	if err != nil {
		return nil, nil, err
	}
	req.Username = strings.TrimSpace(req.Username)
	if req.Username == "" {
		return nil, nil, fmt.Errorf("%w: username required", ErrInvalidInput)
	}
	group := settings.DefaultGroup
	requireApproval := settings.RequireApproval
	var invite *db.InviteCode

	switch settings.Mode {
	case ModeClosed:
		return nil, nil, ErrRegistrationMode
	case ModeInvite:
		code := strings.ToUpper(strings.TrimSpace(req.InviteCode))
		if code == "" {
			return nil, nil, ErrInviteInvalid
		}
		var row db.InviteCode
		if err := s.db.Where("code = ?", code).First(&row).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, nil, ErrInviteInvalid
			}
			return nil, nil, err
		}
		if row.RevokedAt != nil {
			return nil, nil, ErrInviteInvalid
		}
		if row.UsedCount >= row.MaxUses || (row.ExpiresAt != nil && time.Now().After(*row.ExpiresAt)) {
			return nil, nil, ErrInviteExhausted
		}
		invite = &row
	case ModeOpen:
		// anyone may register
	case ModeIMAuto:
		if req.Platform == "" || req.IMUserID == "" {
			return nil, nil, fmt.Errorf("%w: im_auto registration requires platform and im_user_id", ErrInvalidInput)
		}
		group = settings.IMDefaultGroup
		if group == "" {
			group = settings.DefaultGroup
		}
		requireApproval = settings.IMRequireApproval
	default:
		return nil, nil, ErrRegistrationMode
	}

	status := StatusActive
	if requireApproval {
		status = StatusPending
	}
	u, err := s.createUser(req.Username, req.Password, group, false, status)
	if err != nil {
		return nil, nil, err
	}
	if invite != nil {
		res := s.db.Model(&db.InviteCode{}).Where("id = ? AND used_count < max_uses", invite.ID).
			UpdateColumn("used_count", gorm.Expr("used_count + 1"))
		if res.Error != nil {
			_ = s.db.Delete(u).Error
			return nil, nil, res.Error
		}
		if res.RowsAffected == 0 {
			_ = s.db.Delete(u).Error
			return nil, nil, ErrInviteExhausted
		}
	}
	if req.Platform != "" && req.IMUserID != "" && status == StatusActive {
		if _, berr := s.BindIMIdentity(u.ID, req.Platform, req.IMUserID, req.Nickname); berr != nil {
			_ = s.db.Delete(u).Error
			return nil, nil, berr
		}
	}
	if status == StatusActive {
		sess, serr := s.CreateSession(u.Username, s.RotationForUser(u.Username))
		if serr != nil {
			return u, nil, serr
		}
		s.Audit(AuditEntry{ActorID: u.ID, ActorName: u.Username, Action: "auth.register", TargetType: "user", TargetID: formatID(u.ID), Detail: map[string]any{"mode": settings.Mode}})
		return u, sess, nil
	}
	s.Audit(AuditEntry{ActorID: u.ID, ActorName: u.Username, Action: "auth.register_pending", TargetType: "user", TargetID: formatID(u.ID), Detail: map[string]any{"mode": settings.Mode}})
	return u, nil, nil
}

// ---------------------------------------------------------------------------
// one-time tokens & bot registration codes
// ---------------------------------------------------------------------------

// TokenScope limits what a one-time token may be used for.
type TokenScope struct {
	UserID   uint
	AgentID  uint
	Platform string
	GroupID  string
}

// IssueToken mints a single-use token, storing only its SHA-256 hash. The raw
// token is returned once to the caller.
func (s *Service) IssueToken(purpose string, scope TokenScope, ttl time.Duration, payload any, createdBy uint) (string, *db.OneTimeToken, error) {
	purpose = strings.TrimSpace(purpose)
	if purpose == "" {
		return "", nil, fmt.Errorf("%w: purpose required", ErrInvalidInput)
	}
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	if ttl > 24*time.Hour {
		ttl = 24 * time.Hour
	}
	raw, err := randomHex(32)
	if err != nil {
		return "", nil, err
	}
	payloadJSON := ""
	if payload != nil {
		b, merr := json.Marshal(payload)
		if merr != nil {
			return "", nil, merr
		}
		payloadJSON = string(b)
	}
	now := time.Now()
	row := db.OneTimeToken{
		TokenHash: hashToken(raw), Purpose: purpose,
		ScopeUserID: scope.UserID, ScopeAgentID: scope.AgentID,
		ScopePlatform: scope.Platform, ScopeGroupID: scope.GroupID,
		Payload: payloadJSON, CreatedBy: createdBy, CreatedAt: now, ExpiresAt: now.Add(ttl),
	}
	if err := s.db.Create(&row).Error; err != nil {
		return "", nil, err
	}
	return raw, &row, nil
}

// RedeemToken atomically consumes a one-time token. If purpose is non-empty
// the token purpose must match.
func (s *Service) RedeemToken(raw, purpose string) (*db.OneTimeToken, error) {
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
	if purpose != "" && row.Purpose != purpose {
		return nil, ErrTokenInvalid
	}
	if row.UsedAt != nil {
		return nil, ErrTokenUsed
	}
	now := time.Now()
	if now.After(row.ExpiresAt) {
		return nil, ErrTokenExpired
	}
	res := s.db.Model(&db.OneTimeToken{}).Where("id = ? AND used_at IS NULL", row.ID).Update("used_at", &now)
	if res.Error != nil {
		return nil, res.Error
	}
	if res.RowsAffected != 1 {
		return nil, ErrTokenUsed
	}
	row.UsedAt = &now
	s.Audit(AuditEntry{ActorID: row.ScopeUserID, AgentID: row.ScopeAgentID, Action: "token.redeem", TargetType: "one_time_token", TargetID: formatID(row.ID), Detail: map[string]any{"purpose": row.Purpose}})
	return &row, nil
}

// TokenPayload decodes a token's payload JSON.
func TokenPayload(tok *db.OneTimeToken) map[string]any {
	out := map[string]any{}
	if tok == nil || tok.Payload == "" {
		return out
	}
	_ = json.Unmarshal([]byte(tok.Payload), &out)
	return out
}

// IssueBotRegisterCode creates a human-typeable one-shot registration code
// bound to an IM social identity (legacy .auth register flow).
func (s *Service) IssueBotRegisterCode(adapter, userID, nickname string) (code string, expiresAt time.Time, err error) {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return "", time.Time{}, err
	}
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	code = string(b)
	ttl := RotationTTL
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	payload, _ := json.Marshal(map[string]string{"adapter": adapter, "user_id": userID, "nickname": nickname})
	now := time.Now()
	row := db.OneTimeToken{
		TokenHash: hashToken(code), Purpose: PurposeBotRegister,
		ScopePlatform: adapter, Payload: string(payload), CreatedAt: now, ExpiresAt: now.Add(ttl),
	}
	if err := s.db.Create(&row).Error; err != nil {
		return "", time.Time{}, err
	}
	return code, row.ExpiresAt, nil
}

// RedeemBotRegisterCode consumes a bot registration code and returns its
// social identity payload.
func (s *Service) RedeemBotRegisterCode(code string) (adapter, userID, nickname string, err error) {
	code = strings.ToUpper(strings.TrimSpace(code))
	if code == "" {
		return "", "", "", ErrTokenInvalid
	}
	row, rerr := s.RedeemToken(code, PurposeBotRegister)
	if rerr != nil {
		return "", "", "", ErrInviteInvalid
	}
	p := TokenPayload(row)
	return strconvFormat(p["adapter"]), strconvFormat(p["user_id"]), strconvFormat(p["nickname"]), nil
}

func strconvFormat(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		return strconv.FormatInt(int64(t), 10)
	default:
		if v == nil {
			return ""
		}
		return fmt.Sprint(v)
	}
}

func boolPtrTrue(b bool) *bool { return &b }
