package webui

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/wzai/wzai/internal/accounts"
	dbmodel "github.com/wzai/wzai/internal/db"
)

// DefaultWebBaseURL is used when wzai.yaml does not configure
// plugin_configs.webui.addr or when the configured bind host is wildcard/empty.
const DefaultWebBaseURL = "http://127.0.0.1:8080"

const (
	// IMOneTimeTokenTTL is the lifetime of im_login one-time links.
	IMOneTimeTokenTTL = 5 * time.Minute
	// GroupAdminTokenTTL is the lifetime of group_admin one-time links.
	GroupAdminTokenTTL = 5 * time.Minute
)

// Additional adapter-level errors exposed to command plugins.
var (
	ErrRegistrationClosed     = errors.New("registration is closed")
	ErrRegistrationRequiresDB = errors.New("database-backed accounts are required")
	ErrInviteCodeRequired     = errors.New("invite code required")
	ErrInviteCodeInvalid      = errors.New("invite code invalid or exhausted")
	ErrGroupAgentNotFound     = errors.New("no agent matched this group bot")
	ErrGroupAgentAmbiguous    = errors.New("multiple agents exist; cannot determine group agent")
	ErrIdentityNotBound       = errors.New("im identity is not bound to an account")
)

// ---------------------------------------------------------------------------
// WebUI base URL helpers
// ---------------------------------------------------------------------------

// NormalizeWebBaseURL turns a listen address (":8080", "0.0.0.0:8080",
// "127.0.0.1:8080") or a full URL into a browser-facing base URL. Wildcard or
// empty bind hosts fall back to 127.0.0.1.
func NormalizeWebBaseURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultWebBaseURL
	}
	// Full URL form.
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err == nil && u.Host != "" {
			scheme := strings.ToLower(u.Scheme)
			if scheme == "" {
				scheme = "http"
			}
			host := u.Hostname()
			port := u.Port()
			switch strings.ToLower(host) {
			case "", "0.0.0.0", "::", "*":
				host = "127.0.0.1"
			}
			if port == "" {
				if strings.Contains(host, ":") {
					return scheme + "://[" + host + "]"
				}
				return scheme + "://" + host
			}
			return scheme + "://" + net.JoinHostPort(host, port)
		}
		raw = strings.TrimPrefix(raw, "//")
	}
	raw = strings.TrimPrefix(raw, "//")
	// Listen address form: host:port or :port.
	host, port, err := net.SplitHostPort(raw)
	if err != nil {
		raw = strings.Trim(raw, "[]")
		if strings.Count(raw, ":") == 1 {
			// Could be host:port where host is bracketed IPv6 or malformed;
			// best effort fallback.
			parts := strings.SplitN(raw, ":", 2)
			host, port = parts[0], parts[1]
		} else if strings.Contains(raw, ":") {
			host, port = raw, ""
		} else {
			host, port = raw, ""
		}
	}
	if port == "" {
		port = "8080"
	}
	host = strings.TrimSpace(host)
	switch strings.ToLower(host) {
	case "", "0.0.0.0", "::", "*":
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port)
}

// WebUIBaseURLFromConfig derives the browser-facing WebUI base URL from the
// framework plugin_configs map (plugin_configs.webui.addr).
func WebUIBaseURLFromConfig(pluginConfigs map[string]any) string {
	raw := ":8080"
	if pluginConfigs != nil {
		if v, ok := pluginConfigs["webui"]; ok {
			if m, ok := v.(map[string]any); ok {
				if addr, ok := m["addr"].(string); ok && strings.TrimSpace(addr) != "" {
					raw = addr
				}
			}
		}
	}
	return NormalizeWebBaseURL(raw)
}

// BuildIMAuthURL builds the generic one-time token landing URL handled by the
// frontend agent: <base>/auth/im?token=<token>.
func BuildIMAuthURL(base, token string) string {
	base = strings.TrimRight(NormalizeWebBaseURL(base), "/")
	return base + "/auth/im?token=" + url.QueryEscape(strings.TrimSpace(token))
}

// BuildGroupManageURL builds the direct agent-group management page URL.
func BuildGroupManageURL(base string, agentID uint, platform, groupID string) string {
	base = strings.TrimRight(NormalizeWebBaseURL(base), "/")
	return fmt.Sprintf("%s/agents/%d/groups/%s/%s", base, agentID, url.PathEscape(platform), url.PathEscape(groupID))
}

// SetWebBaseURL configures the browser-facing WebUI base URL used in bot links.
func (s *Service) SetWebBaseURL(base string) {
	if s == nil {
		return
	}
	normalized := NormalizeWebBaseURL(base)
	s.mu.Lock()
	s.webBaseURL = normalized
	s.mu.Unlock()
}

// WebBaseURL returns the configured browser-facing WebUI base URL.
func (s *Service) WebBaseURL() string {
	if s == nil {
		return DefaultWebBaseURL
	}
	s.mu.RLock()
	v := s.webBaseURL
	s.mu.RUnlock()
	if strings.TrimSpace(v) == "" {
		return DefaultWebBaseURL
	}
	return v
}

func (b *AuthBots) baseURL() string {
	if b != nil && b.svc != nil {
		return b.svc.WebBaseURL()
	}
	return DefaultWebBaseURL
}

// BaseURL returns the configured browser-facing WebUI base URL.
func (b *AuthBots) BaseURL() string {
	return b.baseURL()
}

// ---------------------------------------------------------------------------
// identity normalization / lookup
// ---------------------------------------------------------------------------

func normalizePlatform(platform string) string {
	return strings.ToLower(strings.TrimSpace(platform))
}

// canonicalIdentity normalizes the platform namespace and strips a leading
// "<platform>:" prefix from user IDs when an adapter embeds the platform there.
func canonicalIdentity(adapter, userID string) (platform, imUserID string) {
	platform = normalizePlatform(adapter)
	imUserID = strings.TrimSpace(userID)
	if platform != "" && imUserID != "" {
		if idx := strings.IndexByte(imUserID, ':'); idx > 0 && strings.EqualFold(strings.TrimSpace(imUserID[:idx]), platform) {
			rest := strings.TrimSpace(imUserID[idx+1:])
			if rest != "" {
				imUserID = rest
			}
		}
	}
	return platform, imUserID
}

func platformCandidates(adapter string) []string {
	raw := strings.TrimSpace(adapter)
	norm := normalizePlatform(adapter)
	out := make([]string, 0, 2)
	if raw != "" {
		out = append(out, raw)
	}
	if norm != "" && norm != raw {
		out = append(out, norm)
	}
	return out
}

func userIDCandidates(adapter, userID string) []string {
	_, canon := canonicalIdentity(adapter, userID)
	raw := strings.TrimSpace(userID)
	out := make([]string, 0, 2)
	if canon != "" {
		out = append(out, canon)
	}
	if raw != "" && raw != canon {
		out = append(out, raw)
	}
	return out
}

// findDBIdentity finds an IM identity row trying normalized platform and
// platform-prefixed user ID variants. Platform scoping is always preserved.
func findDBIdentity(svc *accounts.Service, adapter, userID string) (*dbmodel.IMIdentity, *dbmodel.User, error) {
	if svc == nil {
		return nil, nil, accounts.ErrNotFound
	}
	var lastErr error = accounts.ErrNotFound
	for _, p := range platformCandidates(adapter) {
		for _, uid := range userIDCandidates(adapter, userID) {
			ident, err := svc.FindIMIdentity(p, uid)
			if err == nil {
				u, uerr := svc.GetUserByID(ident.UserID)
				if uerr != nil {
					return ident, nil, uerr
				}
				return ident, u, nil
			}
			if !errors.Is(err, accounts.ErrNotFound) {
				lastErr = err
			}
		}
	}
	return nil, nil, lastErr
}

func resolveDBIdentity(svc *accounts.Service, adapter, userID string) (*dbmodel.User, *dbmodel.IMIdentity, error) {
	ident, u, err := findDBIdentity(svc, adapter, userID)
	if err != nil {
		return nil, nil, err
	}
	return u, ident, nil
}

// ---------------------------------------------------------------------------
// account lookup / status
// ---------------------------------------------------------------------------

// AgentMembership is one agent role held by an account.
type AgentMembership struct {
	ID   uint   `json:"id"`
	Name string `json:"name"`
	Role string `json:"role"`
}

// AccountInfo is the bot-facing, secret-free view of a bound wzai account.
type AccountInfo struct {
	ID          uint              `json:"id,omitempty"`
	Username    string            `json:"username"`
	DisplayName string            `json:"display_name,omitempty"`
	Group       string            `json:"group,omitempty"`
	IsRoot      bool              `json:"is_root"`
	Disabled    bool              `json:"disabled"`
	Status      string            `json:"status,omitempty"`
	HasPassword bool              `json:"has_password"`
	Permissions []string          `json:"permissions,omitempty"`
	Agents      []AgentMembership `json:"agents,omitempty"`
	Identities  []SocialBinding   `json:"identities,omitempty"`
	DB          bool              `json:"db"`
}

// IsDB reports whether AuthBots is backed by the database accounts service.
func (b *AuthBots) IsDB() bool {
	return b != nil && b.mgr != nil && b.mgr.db != nil
}

// LookupAccount resolves (adapter/platform, userID) to the bound account with
// status, permission and agent membership details.
func (b *AuthBots) LookupAccount(adapter, userID string) (*AccountInfo, bool) {
	if b == nil || b.mgr == nil {
		return nil, false
	}
	if b.mgr.db != nil {
		u, ident, err := resolveDBIdentity(b.mgr.db, adapter, userID)
		if err != nil {
			return nil, false
		}
		info := &AccountInfo{
			ID: u.ID, Username: u.Username, DisplayName: u.DisplayName, Group: u.GroupName,
			IsRoot: u.IsRoot, Disabled: u.Disabled, Status: u.Status, HasPassword: u.PasswordHash != "",
			Permissions: b.mgr.PermsForUser(u.Username), DB: true,
		}
		// Include all identities of the account and the matched one if needed.
		if ids, err := b.mgr.db.ListIMIdentities(u.ID); err == nil {
			for _, i := range ids {
				info.Identities = append(info.Identities, SocialBinding{
					Adapter: i.Platform, UserID: i.IMUserID, Nickname: i.Nickname, BoundAt: i.BoundAt,
				})
			}
		}
		if ident != nil && len(info.Identities) == 0 {
			info.Identities = append(info.Identities, SocialBinding{
				Adapter: ident.Platform, UserID: ident.IMUserID, Nickname: ident.Nickname, BoundAt: ident.BoundAt,
			})
		}
		if ags, err := b.mgr.db.ListAgentsForUser(u.ID, u.IsRoot); err == nil {
			for _, a := range ags {
				info.Agents = append(info.Agents, AgentMembership{ID: a.ID, Name: a.Name, Role: a.Role})
			}
		}
		return info, true
	}
	u, ok := b.mgr.FindBySocial(adapter, userID)
	if !ok {
		return nil, false
	}
	info := &AccountInfo{
		Username: u.Name, DisplayName: u.Name, Group: u.Group,
		HasPassword: b.mgr.hasPassword(u.Name), DB: false,
		Permissions: b.mgr.PermsForUser(u.Name),
	}
	for _, bb := range u.Bindings {
		info.Identities = append(info.Identities, bb)
	}
	return info, true
}

// issueDBLogin mints a single-use im_login token for a bound active account.
func (b *AuthBots) issueDBLogin(adapter, userID string) *AuthGrant {
	if b == nil || b.mgr == nil || b.mgr.db == nil {
		return nil
	}
	u, ident, err := resolveDBIdentity(b.mgr.db, adapter, userID)
	if err != nil {
		return nil
	}
	if u.Disabled || u.Status == accounts.StatusPending || u.Status == accounts.StatusRejected {
		return nil
	}
	raw, tok, err := b.mgr.db.IssueIMLoginToken(u.ID, ident.Platform, ident.IMUserID, IMOneTimeTokenTTL)
	if err != nil {
		return nil
	}
	return &AuthGrant{
		Token: raw, ExpiresAt: tok.ExpiresAt, Username: u.Username, DisplayName: u.DisplayName,
		Rotating: b.mgr.RotationForUser(u.Username), UserID: u.ID, IsRoot: u.IsRoot, Status: u.Status,
		Purpose: accounts.PurposeIMLogin, OneTime: true, LoginURL: BuildIMAuthURL(b.baseURL(), raw),
	}
}

// ---------------------------------------------------------------------------
// registration policy adapter
// ---------------------------------------------------------------------------

// RegistrationPolicy is the bot-facing view of the singleton registration
// settings. Legacy file mode always reports closed (bot codes still work).
type RegistrationPolicy struct {
	Mode              string `json:"mode"`
	RequireApproval   bool   `json:"require_approval"`
	IMRequireApproval bool   `json:"im_require_approval"`
	DefaultGroup      string `json:"default_group"`
	IMDefaultGroup    string `json:"im_default_group"`
}

// RegistrationPolicy returns the current deployment registration settings.
func (b *AuthBots) RegistrationPolicy() *RegistrationPolicy {
	if !b.IsDB() {
		return &RegistrationPolicy{Mode: accounts.ModeClosed, DefaultGroup: "viewer", IMDefaultGroup: "viewer"}
	}
	row, err := b.mgr.db.GetRegistrationSettings()
	if err != nil {
		return &RegistrationPolicy{Mode: accounts.ModeClosed, DefaultGroup: "viewer", IMDefaultGroup: "viewer"}
	}
	return &RegistrationPolicy{
		Mode: row.Mode, RequireApproval: row.RequireApproval, IMRequireApproval: row.IMRequireApproval,
		DefaultGroup: row.DefaultGroup, IMDefaultGroup: row.IMDefaultGroup,
	}
}

// IMRegisterResult describes the result of a policy-driven IM registration.
type IMRegisterResult struct {
	Username string     `json:"username"`
	UserID   uint       `json:"user_id,omitempty"`
	Status   string     `json:"status,omitempty"`
	Pending  bool       `json:"pending"`
	Existing bool       `json:"existing,omitempty"`
	Grant    *AuthGrant `json:"grant,omitempty"`
	LoginURL string     `json:"login_url,omitempty"`
}

// RegisterByIM creates/applies for an account according to the current
// registration mode (closed/invite/open/im_auto) and binds the IM identity.
// Active accounts get an im_login one-time LoginURL; pending accounts return
// Pending=true without any credential.
func (b *AuthBots) RegisterByIM(adapter, userID, nickname, inviteCode, username string) (*IMRegisterResult, error) {
	if !b.IsDB() {
		return nil, ErrRegistrationRequiresDB
	}
	platform, imUserID := canonicalIdentity(adapter, userID)
	if platform == "" || imUserID == "" {
		return nil, fmt.Errorf("%w: platform and im user id required", accounts.ErrInvalidInput)
	}
	settings, err := b.mgr.db.GetRegistrationSettings()
	if err != nil {
		return nil, err
	}
	inviteCode = strings.TrimSpace(inviteCode)
	switch settings.Mode {
	case accounts.ModeClosed:
		return nil, ErrRegistrationClosed
	case accounts.ModeInvite:
		if inviteCode == "" {
			return nil, ErrInviteCodeRequired
		}
	case accounts.ModeOpen, accounts.ModeIMAuto:
	default:
		return nil, ErrRegistrationClosed
	}
	username = strings.TrimSpace(username)
	if username == "" {
		username = platform + "_" + imUserID
	}
	// Already-bound identity cannot be re-registered.
	if _, _, err := resolveDBIdentity(b.mgr.db, platform, imUserID); err == nil {
		return nil, ErrAlreadyBound
	}
	// Existing derived account: return pending state if it is awaiting approval.
	if existing, e := b.mgr.db.GetUserByUsername(username); e == nil {
		if existing.Status == accounts.StatusPending && !existing.Disabled {
			if err := b.bindPendingIdentity(existing, platform, imUserID, nickname); err != nil {
				return nil, err
			}
			return &IMRegisterResult{Username: existing.Username, UserID: existing.ID, Status: existing.Status, Pending: true, Existing: true}, nil
		}
		return nil, ErrUserExists
	}
	u, sess, err := b.mgr.db.Register(accounts.RegisterRequest{
		Username: username, InviteCode: inviteCode, Platform: platform, IMUserID: imUserID,
		Nickname: nickname, IMAuto: true,
	})
	if err != nil {
		if errors.Is(err, accounts.ErrUserExists) {
			if existing, e := b.mgr.db.GetUserByUsername(username); e == nil && existing.Status == accounts.StatusPending && !existing.Disabled {
				if berr := b.bindPendingIdentity(existing, platform, imUserID, nickname); berr != nil {
					return nil, berr
				}
				return &IMRegisterResult{Username: existing.Username, UserID: existing.ID, Status: existing.Status, Pending: true, Existing: true}, nil
			}
			return nil, ErrUserExists
		}
		return nil, mapRegistrationErr(err)
	}
	if u.Status == accounts.StatusPending || sess == nil {
		// accounts.Register only binds active identities; bind pending ones too
		// so .auth login works right after an administrator approves them.
		if berr := b.bindPendingIdentity(u, platform, imUserID, nickname); berr != nil {
			_ = b.mgr.db.DeleteUser(u.Username)
			return nil, berr
		}
		return &IMRegisterResult{Username: u.Username, UserID: u.ID, Status: u.Status, Pending: true}, nil
	}
	// Active account: issue a one-time login link instead of returning the
	// session minted by Register.
	res := &IMRegisterResult{Username: u.Username, UserID: u.ID, Status: u.Status}
	if grant := b.issueDBLogin(platform, imUserID); grant != nil {
		res.Grant = grant
		res.LoginURL = grant.LoginURL
	}
	return res, nil
}

func (b *AuthBots) bindPendingIdentity(u *dbmodel.User, platform, imUserID, nickname string) error {
	if _, err := b.mgr.db.BindIMIdentity(u.ID, platform, imUserID, nickname); err != nil {
		if errors.Is(err, accounts.ErrIdentityBound) {
			return ErrAlreadyBound
		}
		return mapAccountErr(err)
	}
	return nil
}

func mapRegistrationErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, accounts.ErrRegistrationMode):
		return ErrRegistrationClosed
	case errors.Is(err, accounts.ErrInviteInvalid), errors.Is(err, accounts.ErrInviteExhausted):
		return ErrInviteCodeInvalid
	case errors.Is(err, accounts.ErrIdentityBound):
		return ErrAlreadyBound
	default:
		return mapAccountErr(err)
	}
}

// ---------------------------------------------------------------------------
// group management adapter
// ---------------------------------------------------------------------------

// GroupAgentInfo identifies the agent that owns a group bot.
type GroupAgentInfo struct {
	ID         uint   `json:"id"`
	Name       string `json:"name"`
	Platform   string `json:"platform"`
	Adapter    string `json:"adapter,omitempty"`
	BotID      string `json:"bot_id,omitempty"`
	MatchedBot bool   `json:"matched_bot"`
}

// ResolveGroupAgent finds the agent bound to (adapter/platform, botID) via
// agent_bots. If no bot is bound it falls back to the unique agent when there
// is exactly one; otherwise it returns a clear not-found/ambiguous error.
func (b *AuthBots) ResolveGroupAgent(adapter, botID string) (*GroupAgentInfo, error) {
	if !b.IsDB() {
		return nil, ErrGroupAgentNotFound
	}
	platform := normalizePlatform(adapter)
	botID = strings.TrimSpace(botID)
	gdb := b.mgr.db.DB()
	if botID != "" && platform != "" {
		var bots []dbmodel.AgentBot
		// Prefer an exact adapter+bot binding, then fall back to platform+bot.
		if err := gdb.Where("LOWER(adapter) = ? AND bot_id = ?", platform, botID).
			Order("id ASC").Find(&bots).Error; err != nil {
			return nil, err
		}
		if len(bots) == 0 {
			if err := gdb.Where("LOWER(platform) = ? AND bot_id = ?", platform, botID).
				Order("id ASC").Find(&bots).Error; err != nil {
				return nil, err
			}
		}
		if len(bots) > 1 {
			return nil, ErrGroupAgentAmbiguous
		}
		if len(bots) == 1 {
			var ag dbmodel.Agent
			if err := gdb.First(&ag, bots[0].AgentID).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return nil, ErrGroupAgentNotFound
				}
				return nil, err
			}
			return &GroupAgentInfo{
				ID: ag.ID, Name: ag.Name, Platform: normalizePlatform(bots[0].Platform),
				Adapter: bots[0].Adapter, BotID: bots[0].BotID, MatchedBot: true,
			}, nil
		}
	}
	var agents []dbmodel.Agent
	if err := gdb.Order("id ASC").Find(&agents).Error; err != nil {
		return nil, err
	}
	switch len(agents) {
	case 0:
		return nil, ErrGroupAgentNotFound
	case 1:
		return &GroupAgentInfo{
			ID: agents[0].ID, Name: agents[0].Name, Platform: platform,
			Adapter: normalizePlatform(adapter), BotID: botID, MatchedBot: false,
		}, nil
	default:
		return nil, ErrGroupAgentAmbiguous
	}
}

// GroupAdminGrant is a single-use group_admin token plus landing URLs.
type GroupAdminGrant struct {
	Token        string    `json:"token"`
	ExpiresAt    time.Time `json:"expiresAt"`
	Purpose      string    `json:"purpose"`
	LoginURL     string    `json:"loginUrl"`
	DirectURL    string    `json:"directUrl"`
	AgentID      uint      `json:"agentId"`
	AgentName    string    `json:"agentName"`
	Platform     string    `json:"platform"`
	GroupID      string    `json:"groupID"`
	Username     string    `json:"username"`
	UserID       uint      `json:"userId"`
	PlatformRole string    `json:"platformRole"`
	IsAgentAdmin bool      `json:"isAgentAdmin"`
	AgentRole    string    `json:"agentRole,omitempty"`
}

// IssueGroupAdminGrant mints a short-lived single-use group_admin token bound
// to the sender's wzai account and group scope. The token carries ScopeUserID
// so /api/auth/im-token/redeem can create a web session for the landing page.
func (b *AuthBots) IssueGroupAdminGrant(agentID uint, adapter, userID, platformRole, groupID string) (*GroupAdminGrant, error) {
	if !b.IsDB() {
		return nil, ErrRegistrationRequiresDB
	}
	platform, imUserID := canonicalIdentity(adapter, userID)
	groupID = strings.TrimSpace(groupID)
	platformRole = strings.ToLower(strings.TrimSpace(platformRole))
	if agentID == 0 || platform == "" || imUserID == "" || groupID == "" {
		return nil, fmt.Errorf("%w: agent, platform, im user id and group id required", accounts.ErrInvalidInput)
	}
	u, ident, err := resolveDBIdentity(b.mgr.db, platform, imUserID)
	if err != nil {
		if errors.Is(err, accounts.ErrNotFound) {
			return nil, ErrIdentityNotBound
		}
		return nil, err
	}
	if u.Disabled || u.Status == accounts.StatusPending || u.Status == accounts.StatusRejected {
		return nil, accounts.ErrUserPending
	}
	agView, err := b.mgr.db.GetAgent(agentID, 0, true)
	if err != nil {
		return nil, err
	}
	isAgentAdmin := u.IsRoot
	agentRole := ""
	if _, role, rerr := b.mgr.db.GetAgentRole(agentID, u.ID, u.IsRoot); rerr == nil {
		agentRole = role
		if role == accounts.RoleOwner || role == accounts.RoleAdmin {
			isAgentAdmin = true
		}
	}
	raw, tok, err := b.mgr.db.IssueToken(accounts.PurposeGroupAdmin, accounts.TokenScope{
		UserID: u.ID, AgentID: agentID, Platform: ident.Platform, GroupID: groupID,
	}, GroupAdminTokenTTL, map[string]any{
		"agent_id": agentID, "platform": ident.Platform, "group_id": groupID,
		"im_user_id": ident.IMUserID, "platform_role": platformRole,
	}, u.ID)
	if err != nil {
		return nil, err
	}
	base := b.baseURL()
	return &GroupAdminGrant{
		Token: raw, ExpiresAt: tok.ExpiresAt, Purpose: accounts.PurposeGroupAdmin,
		LoginURL: BuildIMAuthURL(base, raw), DirectURL: BuildGroupManageURL(base, agentID, ident.Platform, groupID),
		AgentID: agentID, AgentName: agView.Name, Platform: ident.Platform, GroupID: groupID,
		Username: u.Username, UserID: u.ID, PlatformRole: platformRole,
		IsAgentAdmin: isAgentAdmin, AgentRole: agentRole,
	}, nil
}

// VerifyGroupAdmin exposes internal/accounts.VerifyGroupAdmin through AuthBots.
func (b *AuthBots) VerifyGroupAdmin(agentID uint, platform, groupID, userID, platformRole string) (bool, string) {
	if !b.IsDB() {
		return false, ""
	}
	p, uid := canonicalIdentity(platform, userID)
	return b.mgr.db.VerifyGroupAdmin(agentID, p, strings.TrimSpace(groupID), uid, platformRole)
}
