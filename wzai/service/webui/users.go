package webui

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/argon2"

	"github.com/wzai/wzai/internal/accounts"
)

// UserGroup is a named set of dashboard permissions.
type UserGroup struct {
	Name     string   `json:"name"`
	Perms    []string `json:"perms"`
	BuiltIn  bool     `json:"builtIn"`
	Rotation bool     `json:"rotation"` // tokens auto-expire on LoginAfter minutes
}

// SocialBinding attaches a user to a bot-visible social identity.
type SocialBinding struct {
	Adapter  string    `json:"adapter"`
	UserID   string    `json:"userID"`
	Nickname string    `json:"nickname,omitempty"`
	BoundAt  time.Time `json:"boundAt"`
}

// User is a dashboard account.
type User struct {
	Name         string          `json:"name"`
	PasswordHash string          `json:"passwordHash,omitempty"` // "salt:hash" hex pair
	Group        string          `json:"group"`
	Bindings     []SocialBinding `json:"bindings,omitempty"`
	CreatedAt    time.Time       `json:"createdAt"`
}

// tokenSession is a validated bearer token.
type tokenSession struct {
	Token     string    `json:"token"`
	UserName  string    `json:"userName"`
	CreatedAt time.Time `json:"createdAt"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// usersFile is the on-disk persisted shape.
type usersFile struct {
	Users   map[string]*User      `json:"users"`
	Groups  map[string]*UserGroup `json:"groups"`
	RootSet bool                  `json:"rootSet"` // root password configured at least once
}

// userManager owns users, groups, sessions and bot-registration codes.
// When db is non-nil all state is persisted in the deployment database via
// internal/accounts; otherwise the legacy users.json file mode is used.
type userManager struct {
	mu       sync.RWMutex
	path     string
	data     *usersFile
	sessions map[string]*tokenSession // token → session
	codes    map[string]*botCode      // registration code → pending
	db       *accounts.Service
}

func newDBUserManager(svc *accounts.Service) *userManager {
	return &userManager{db: svc}
}

// botCode is a one-shot registration payload issued to a social identity.
type botCode struct {
	Code      string
	Adapter   string
	UserID    string
	Nickname  string
	ExpiresAt time.Time
}

// TokenInfo is the public view of a session.
type TokenInfo struct {
	Token     string    `json:"token"`
	UserName  string    `json:"userName"`
	ExpiresAt time.Time `json:"expiresAt"`
	Remaining int       `json:"remaining"` // seconds
}

var (
	ErrUserExists     = errors.New("user already exists")
	ErrUserNotFound   = errors.New("user not found")
	ErrBadCredentials = errors.New("invalid credentials")
	ErrGroupNotFound  = errors.New("group not found")
	ErrGroupInUse     = errors.New("group has members")
	ErrGroupExists    = errors.New("group already exists")
	ErrRootImmutable  = errors.New("root cannot be deleted or demoted")
	ErrCodeInvalid    = errors.New("registration code invalid or expired")
	ErrAlreadyBound   = errors.New("social identity already bound to another user")
)

func defaultGroups() map[string]*UserGroup {
	return map[string]*UserGroup{
		"super": {Name: "super", Perms: []string{"*"}, BuiltIn: true},
		"op": {Name: "op", Perms: []string{
			"overview", "plugins", "config", "cache", "files",
			"logs", "adapters", "ai", "framework", "bus",
		}, BuiltIn: true},
		"viewer": {Name: "viewer", Perms: []string{"overview", "logs"}, BuiltIn: true},
	}
}

func newUserManager(path string) *userManager {
	m := &userManager{
		path:     path,
		sessions: map[string]*tokenSession{},
		codes:    map[string]*botCode{},
		data: &usersFile{
			Users:  map[string]*User{},
			Groups: defaultGroups(),
		},
	}
	return m
}

// Load reads the persisted user file; creates root when absent.
func (m *userManager) Load() error {
	if m.db != nil {
		return nil
	}
	loadJSONFile(m.path, m.data)
	if m.data.Groups == nil {
		m.data.Groups = defaultGroups()
	}
	for name, g := range defaultGroups() {
		if _, ok := m.data.Groups[name]; !ok {
			m.data.Groups[name] = g
		}
	}
	if m.data.Users == nil {
		m.data.Users = map[string]*User{}
	}
	if _, ok := m.data.Users["root"]; !ok {
		m.data.Users["root"] = &User{
			Name:      "root",
			Group:     "super",
			CreatedAt: time.Now(),
		}
	}
	return m.persist()
}

// persist writes the user file (0600 for secrets).
func (m *userManager) persist() error {
	if m.db != nil {
		return nil
	}
	return saveJSONFile(m.path, m.data)
}

// ---------- password helpers ----------

// 密码摘要参数：argon2id + 独立随机盐。参数随摘要一起存储，便于以后调参
// 并区分历史格式。
const (
	argon2Time    = 1
	argon2Memory  = 64 * 1024 // KiB，即 64 MiB 内存，属于 memory-hard KDF
	argon2Threads = 4
	argon2KeyLen  = 32
	argon2SaltLen = 16
)

// argon2Prefix 是新格式摘要的标识前缀。
const argon2Prefix = "$argon2id$"

// hashPassword 使用 argon2id 生成密码摘要（自带随机盐）。
// 格式：$argon2id$v=19$m=<mem>,t=<time>,p=<par>$<salt>$<hash>（base64, 无填充）。
func hashPassword(password string) (string, error) {
	salt := make([]byte, argon2SaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argon2.IDKey([]byte(password), salt, argon2Time, argon2Memory, argon2Threads, argon2KeyLen)
	return fmt.Sprintf("%sv=19$m=%d,t=%d,p=%d$%s$%s",
		argon2Prefix,
		argon2Memory, argon2Time, argon2Threads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key),
	), nil
}

// verifyPassword 校验密码；兼容历史 SHA-256 摘要与新的 argon2id 摘要。
func verifyPassword(password, stored string) bool {
	if strings.HasPrefix(stored, argon2Prefix) {
		return verifyArgon2Password(password, stored)
	}
	return verifyLegacyPassword(password, stored)
}

// verifyArgon2Password 校验 argon2id 摘要。
func verifyArgon2Password(password, stored string) bool {
	parts := strings.Split(stored, "$")
	// ["", "argon2id", "v=19", "m=..,t=..,p=..", salt, hash]
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return false
	}
	var mem uint32
	var time uint32
	var threads uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &mem, &time, &threads); err != nil {
		return false
	}
	// 摘要文件若被篡改，参数可能指向极大的内存/时间开销；这里限制在
	// 合理区间内，避免一次登录就能把进程内存打满。
	if mem < 8*1024 || mem > 256*1024 {
		return false
	}
	if time < 1 || time > 10 {
		return false
	}
	if threads < 1 || threads > 16 {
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
	got := argon2.IDKey([]byte(password), salt, time, mem, threads, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// verifyLegacyPassword 校验历史 SHA-256 摘要（"salt:hash" 十六进制对）。
func verifyLegacyPassword(password, stored string) bool {
	parts := strings.SplitN(stored, ":", 2)
	if len(parts) != 2 {
		return false
	}
	salt, err := hex.DecodeString(parts[0])
	if err != nil {
		return false
	}
	h := sha256.Sum256(append(salt, []byte(password)...))
	want, err := hex.DecodeString(parts[1])
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(h[:], want) == 1
}

// needsRehash 判断存量摘要是否需要升级到新的 KDF。
func needsRehash(stored string) bool {
	return stored != "" && !strings.HasPrefix(stored, argon2Prefix)
}

// randomCode makes a human-typeable code: 6 chars from unambiguous alphabet.
func randomCode() string {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	b := make([]byte, 6)
	rand.Read(b)
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}

// ---------- users ----------

// CreateUser adds a user with optional password. Group must exist.
func (m *userManager) CreateUser(name, password, group string) (*User, error) {
	if m.db != nil {
		u, err := m.db.CreateUser(name, password, group)
		if err != nil {
			return nil, mapAccountErr(err)
		}
		return dbUserToLegacy(u), nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("name required")
	}
	if _, ok := m.data.Users[name]; ok {
		return nil, ErrUserExists
	}
	if _, ok := m.data.Groups[group]; !ok {
		return nil, ErrGroupNotFound
	}
	u := &User{Name: name, Group: group, CreatedAt: time.Now()}
	if password != "" {
		hash, err := hashPassword(password)
		if err != nil {
			return nil, err
		}
		u.PasswordHash = hash
	}
	m.data.Users[name] = u
	return u, m.persist()
}

// SetPassword updates a user's password.
func (m *userManager) SetPassword(name, password string) error {
	if m.db != nil {
		return mapAccountErr(m.db.SetPassword(name, password))
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.data.Users[name]
	if !ok {
		return ErrUserNotFound
	}
	if password == "" {
		u.PasswordHash = ""
	} else {
		hash, err := hashPassword(password)
		if err != nil {
			return err
		}
		u.PasswordHash = hash
	}
	if u.Name == "root" {
		m.data.RootSet = true
	}
	return m.persist()
}

// DeleteUser removes a non-root user and drops its sessions.
func (m *userManager) DeleteUser(name string) error {
	if m.db != nil {
		return mapAccountErr(m.db.DeleteUser(name))
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if name == "root" {
		return ErrRootImmutable
	}
	u, ok := m.data.Users[name]
	if !ok {
		return ErrUserNotFound
	}
	delete(m.data.Users, name)
	_ = u
	for t, s := range m.sessions {
		if s.UserName == name {
			delete(m.sessions, t)
		}
	}
	return m.persist()
}

// SetUserGroup moves a user to a different group.
func (m *userManager) SetUserGroup(name, group string) error {
	if m.db != nil {
		if name == "root" {
			return ErrRootImmutable
		}
		return mapAccountErr(m.db.SetUserGroup(name, group))
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if name == "root" {
		return ErrRootImmutable
	}
	u, ok := m.data.Users[name]
	if !ok {
		return ErrUserNotFound
	}
	if _, ok := m.data.Groups[group]; !ok {
		return ErrGroupNotFound
	}
	u.Group = group
	return m.persist()
}

// ListUsers returns users (redacted bindings kept).
func (m *userManager) ListUsers() []*User {
	if m.db != nil {
		rows, err := m.db.ListUsers()
		if err != nil {
			return nil
		}
		out := make([]*User, 0, len(rows))
		for i := range rows {
			u := dbUserToLegacy(&rows[i])
			u.PasswordHash = ""
			u.Bindings = m.bindingsFor(rows[i].ID)
			out = append(out, u)
		}
		return out
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*User, 0, len(m.data.Users))
	for _, u := range m.data.Users {
		cp := *u
		cp.PasswordHash = ""
		out = append(out, &cp)
	}
	return out
}

// GetUser returns a full copy for internal use.
func (m *userManager) GetUser(name string) (*User, bool) {
	if m.db != nil {
		u, err := m.db.GetUserByUsername(name)
		if err != nil {
			return nil, false
		}
		legacy := dbUserToLegacy(u)
		legacy.Bindings = m.bindingsFor(u.ID)
		return legacy, true
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	u, ok := m.data.Users[name]
	if !ok {
		return nil, false
	}
	cp := *u
	return &cp, true
}

// rootNeedsPassword reports whether root still has no password set.
func (m *userManager) rootNeedsPassword() bool {
	if m.db != nil {
		return m.db.RootNeedsPassword()
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	u, ok := m.data.Users["root"]
	return !ok || u.PasswordHash == ""
}

// ---------- groups ----------

func (m *userManager) ListGroups() []*UserGroup {
	if m.db != nil {
		rows, err := m.db.ListGroups()
		if err != nil {
			return nil
		}
		out := make([]*UserGroup, 0, len(rows))
		for _, g := range rows {
			out = append(out, &UserGroup{Name: g.Name, Perms: g.Perms, BuiltIn: g.BuiltIn, Rotation: g.Rotation})
		}
		return out
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*UserGroup, 0, len(m.data.Groups))
	for _, g := range m.data.Groups {
		cp := *g
		out = append(out, &cp)
	}
	return out
}

func (m *userManager) UpsertGroup(name string, perms []string, rotation bool) (*UserGroup, error) {
	if m.db != nil {
		g, err := m.db.UpsertGroup(name, perms, rotation)
		if err != nil {
			return nil, mapAccountErr(err)
		}
		return &UserGroup{Name: g.Name, Perms: g.Perms, BuiltIn: g.BuiltIn, Rotation: g.Rotation}, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("group name required")
	}
	g, ok := m.data.Groups[name]
	if !ok {
		g = &UserGroup{Name: name}
		m.data.Groups[name] = g
	}
	g.Perms = perms
	g.Rotation = rotation
	return g, m.persist()
}

func (m *userManager) DeleteGroup(name string) error {
	if m.db != nil {
		return mapAccountErr(m.db.DeleteGroup(name))
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.data.Groups[name]
	if !ok {
		return ErrGroupNotFound
	}
	if g.BuiltIn {
		return errors.New("built-in group cannot be deleted")
	}
	for _, u := range m.data.Users {
		if u.Group == name {
			return ErrGroupInUse
		}
	}
	delete(m.data.Groups, name)
	return m.persist()
}

// PermsForUser resolves a user's effective permission set.
func (m *userManager) PermsForUser(name string) []string {
	if m.db != nil {
		return m.db.PermsForUser(name)
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	u, ok := m.data.Users[name]
	if !ok {
		return nil
	}
	g, ok := m.data.Groups[u.Group]
	if !ok {
		return nil
	}
	return append([]string{}, g.Perms...)
}

// RotationForUser tells whether a user's tokens auto-expire.
func (m *userManager) RotationForUser(name string) bool {
	if m.db != nil {
		return m.db.RotationForUser(name)
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	u, ok := m.data.Users[name]
	if !ok {
		return false
	}
	g, ok := m.data.Groups[u.Group]
	return ok && g.Rotation
}

// ---------- sessions ----------

const rotationTTL = 5 * time.Minute
const fixedTTL = 7 * 24 * time.Hour

// CreateSession issues a token for user; duration depends on group.Rotation.
func (m *userManager) CreateSession(userName string, rotation bool) *tokenSession {
	if m.db != nil {
		sess, err := m.db.CreateSession(userName, rotation)
		if err != nil {
			return nil
		}
		return &tokenSession{Token: sess.Token, UserName: sess.UserName, CreatedAt: sess.CreatedAt, ExpiresAt: sess.ExpiresAt}
	}
	b := make([]byte, 24)
	rand.Read(b)
	s := &tokenSession{
		Token:     hex.EncodeToString(b),
		UserName:  userName,
		CreatedAt: time.Now(),
	}
	if rotation {
		s.ExpiresAt = s.CreatedAt.Add(rotationTTL)
	} else {
		s.ExpiresAt = s.CreatedAt.Add(fixedTTL)
	}
	m.mu.Lock()
	// 会话表只增不减的话，每次登录留下的过期会话会一直堆积（登录越频繁
	// 增长越快）。签发新会话时顺手清掉已经过期的那些。
	m.purgeExpiredLocked(time.Now())
	m.sessions[s.Token] = s
	m.mu.Unlock()
	return s
}

// purgeExpiredLocked 删除所有已过期的会话。调用方必须持有写锁。
func (m *userManager) purgeExpiredLocked(now time.Time) int {
	n := 0
	for tok, s := range m.sessions {
		if now.After(s.ExpiresAt) {
			delete(m.sessions, tok)
			n++
		}
	}
	return n
}

// ValidateSession authenticates a bearer token and returns the user.
//
// 返回的用户副本会抹掉口令散列：User 结构体带 json:"passwordHash" 字段，
// 任何直接把它序列化出去的调用方都会把散列泄露给客户端。
//
// 已过期的会话会被立刻从会话表里删除（不只是拒绝）：否则没人再用的过期
// 会话会永远留在内存里。
func (m *userManager) ValidateSession(token string) (*User, bool) {
	if m.db != nil {
		u, ok := m.db.ValidateSession(token)
		if !ok {
			return nil, false
		}
		legacy := dbUserToLegacy(u)
		legacy.PasswordHash = ""
		return legacy, true
	}
	m.mu.RLock()
	s, ok := m.sessions[token]
	if !ok {
		m.mu.RUnlock()
		return nil, false
	}
	// 过期时间必须在锁内读：会话字段被并发改写时不能读到撕裂的值。
	expired := time.Now().After(s.ExpiresAt)
	userName := s.UserName
	m.mu.RUnlock()
	if expired {
		// 过期会话顺手清掉：它已经没用了，却会一直占着会话表。
		m.mu.Lock()
		if cur, still := m.sessions[token]; still && cur == s {
			delete(m.sessions, token)
		}
		m.mu.Unlock()
		return nil, false
	}
	u, ok := m.GetUser(userName)
	if !ok {
		return nil, false
	}
	u.PasswordHash = ""
	return u, true
}

// RefreshSession re-issues a token for the same user.
func (m *userManager) RefreshSession(oldToken string) (*tokenSession, error) {
	if m.db != nil {
		sess, err := m.db.RefreshSession(oldToken)
		if err != nil {
			if errors.Is(err, accounts.ErrBadCredentials) || errors.Is(err, accounts.ErrUserDisabled) || errors.Is(err, accounts.ErrUserPending) {
				return nil, ErrBadCredentials
			}
			return nil, mapAccountErr(err)
		}
		return &tokenSession{Token: sess.Token, UserName: sess.UserName, CreatedAt: sess.CreatedAt, ExpiresAt: sess.ExpiresAt}, nil
	}
	m.mu.RLock()
	s, ok := m.sessions[oldToken]
	var expired bool
	var userName string
	if ok {
		// 会话字段必须在锁内读，避免与并发改写产生数据竞争。
		expired = time.Now().After(s.ExpiresAt)
		userName = s.UserName
	}
	m.mu.RUnlock()
	if !ok || expired {
		return nil, ErrBadCredentials
	}
	m.mu.Lock()
	delete(m.sessions, oldToken)
	m.mu.Unlock()
	return m.CreateSession(userName, m.RotationForUser(userName)), nil
}

// ListSessions returns all live sessions (admin view).
//
// 出于安全考虑，这里返回的令牌是"掩码前缀"而不是原始令牌：原始 bearer
// 令牌一旦出现在 HTTP 响应里，就会被浏览器历史、反向代理访问日志和
// 截图/录屏带走，管理端只需要能定位并吊销会话即可。
func (m *userManager) ListSessions() []*TokenInfo {
	if m.db != nil {
		rows, err := m.db.ListSessions()
		if err != nil {
			return nil
		}
		out := make([]*TokenInfo, 0, len(rows))
		for i := range rows {
			out = append(out, &TokenInfo{Token: rows[i].Token, UserName: rows[i].UserName, ExpiresAt: rows[i].ExpiresAt, Remaining: rows[i].Remaining})
		}
		return out
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	// 顺带清掉过期会话：它们已经用不了了，却会一直占着会话表。
	m.purgeExpiredLocked(now)
	out := make([]*TokenInfo, 0, len(m.sessions))
	for _, s := range m.sessions {
		out = append(out, &TokenInfo{
			Token:     maskSessionToken(s.Token),
			UserName:  s.UserName,
			ExpiresAt: s.ExpiresAt,
			Remaining: int(s.ExpiresAt.Sub(now).Seconds()),
		})
	}
	return out
}

// sessionTokenMaskLen 是会话令牌在管理视图里保留的前缀长度。
const sessionTokenMaskLen = 12

// maskSessionToken 返回可安全展示的令牌前缀；原始令牌绝不离开服务端。
func maskSessionToken(token string) string {
	if len(token) <= sessionTokenMaskLen {
		return token
	}
	return token[:sessionTokenMaskLen]
}

// DropSession force-expires a token (admin action).
//
// 接受完整令牌，也接受管理视图暴露的掩码前缀（按唯一前缀匹配）。
func (m *userManager) DropSession(token string) {
	if token == "" {
		return
	}
	if m.db != nil {
		_ = m.db.DropSession(token)
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.sessions[token]; ok {
		delete(m.sessions, token)
		return
	}
	// 管理视图只给出前缀：仅在唯一命中时才吊销，避免误删同前缀的会话。
	var hit string
	for tok := range m.sessions {
		if strings.HasPrefix(tok, token) {
			if hit != "" {
				return
			}
			hit = tok
		}
	}
	if hit != "" {
		delete(m.sessions, hit)
	}
}

// ---------- bot registration codes ----------

// IssueBotCode creates a one-shot registration code bound to a social identity.
func (m *userManager) IssueBotCode(adapter, userID, nickname string) *botCode {
	if m.db != nil {
		code, expiresAt, err := m.db.IssueBotRegisterCode(adapter, userID, nickname)
		if err != nil {
			return nil
		}
		return &botCode{Code: code, Adapter: adapter, UserID: userID, Nickname: nickname, ExpiresAt: expiresAt}
	}
	c := &botCode{
		Code:      randomCode(),
		Adapter:   adapter,
		UserID:    userID,
		Nickname:  nickname,
		ExpiresAt: time.Now().Add(rotationTTL),
	}
	m.mu.Lock()
	m.codes[c.Code] = c
	m.mu.Unlock()
	return c
}

// RedeemBotCode validates the code and returns the social identity it binds.
func (m *userManager) RedeemBotCode(code string) (*botCode, error) {
	if m.db != nil {
		adapter, userID, nickname, err := m.db.RedeemBotRegisterCode(code)
		if err != nil {
			return nil, ErrCodeInvalid
		}
		return &botCode{Code: strings.ToUpper(strings.TrimSpace(code)), Adapter: adapter, UserID: userID, Nickname: nickname}, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.codes[strings.ToUpper(strings.TrimSpace(code))]
	if !ok || time.Now().After(c.ExpiresAt) {
		return nil, ErrCodeInvalid
	}
	delete(m.codes, c.Code)
	return c, nil
}

// ---------- bindings ----------

// BindSocial attaches a social identity to a user, ensuring exclusivity.
func (m *userManager) BindSocial(userName, adapter, userID, nickname string) error {
	if m.db != nil {
		u, err := m.db.GetUserByUsername(userName)
		if err != nil {
			return mapAccountErr(err)
		}
		platform, imUserID := canonicalIdentity(adapter, userID)
		if platform == "" || imUserID == "" {
			return accounts.ErrInvalidInput
		}
		_, berr := m.db.BindIMIdentity(u.ID, platform, imUserID, nickname)
		if berr != nil {
			if errors.Is(berr, accounts.ErrIdentityBound) {
				return ErrAlreadyBound
			}
			return mapAccountErr(berr)
		}
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, u := range m.data.Users {
		for _, b := range u.Bindings {
			if b.Adapter == adapter && b.UserID == userID && u.Name != userName {
				return ErrAlreadyBound
			}
		}
	}
	u, ok := m.data.Users[userName]
	if !ok {
		return ErrUserNotFound
	}
	// replace existing binding for the same adapter
	out := u.Bindings[:0]
	for _, b := range u.Bindings {
		if b.Adapter != adapter {
			out = append(out, b)
		}
	}
	out = append(out, SocialBinding{
		Adapter: adapter, UserID: userID, Nickname: nickname, BoundAt: time.Now(),
	})
	u.Bindings = out
	return m.persist()
}

// UnbindSocial detaches a binding.
func (m *userManager) UnbindSocial(userName, adapter string) error {
	if m.db != nil {
		u, err := m.db.GetUserByUsername(userName)
		if err != nil {
			return mapAccountErr(err)
		}
		rows, lerr := m.db.ListIMIdentities(u.ID)
		if lerr != nil {
			return lerr
		}
		for _, r := range rows {
			if r.Platform == adapter {
				if uerr := m.db.UnbindIMIdentity(u.ID, r.Platform, r.IMUserID); uerr != nil {
					return mapAccountErr(uerr)
				}
			}
		}
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.data.Users[userName]
	if !ok {
		return ErrUserNotFound
	}
	out := u.Bindings[:0]
	for _, b := range u.Bindings {
		if b.Adapter != adapter {
			out = append(out, b)
		}
	}
	u.Bindings = out
	return m.persist()
}

// FindBySocial locates the user with a given social identity.
func (m *userManager) FindBySocial(adapter, userID string) (*User, bool) {
	if m.db != nil {
		u, _, err := resolveDBIdentity(m.db, adapter, userID)
		if err != nil {
			return nil, false
		}
		return dbUserToLegacy(u), true
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, u := range m.data.Users {
		for _, b := range u.Bindings {
			if b.Adapter == adapter && b.UserID == userID {
				cp := *u
				return &cp, true
			}
		}
	}
	return nil, false
}

// ---------- login ----------

// LoginUser verifies name+password and issues a session.
func (m *userManager) LoginUser(name, password string) (*tokenSession, error) {
	if m.db != nil {
		sess, _, err := m.db.LoginUser(name, password)
		if err != nil {
			if errors.Is(err, accounts.ErrBadCredentials) || errors.Is(err, accounts.ErrUserDisabled) || errors.Is(err, accounts.ErrUserPending) {
				return nil, ErrBadCredentials
			}
			return nil, mapAccountErr(err)
		}
		return &tokenSession{Token: sess.Token, UserName: sess.UserName, CreatedAt: sess.CreatedAt, ExpiresAt: sess.ExpiresAt}, nil
	}
	u, ok := m.GetUser(name)
	if !ok {
		return nil, ErrBadCredentials
	}
	if u.PasswordHash == "" {
		// passwordless users must use bot login, not username+password
		return nil, ErrBadCredentials
	}
	if !verifyPassword(password, u.PasswordHash) {
		return nil, ErrBadCredentials
	}
	// 旧账号使用 SHA-256 摘要：登录成功后透明升级为 argon2id。
	m.upgradePasswordHash(u.Name, password)
	return m.CreateSession(u.Name, m.RotationForUser(u.Name)), nil
}

// upgradePasswordHash 在旧格式摘要验证通过后，用新的 KDF 重算并落盘。
func (m *userManager) upgradePasswordHash(name, password string) {
	if m.db != nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.data.Users[name]
	if !ok || !needsRehash(u.PasswordHash) {
		return
	}
	hash, err := hashPassword(password)
	if err != nil {
		return
	}
	u.PasswordHash = hash
	_ = m.persist()
}

// ---------- misc ----------

// IssueBotToken mints a session for the user bound to (adapter, userID).
// Returns nil,nil,false when no binding exists.
func (m *userManager) IssueBotToken(adapter, userID string) (*tokenSession, *User, bool) {
	u, ok := m.FindBySocial(adapter, userID)
	if !ok {
		return nil, nil, false
	}
	sess := m.CreateSession(u.Name, m.RotationForUser(u.Name))
	return sess, u, true
}

// publicUser 返回对外可见的用户元数据，不含口令散列。
//
// hasPassword 直接查存储而不是看传入的副本：ValidateSession 会主动抹掉
// 副本里的散列，若只看副本就会永远误报"未设密码"。
func (m *userManager) publicUser(u *User) map[string]any {
	if m.db != nil {
		out := map[string]any{
			"name":        u.Name,
			"group":       u.Group,
			"bindings":    u.Bindings,
			"createdAt":   u.CreatedAt,
			"hasPassword": m.hasPassword(u.Name),
		}
		if row, err := m.db.GetUserByUsername(u.Name); err == nil {
			out["id"] = row.ID
			out["displayName"] = row.DisplayName
			out["disabled"] = row.Disabled
			out["status"] = row.Status
			out["isRoot"] = row.IsRoot
		}
		return out
	}
	return map[string]any{
		"name":        u.Name,
		"group":       u.Group,
		"bindings":    u.Bindings,
		"createdAt":   u.CreatedAt,
		"hasPassword": m.hasPassword(u.Name),
	}
}

// hasPassword 判断账号是否设置过口令（只读存储，绝不返回散列本身）。
func (m *userManager) hasPassword(name string) bool {
	if m.db != nil {
		u, err := m.db.GetUserByUsername(name)
		return err == nil && u.PasswordHash != ""
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	u, ok := m.data.Users[name]
	return ok && u.PasswordHash != ""
}

// ---------------------------------------------------------------------------
// Public API — used by the framework's auth command plugin.
// ---------------------------------------------------------------------------

// AuthGrant is the shape returned when a bot command authenticates a social
// identity into a dashboard session.
//
// In legacy file mode Token is a bearer session token. In database-backed
// mode IssueLogin issues a short-lived single-use "im_login" token instead;
// OneTime/Purpose/LoginURL describe how the frontend landing page should
// redeem it.
type AuthGrant struct {
	Token       string    `json:"token"`
	ExpiresAt   time.Time `json:"expiresAt"`
	Username    string    `json:"username"`
	DisplayName string    `json:"displayName"`
	Rotating    bool      `json:"rotating"`
	UserID      uint      `json:"userId,omitempty"`
	IsRoot      bool      `json:"isRoot,omitempty"`
	Status      string    `json:"status,omitempty"`
	Purpose     string    `json:"purpose,omitempty"`
	OneTime     bool      `json:"oneTime,omitempty"`
	LoginURL    string    `json:"loginUrl,omitempty"`
}

// AuthBots exposes the bot-facing auth surface for the plugin layer.
type AuthBots struct {
	mgr *userManager
	svc *Service
}

// Accounts returns the DB-backed control-plane service (nil in file mode or
// when auth has not been enabled yet).
func (s *Service) Accounts() *accounts.Service {
	if s == nil {
		return nil
	}
	return s.accounts
}

// AuthBots returns the bot-facing surface of this service.
func (s *Service) AuthBots() *AuthBots {
	if s.users == nil {
		return nil
	}
	return &AuthBots{mgr: s.users, svc: s}
}

// IssueRegister mints a one-shot registration code.
// The caller is responsible for delivering the code privately to the user.
// The identity (adapter + userID) becomes the future social binding.
func (b *AuthBots) IssueRegister(adapter, userID, nickname string) *BotCode {
	c := b.mgr.IssueBotCode(adapter, userID, nickname)
	return &BotCode{
		Code:      c.Code,
		Adapter:   c.Adapter,
		UserID:    c.UserID,
		Nickname:  c.Nickname,
		ExpiresAt: c.ExpiresAt,
	}
}

// IssueLogin authenticates a social identity and returns a short-lived token.
// Returns nil when the identity is not bound to any account.
//
// In database-backed mode this issues a single-use im_login token and fills
// LoginURL with the configured WebUI landing URL. Legacy file mode keeps the
// original bearer-session behavior.
func (b *AuthBots) IssueLogin(adapter, userID string) *AuthGrant {
	if b.mgr.db != nil {
		return b.issueDBLogin(adapter, userID)
	}
	sess, u, ok := b.mgr.IssueBotToken(adapter, userID)
	if !ok {
		return nil
	}
	return &AuthGrant{
		Token:       sess.Token,
		ExpiresAt:   sess.ExpiresAt,
		Username:    sess.UserName,
		DisplayName: u.Name,
		Rotating:    b.mgr.RotationForUser(u.Name),
	}
}

// LookupByBinding resolves a social identity back to the bound user (if any).
func (b *AuthBots) LookupByBinding(adapter, userID string) (*User, bool) {
	return b.mgr.FindBySocial(adapter, userID)
}

// UnbindBySocial clears a social identity's binding (from whatever user).
func (b *AuthBots) UnbindBySocial(adapter, userID string) error {
	mgr := b.mgr
	if mgr.db != nil {
		ident, _, err := findDBIdentity(mgr.db, adapter, userID)
		if err != nil {
			if errors.Is(err, accounts.ErrNotFound) {
				return nil
			}
			return mapAccountErr(err)
		}
		if err := mgr.db.AdminUnbindIMIdentity(ident.Platform, ident.IMUserID); err != nil {
			if errors.Is(err, accounts.ErrNotFound) {
				return nil
			}
			return mapAccountErr(err)
		}
		return nil
	}
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	for _, u := range mgr.data.Users {
		filtered := u.Bindings[:0]
		for _, bb := range u.Bindings {
			if bb.Adapter != adapter || bb.UserID != userID {
				filtered = append(filtered, bb)
			}
		}
		if len(filtered) < len(u.Bindings) {
			u.Bindings = filtered
			return mgr.persist()
		}
	}
	return nil
}

// RevokeAllSessions drops every session issued to `userName`. Returns how many
// were revoked.
func (b *AuthBots) RevokeAllSessions(userName string) int {
	m := b.mgr
	if m.db != nil {
		n, _ := m.db.RevokeAllUserSessions(userName)
		return int(n)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for tok, s := range m.sessions {
		if s.UserName == userName {
			delete(m.sessions, tok)
			n++
		}
	}
	return n
}

// AdminBindSocial binds an identity to a dashboard user. Exposed for the bot
// command layer (restricted there to owners).
func (b *AuthBots) AdminBindSocial(userName, adapter, userID, nickname string) error {
	return b.mgr.BindSocial(userName, adapter, userID, nickname)
}

// BotCode is a one-shot registration ticket delivered over the bot channel.
type BotCode struct {
	Code      string    `json:"code"`
	Adapter   string    `json:"adapter"`
	UserID    string    `json:"userID"`
	Nickname  string    `json:"nickname,omitempty"`
	ExpiresAt time.Time `json:"expiresAt"`
}
