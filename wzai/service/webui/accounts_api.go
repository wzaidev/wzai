package webui

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/wzai/wzai/internal/accounts"
	dbmodel "github.com/wzai/wzai/internal/db"
)

// ---------------------------------------------------------------------------
// helpers shared by the account/agent control-plane handlers
// ---------------------------------------------------------------------------

func (s *Service) currentAccount(r *http.Request) (*dbmodel.User, bool) {
	if s.accounts == nil {
		return nil, false
	}
	h := r.Header.Get("Authorization")
	const pre = "Bearer "
	if !strings.HasPrefix(h, pre) {
		return nil, false
	}
	return s.accounts.ValidateSession(strings.TrimPrefix(h, pre))
}

func (s *Service) requireAccount(w http.ResponseWriter, r *http.Request) (*dbmodel.User, bool) {
	if s.accounts == nil {
		writeErrorReq(w, r, 503, "database-backed accounts are not enabled")
		return nil, false
	}
	u, ok := s.currentAccount(r)
	if !ok {
		writeErrorReq(w, r, 401, "unauthorized")
		return nil, false
	}
	return u, true
}

func (s *Service) requireRootAccount(w http.ResponseWriter, r *http.Request) (*dbmodel.User, bool) {
	u, ok := s.requireAccount(w, r)
	if !ok {
		return nil, false
	}
	if !u.IsRoot {
		writeErrorReq(w, r, 403, "forbidden: root only")
		return nil, false
	}
	return u, true
}

func writeAccountErr(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case err == nil:
		return
	case errors.Is(err, accounts.ErrNotFound), errors.Is(err, accounts.ErrUserNotFound), errors.Is(err, accounts.ErrGroupNotFound):
		writeErrorReq(w, r, 404, err.Error())
	case errors.Is(err, accounts.ErrForbidden), errors.Is(err, accounts.ErrUserDisabled), errors.Is(err, accounts.ErrUserPending), errors.Is(err, accounts.ErrRegistrationMode), errors.Is(err, accounts.ErrQuotaExceeded):
		writeErrorReq(w, r, 403, err.Error())
	case errors.Is(err, accounts.ErrUnauthorized), errors.Is(err, accounts.ErrBadCredentials):
		writeErrorReq(w, r, 401, err.Error())
	case errors.Is(err, accounts.ErrTokenInvalid), errors.Is(err, accounts.ErrTokenUsed), errors.Is(err, accounts.ErrTokenExpired):
		writeErrorReq(w, r, 400, err.Error())
	case errors.Is(err, accounts.ErrInvalidInput), errors.Is(err, accounts.ErrInviteInvalid), errors.Is(err, accounts.ErrInviteExhausted):
		writeErrorReq(w, r, 400, err.Error())
	case errors.Is(err, accounts.ErrUserExists), errors.Is(err, accounts.ErrIdentityBound), errors.Is(err, accounts.ErrBotBound), errors.Is(err, accounts.ErrMemberExists), errors.Is(err, accounts.ErrSandboxExists), errors.Is(err, accounts.ErrRootImmutable), errors.Is(err, accounts.ErrLastOwner), errors.Is(err, accounts.ErrGroupInUse):
		writeErrorReq(w, r, 409, err.Error())
	default:
		writeErrorReq(w, r, 500, err.Error())
	}
}

func legacySession(s *accounts.Session) *tokenSession {
	if s == nil {
		return nil
	}
	return &tokenSession{Token: s.Token, UserName: s.UserName, CreatedAt: s.CreatedAt, ExpiresAt: s.ExpiresAt}
}

func decodeBody(r *http.Request, dst any) error {
	if r.Body == nil {
		return errors.New("empty body")
	}
	dec := json.NewDecoder(r.Body)
	return dec.Decode(dst)
}

func (s *Service) auditRequest(r *http.Request, actor *dbmodel.User, agentID uint, action, targetType, targetID string, detail any) {
	if s.accounts == nil {
		return
	}
	e := accounts.AuditEntry{
		AgentID: agentID, Action: action, TargetType: targetType, TargetID: targetID,
		Detail: detail, IP: clientIP(r),
	}
	if actor != nil {
		e.ActorID = actor.ID
		e.ActorName = actor.Username
	}
	s.accounts.Audit(e)
}

// verifyAccountPassword checks the caller's current password (second factor
// for sensitive reveals / root plaintext config edits).
func (s *Service) verifyAccountPassword(w http.ResponseWriter, r *http.Request, actor *dbmodel.User, password string) bool {
	if s.accounts == nil || actor == nil || !s.accounts.VerifyUserPassword(actor, password) {
		writeErrorReq(w, r, 403, "password confirmation required or invalid")
		return false
	}
	return true
}

// ---------------------------------------------------------------------------
// current user: /api/auth/me extensions
// ---------------------------------------------------------------------------

func (s *Service) accountsMeExtra(u *User) map[string]any {
	extra := map[string]any{
		"is_root":       u.Name == "root",
		"agents":        []any{},
		"im_identities": []any{},
	}
	if s.accounts == nil {
		ids := make([]map[string]any, 0, len(u.Bindings))
		for _, b := range u.Bindings {
			ids = append(ids, map[string]any{"platform": b.Adapter, "im_user_id": b.UserID, "nickname": b.Nickname})
		}
		extra["im_identities"] = ids
		return extra
	}
	row, err := s.accounts.GetUserByUsername(u.Name)
	if err != nil {
		return extra
	}
	extra["id"] = row.ID
	extra["is_root"] = row.IsRoot
	if agents, err := s.accounts.ListAgentsForUser(row.ID, row.IsRoot); err == nil {
		extra["agents"] = agents
	}
	if ids, err := s.accounts.ListIMIdentities(row.ID); err == nil {
		extra["im_identities"] = ids
	}
	return extra
}

// ---------------------------------------------------------------------------
// registration settings & invites (root only)
// ---------------------------------------------------------------------------

func (s *Service) apiRegistrationGet(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireRootAccount(w, r); !ok {
		return
	}
	row, err := s.accounts.GetRegistrationSettings()
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	writeJSONReq(w, r, row)
}

func (s *Service) apiRegistrationUpdate(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireRootAccount(w, r)
	if !ok {
		return
	}
	var body accounts.RegistrationSettings
	if err := decodeBody(r, &body); err != nil {
		badJSON(w, r, err)
		return
	}
	row, err := s.accounts.UpdateRegistrationSettings(body, actor.ID)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	s.auditRequest(r, actor, 0, "registration.settings.update", "registration_settings", "1", map[string]any{
		"mode": row.Mode, "require_approval": row.RequireApproval, "im_require_approval": row.IMRequireApproval,
		"default_group": row.DefaultGroup, "im_default_group": row.IMDefaultGroup,
	})
	writeJSONReq(w, r, row)
}

func (s *Service) apiInvitesList(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireRootAccount(w, r); !ok {
		return
	}
	rows, err := s.accounts.ListInvites()
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	writeJSONReq(w, r, rows)
}

func (s *Service) apiInvitesCreate(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireRootAccount(w, r)
	if !ok {
		return
	}
	var body struct {
		MaxUses   int        `json:"max_uses"`
		ExpiresAt *time.Time `json:"expires_at"`
		TTLHours  int        `json:"ttl_hours"`
		Note      string     `json:"note"`
	}
	if err := decodeBody(r, &body); err != nil {
		badJSON(w, r, err)
		return
	}
	expires := body.ExpiresAt
	if expires == nil && body.TTLHours > 0 {
		t := time.Now().Add(time.Duration(body.TTLHours) * time.Hour)
		expires = &t
	}
	row, err := s.accounts.CreateInvite(actor.ID, body.MaxUses, expires, body.Note)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	s.auditRequest(r, actor, 0, "invite.create", "invite_code", strconv.FormatUint(uint64(row.ID), 10), map[string]any{
		"max_uses": row.MaxUses, "note": row.Note,
	})
	writeJSONReq(w, r, row)
}

func (s *Service) apiInviteRevoke(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireRootAccount(w, r)
	if !ok {
		return
	}
	id, err := strconv.ParseUint(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErrorReq(w, r, 400, "invalid invite id")
		return
	}
	row, err := s.accounts.RevokeInvite(uint(id))
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	s.auditRequest(r, actor, 0, "invite.revoke", "invite_code", r.PathValue("id"), nil)
	writeJSONReq(w, r, row)
}

func (s *Service) apiInviteDelete(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireRootAccount(w, r)
	if !ok {
		return
	}
	id, err := strconv.ParseUint(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErrorReq(w, r, 400, "invalid invite id")
		return
	}
	if err := s.accounts.DeleteInvite(uint(id)); err != nil {
		writeAccountErr(w, r, err)
		return
	}
	s.auditRequest(r, actor, 0, "invite.delete", "invite_code", r.PathValue("id"), nil)
	writeJSONReq(w, r, map[string]any{"ok": true})
}

// ---------------------------------------------------------------------------
// register (DB mode) & one-time token redeem
// ---------------------------------------------------------------------------

func (s *Service) apiAuthRegisterDB(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Code       string `json:"code"`
		InviteCode string `json:"invite_code"`
		Username   string `json:"username"`
		Password   string `json:"password"`
		Platform   string `json:"platform"`
		IMUserID   string `json:"im_user_id"`
		Nickname   string `json:"nickname"`
		IMAuto     bool   `json:"im_auto"`
	}
	if err := decodeBody(r, &body); err != nil {
		badJSON(w, r, err)
		return
	}
	// Legacy bot registration code (.auth register) path still works in every
	// registration mode because the code itself was issued by root/bot.
	if strings.TrimSpace(body.Code) != "" {
		code, err := s.users.RedeemBotCode(body.Code)
		if err != nil {
			writeErrorReq(w, r, 403, "invalid or expired registration code")
			return
		}
		name := strings.TrimSpace(body.Username)
		if name == "" {
			name = code.Adapter + "_" + code.UserID
		}
		u, err := s.accounts.CreateUser(name, body.Password, "viewer")
		if err != nil {
			writeAccountErr(w, r, err)
			return
		}
		if _, berr := s.accounts.BindIMIdentity(u.ID, code.Adapter, code.UserID, code.Nickname); berr != nil {
			_ = s.accounts.DeleteUser(u.Username)
			writeAccountErr(w, r, berr)
			return
		}
		sess := s.users.CreateSession(u.Username, s.users.RotationForUser(u.Username))
		s.auditRequest(r, u, 0, "auth.register", "user", strconv.FormatUint(uint64(u.ID), 10), map[string]any{"via": "bot_code"})
		writeJSONReq(w, r, sessionView(sess, s.users.PermsForUser(u.Username), s.users.RotationForUser(u.Username)))
		return
	}
	req := accounts.RegisterRequest{
		Username: body.Username, Password: body.Password, InviteCode: body.InviteCode,
		Platform: body.Platform, IMUserID: body.IMUserID, Nickname: body.Nickname, IMAuto: body.IMAuto,
	}
	if strings.TrimSpace(req.Username) == "" && req.Platform != "" && req.IMUserID != "" {
		req.Username = req.Platform + "_" + req.IMUserID
	}
	u, sess, err := s.accounts.Register(req)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	if sess == nil {
		writeJSONReq(w, r, map[string]any{
			"status": u.Status,
			"user":   map[string]any{"id": u.ID, "name": u.Username, "status": u.Status},
		})
		return
	}
	writeJSONReq(w, r, sessionView(legacySession(sess), s.users.PermsForUser(u.Username), s.users.RotationForUser(u.Username)))
}

// apiAuthIMTokenRedeem redeems any one-time token, returning a session for
// im_login or onboarding guidance for the other purposes.
func (s *Service) apiAuthIMTokenRedeem(w http.ResponseWriter, r *http.Request) {
	if s.accounts == nil {
		writeErrorReq(w, r, 503, "database-backed accounts are not enabled")
		return
	}
	var body struct {
		Token string `json:"token"`
	}
	if err := decodeBody(r, &body); err != nil {
		badJSON(w, r, err)
		return
	}
	raw := strings.TrimSpace(body.Token)
	if raw == "" {
		writeErrorReq(w, r, 400, "token required")
		return
	}
	peek, err := s.accounts.PeekToken(raw)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	switch peek.Purpose {
	case accounts.PurposeIMLogin:
		sess, u, rerr := s.accounts.RedeemIMLoginToken(raw)
		if rerr != nil {
			writeAccountErr(w, r, rerr)
			return
		}
		view := sessionView(legacySession(sess), s.users.PermsForUser(u.Username), s.users.RotationForUser(u.Username))
		view["purpose"] = accounts.PurposeIMLogin
		view["guidance"] = map[string]any{"redirect": "/", "message": "signed in via IM one-time token"}
		writeJSONReq(w, r, view)
	case accounts.PurposeLinkIdentity:
		actor, ok := s.requireAccount(w, r)
		if !ok {
			return
		}
		ident, rerr := s.accounts.RedeemLinkIdentityToken(raw, actor)
		if rerr != nil {
			writeAccountErr(w, r, rerr)
			return
		}
		writeJSONReq(w, r, map[string]any{
			"purpose": accounts.PurposeLinkIdentity, "identity": ident,
			"guidance": map[string]any{"message": "IM identity linked to your account"},
		})
	case accounts.PurposeAgentInvite:
		actor, ok := s.requireAccount(w, r)
		if !ok {
			return
		}
		m, rerr := s.accounts.AcceptAgentInvite(raw, actor)
		if rerr != nil {
			writeAccountErr(w, r, rerr)
			return
		}
		writeJSONReq(w, r, map[string]any{
			"purpose": accounts.PurposeAgentInvite, "member": m,
			"guidance": map[string]any{"message": "agent invite accepted", "agent_id": m.AgentID, "role": m.Role},
		})
	case accounts.PurposeGroupAdmin:
		tok, rerr := s.accounts.RedeemToken(raw, accounts.PurposeGroupAdmin)
		if rerr != nil {
			writeAccountErr(w, r, rerr)
			return
		}
		payload := accounts.TokenPayload(tok)
		scope := map[string]any{
			"agent_id": tok.ScopeAgentID, "platform": tok.ScopePlatform, "group_id": tok.ScopeGroupID,
		}
		guidance := map[string]any{
			"message":  "group admin verified; use PUT /api/agents/{id}/groups/{platform}/{group_id} to configure the group",
			"agent_id": tok.ScopeAgentID, "platform": tok.ScopePlatform, "group_id": tok.ScopeGroupID,
		}
		for _, k := range []string{"im_user_id", "platform_role"} {
			if v, ok := payload[k]; ok {
				guidance[k] = v
			}
		}
		if tok.ScopeAgentID != 0 && tok.ScopePlatform != "" && tok.ScopeGroupID != "" {
			guidance["redirect"] = "/agents/" + strconv.FormatUint(uint64(tok.ScopeAgentID), 10) +
				"/groups/" + tok.ScopePlatform + "/" + tok.ScopeGroupID
		}
		// Tokens minted by the IM command layer carry ScopeUserID. Redeem them
		// into a web session as well so the landing page can log the group
		// admin in and continue to the group management page.
		if tok.ScopeUserID != 0 && s.users != nil {
			if u, uerr := s.accounts.GetUserByID(tok.ScopeUserID); uerr == nil &&
				!u.Disabled && u.Status == accounts.StatusActive {
				if sess, serr := s.accounts.CreateSession(u.Username, s.users.RotationForUser(u.Username)); serr == nil {
					view := sessionView(legacySession(sess), s.users.PermsForUser(u.Username), s.users.RotationForUser(u.Username))
					view["purpose"] = accounts.PurposeGroupAdmin
					view["scope"] = scope
					view["payload"] = payload
					view["guidance"] = guidance
					view["agent_id"] = tok.ScopeAgentID
					view["platform"] = tok.ScopePlatform
					view["group_id"] = tok.ScopeGroupID
					writeJSONReq(w, r, view)
					return
				}
			}
		}
		writeJSONReq(w, r, map[string]any{
			"purpose":  accounts.PurposeGroupAdmin,
			"scope":    scope,
			"payload":  payload,
			"guidance": guidance,
			"agent_id": tok.ScopeAgentID,
			"platform": tok.ScopePlatform,
			"group_id": tok.ScopeGroupID,
		})
	case accounts.PurposeBotRegister:
		writeErrorReq(w, r, 400, "bot_register tokens must be redeemed via POST /api/auth/register with code")
	case accounts.PurposeRevealSecret:
		tok, rerr := s.accounts.RedeemToken(raw, accounts.PurposeRevealSecret)
		if rerr != nil {
			writeAccountErr(w, r, rerr)
			return
		}
		writeJSONReq(w, r, map[string]any{
			"purpose": accounts.PurposeRevealSecret,
			"scope": map[string]any{
				"agent_id": tok.ScopeAgentID, "platform": tok.ScopePlatform, "group_id": tok.ScopeGroupID,
			},
			"payload":  accounts.TokenPayload(tok),
			"guidance": map[string]any{"message": "secret reveal token redeemed"},
		})
	default:
		tok, rerr := s.accounts.RedeemToken(raw, peek.Purpose)
		if rerr != nil {
			writeAccountErr(w, r, rerr)
			return
		}
		writeJSONReq(w, r, map[string]any{"purpose": tok.Purpose, "payload": accounts.TokenPayload(tok)})
	}
}

// ---------------------------------------------------------------------------
// account management (root or admin permission)
// ---------------------------------------------------------------------------

func (s *Service) apiUserGet(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAccount(w, r); !ok {
		return
	}
	target, err := s.accounts.FindUser(r.PathValue("id"))
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	ids, _ := s.accounts.ListIMIdentities(target.ID)
	hasPassword := target.PasswordHash != ""
	target.PasswordHash = ""
	writeJSONReq(w, r, map[string]any{
		"id": target.ID, "username": target.Username, "name": target.Username,
		"display_name": target.DisplayName, "group": target.GroupName,
		"is_root": target.IsRoot, "disabled": target.Disabled, "status": target.Status,
		"created_at": target.CreatedAt, "updated_at": target.UpdatedAt, "last_login_at": target.LastLoginAt,
		"has_password": hasPassword, "im_identities": ids,
	})
}

func (s *Service) apiUserPatch(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	target, err := s.accounts.FindUser(r.PathValue("id"))
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	if target.IsRoot && !actor.IsRoot {
		writeErrorReq(w, r, 403, "forbidden: cannot modify root")
		return
	}
	var body struct {
		DisplayName string  `json:"display_name"`
		Group       *string `json:"group"`
		Role        *string `json:"role"`
		Password    string  `json:"password"`
		Disabled    *bool   `json:"disabled"`
		Status      *string `json:"status"`
		IsRoot      *bool   `json:"is_root"`
	}
	if err := decodeBody(r, &body); err != nil {
		badJSON(w, r, err)
		return
	}
	changed := []string{}
	if body.Password != "" {
		if err := s.accounts.SetPassword(target.Username, body.Password); err != nil {
			writeAccountErr(w, r, err)
			return
		}
		changed = append(changed, "password")
	}
	if body.Disabled != nil {
		if *body.Disabled && target.IsRoot {
			writeErrorReq(w, r, 409, "root cannot be disabled")
			return
		}
		if _, err := s.accounts.SetUserDisabled(target.ID, *body.Disabled); err != nil {
			writeAccountErr(w, r, err)
			return
		}
		changed = append(changed, "disabled")
	}
	if body.Status != nil {
		if _, err := s.accounts.SetUserStatus(target.ID, *body.Status); err != nil {
			writeAccountErr(w, r, err)
			return
		}
		changed = append(changed, "status")
	}
	if body.IsRoot != nil {
		if !actor.IsRoot {
			writeErrorReq(w, r, 403, "forbidden: only root may change root flag")
			return
		}
		if _, err := s.accounts.SetUserRoot(target.ID, *body.IsRoot, actor); err != nil {
			writeAccountErr(w, r, err)
			return
		}
		changed = append(changed, "is_root")
	}
	group := body.Group
	if group == nil {
		group = body.Role
	}
	var displayName *string
	if body.DisplayName != "" {
		displayName = &body.DisplayName
	}
	if group != nil || displayName != nil {
		if _, err := s.accounts.UpdateUserProfile(target.ID, displayName, group, actor); err != nil {
			writeAccountErr(w, r, err)
			return
		}
		if group != nil {
			changed = append(changed, "role")
		}
		if displayName != nil {
			changed = append(changed, "display_name")
		}
	}
	s.auditRequest(r, actor, 0, "user.update", "user", strconv.FormatUint(uint64(target.ID), 10), map[string]any{
		"username": target.Username, "changed": changed,
	})
	updated, err := s.accounts.GetUserByID(target.ID)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	updated.PasswordHash = ""
	writeJSONReq(w, r, map[string]any{
		"id": updated.ID, "username": updated.Username, "display_name": updated.DisplayName,
		"group": updated.GroupName, "is_root": updated.IsRoot, "disabled": updated.Disabled, "status": updated.Status,
	})
}

func (s *Service) apiUserSetDisabled(disabled bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		actor, ok := s.requireAccount(w, r)
		if !ok {
			return
		}
		target, err := s.accounts.FindUser(r.PathValue("id"))
		if err != nil {
			writeAccountErr(w, r, err)
			return
		}
		if target.IsRoot && !actor.IsRoot {
			writeErrorReq(w, r, 403, "forbidden: cannot modify root")
			return
		}
		if actor.ID == target.ID && disabled {
			writeErrorReq(w, r, 409, "cannot disable your own account")
			return
		}
		u, err := s.accounts.SetUserDisabled(target.ID, disabled)
		if err != nil {
			writeAccountErr(w, r, err)
			return
		}
		action := "user.enable"
		if disabled {
			action = "user.disable"
		}
		s.auditRequest(r, actor, 0, action, "user", strconv.FormatUint(uint64(u.ID), 10), map[string]any{"username": u.Username})
		writeJSONReq(w, r, map[string]any{"ok": true, "id": u.ID, "username": u.Username, "disabled": u.Disabled})
	}
}

func (s *Service) apiUserApprove(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	target, err := s.accounts.FindUser(r.PathValue("id"))
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	var body struct {
		Status string `json:"status"`
	}
	_ = decodeBody(r, &body)
	status := body.Status
	if status == "" {
		status = accounts.StatusActive
	}
	u, err := s.accounts.SetUserStatus(target.ID, status)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	s.auditRequest(r, actor, 0, "user.approve", "user", strconv.FormatUint(uint64(u.ID), 10), map[string]any{"username": u.Username, "status": status})
	writeJSONReq(w, r, map[string]any{"ok": true, "id": u.ID, "status": u.Status})
}

func (s *Service) apiUserResetPassword(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	target, err := s.accounts.FindUser(r.PathValue("id"))
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	if target.IsRoot && !actor.IsRoot {
		writeErrorReq(w, r, 403, "forbidden: cannot modify root")
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	if err := decodeBody(r, &body); err != nil {
		badJSON(w, r, err)
		return
	}
	if body.Password == "" {
		writeErrorReq(w, r, 400, "password required")
		return
	}
	if err := s.accounts.SetPassword(target.Username, body.Password); err != nil {
		writeAccountErr(w, r, err)
		return
	}
	s.auditRequest(r, actor, 0, "user.reset_password", "user", strconv.FormatUint(uint64(target.ID), 10), map[string]any{"username": target.Username})
	writeJSONReq(w, r, map[string]any{"ok": true})
}

func (s *Service) apiUserIMList(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAccount(w, r); !ok {
		return
	}
	target, err := s.accounts.FindUser(r.PathValue("id"))
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	ids, err := s.accounts.ListIMIdentities(target.ID)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	writeJSONReq(w, r, ids)
}

func (s *Service) apiUserIMBind(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	target, err := s.accounts.FindUser(r.PathValue("id"))
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	var body struct {
		Platform string `json:"platform"`
		IMUserID string `json:"im_user_id"`
		Nickname string `json:"nickname"`
	}
	if err := decodeBody(r, &body); err != nil {
		badJSON(w, r, err)
		return
	}
	ident, err := s.accounts.BindIMIdentity(target.ID, body.Platform, body.IMUserID, body.Nickname)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	s.auditRequest(r, actor, 0, "user.im_bind", "im_identity", body.Platform+":"+body.IMUserID, map[string]any{"user_id": target.ID})
	writeJSONReq(w, r, ident)
}

func (s *Service) apiUserIMUnbind(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	target, err := s.accounts.FindUser(r.PathValue("id"))
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	platform := r.PathValue("platform")
	imUserID := r.PathValue("imUserID")
	ident, ferr := s.accounts.FindIMIdentity(platform, imUserID)
	if ferr != nil {
		writeAccountErr(w, r, ferr)
		return
	}
	if ident.UserID != target.ID {
		writeErrorReq(w, r, 404, "identity does not belong to this user")
		return
	}
	if err := s.accounts.AdminUnbindIMIdentity(platform, imUserID); err != nil {
		writeAccountErr(w, r, err)
		return
	}
	s.auditRequest(r, actor, 0, "user.im_unbind", "im_identity", platform+":"+imUserID, map[string]any{"user_id": target.ID})
	writeJSONReq(w, r, map[string]any{"ok": true})
}

// ---------------------------------------------------------------------------
// self-service IM identity binding / merging
// ---------------------------------------------------------------------------

func (s *Service) apiMeIMList(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	ids, err := s.accounts.ListIMIdentities(actor.ID)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	writeJSONReq(w, r, ids)
}

func (s *Service) apiMeIMBind(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	var body struct {
		Platform string `json:"platform"`
		IMUserID string `json:"im_user_id"`
		Nickname string `json:"nickname"`
		Token    string `json:"token"`
	}
	if err := decodeBody(r, &body); err != nil {
		badJSON(w, r, err)
		return
	}
	if strings.TrimSpace(body.Token) != "" {
		ident, err := s.accounts.RedeemLinkIdentityToken(body.Token, actor)
		if err != nil {
			writeAccountErr(w, r, err)
			return
		}
		writeJSONReq(w, r, ident)
		return
	}
	ident, err := s.accounts.BindIMIdentity(actor.ID, body.Platform, body.IMUserID, body.Nickname)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	writeJSONReq(w, r, ident)
}

func (s *Service) apiMeIMUnbind(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	platform := r.PathValue("platform")
	imUserID := r.PathValue("imUserID")
	if err := s.accounts.UnbindIMIdentity(actor.ID, platform, imUserID); err != nil {
		writeAccountErr(w, r, err)
		return
	}
	writeJSONReq(w, r, map[string]any{"ok": true})
}

func (s *Service) apiMeIMMerge(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	var body struct {
		Platform string `json:"platform"`
		IMUserID string `json:"im_user_id"`
		Nickname string `json:"nickname"`
		Token    string `json:"token"`
	}
	if err := decodeBody(r, &body); err != nil {
		badJSON(w, r, err)
		return
	}
	if strings.TrimSpace(body.Token) != "" {
		tok, err := s.accounts.PeekToken(body.Token)
		if err != nil {
			writeAccountErr(w, r, err)
			return
		}
		if tok.Purpose != accounts.PurposeLinkIdentity {
			writeErrorReq(w, r, 400, "token purpose must be link_identity")
			return
		}
		if tok.ScopeUserID != 0 && tok.ScopeUserID != actor.ID {
			writeErrorReq(w, r, 403, "token belongs to another user")
			return
		}
		payload := accounts.TokenPayload(tok)
		if p, _ := payload["platform"].(string); p != "" {
			body.Platform = p
		}
		if id, _ := payload["im_user_id"].(string); id != "" {
			body.IMUserID = id
		}
		if nick, _ := payload["nickname"].(string); nick != "" {
			body.Nickname = nick
		}
		if _, err := s.accounts.RedeemToken(body.Token, accounts.PurposeLinkIdentity); err != nil {
			writeAccountErr(w, r, err)
			return
		}
	}
	ident, err := s.accounts.MergeIMIdentity(actor.ID, body.Platform, body.IMUserID, body.Nickname)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	writeJSONReq(w, r, ident)
}

// ---------------------------------------------------------------------------
// audit logs
// ---------------------------------------------------------------------------

func (s *Service) apiAuditLogs(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	filter := accounts.AuditFilter{Action: q.Get("action")}
	if v := q.Get("limit"); v != "" {
		filter.Limit, _ = strconv.Atoi(v)
	}
	if v := q.Get("offset"); v != "" {
		filter.Offset, _ = strconv.Atoi(v)
	}
	if v := q.Get("actor_id"); v != "" {
		id, _ := strconv.ParseUint(v, 10, 64)
		filter.ActorID = uint(id)
	}
	if v := q.Get("agent_id"); v != "" {
		id, _ := strconv.ParseUint(v, 10, 64)
		filter.AgentID = uint(id)
		if !actor.IsRoot {
			if _, _, err := s.accounts.GetAgentRole(uint(id), actor.ID, false); err != nil {
				writeErrorReq(w, r, 403, "forbidden")
				return
			}
		}
	}
	if actor.IsRoot {
		rows, err := s.accounts.ListAuditLogs(filter)
		if err != nil {
			writeAccountErr(w, r, err)
			return
		}
		writeJSONReq(w, r, rows)
		return
	}
	agents, err := s.accounts.ListAgentsForUser(actor.ID, false)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	ids := make([]uint, 0, len(agents))
	for _, a := range agents {
		if a.Role == accounts.RoleOwner || a.Role == accounts.RoleAdmin {
			ids = append(ids, a.ID)
		}
	}
	rows, err := s.accounts.ListAuditLogsScoped(actor.ID, ids, filter)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	writeJSONReq(w, r, rows)
}

// ---------------------------------------------------------------------------
// global policies & quotas (root only)
// ---------------------------------------------------------------------------

func (s *Service) apiPolicyGet(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireRootAccount(w, r); !ok {
		return
	}
	value, err := s.accounts.GetPolicy(r.PathValue("key"))
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	writeJSONReq(w, r, map[string]any{"key": r.PathValue("key"), "value": value})
}

func (s *Service) apiPolicyPut(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireRootAccount(w, r)
	if !ok {
		return
	}
	key := r.PathValue("key")
	var body map[string]any
	if err := decodeBody(r, &body); err != nil {
		badJSON(w, r, err)
		return
	}
	if err := s.accounts.SetPolicy(key, body, actor.ID); err != nil {
		writeAccountErr(w, r, err)
		return
	}
	s.auditRequest(r, actor, 0, "policy.update", "policy", key, map[string]any{"keys": mapKeys(body)})
	writeJSONReq(w, r, map[string]any{"ok": true, "key": key, "value": body})
}

func mapKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
