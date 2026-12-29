package webui

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"fmt"

	"github.com/wzai/wzai/internal/accounts"
	dbmodel "github.com/wzai/wzai/internal/db"
)

func pathUint(r *http.Request, name string) (uint, bool) {
	v, err := strconv.ParseUint(r.PathValue(name), 10, 64)
	if err != nil || v == 0 {
		return 0, false
	}
	return uint(v), true
}

// ---------------------------------------------------------------------------
// agents CRUD
// ---------------------------------------------------------------------------

func (s *Service) apiAgentsList(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	all := false
	if actor.IsRoot {
		q := strings.ToLower(r.URL.Query().Get("all"))
		all = q == "" || q == "1" || q == "true"
	}
	views, err := s.accounts.ListAgentsForUser(actor.ID, actor.IsRoot && all)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	if actor.IsRoot && !all {
		// root asked for only their own memberships
		filtered := make([]accounts.AgentView, 0)
		for _, v := range views {
			if v.OwnerUserID == actor.ID {
				filtered = append(filtered, v)
			}
		}
		views = filtered
	}
	for i := range views {
		if st := s.agentStatus(views[i].ID); st != nil {
			views[i].Runtime = st
		}
	}
	writeJSONReq(w, r, views)
}

func (s *Service) apiAgentsCreate(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	var body struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		Config      map[string]any `json:"config"`
	}
	if err := decodeBody(r, &body); err != nil {
		badJSON(w, r, err)
		return
	}
	agent, err := s.accounts.CreateAgent(actor.ID, body.Name, body.Description, body.Config)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	s.auditRequest(r, actor, agent.ID, "agent.create", "agent", strconv.FormatUint(uint64(agent.ID), 10), map[string]any{"name": body.Name})
	view, err := s.accounts.GetAgent(agent.ID, actor.ID, actor.IsRoot)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	writeJSONReq(w, r, view)
}

func (s *Service) apiAgentGet(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	id, ok := pathUint(r, "id")
	if !ok {
		writeErrorReq(w, r, 400, "invalid agent id")
		return
	}
	v, err := s.accounts.GetAgent(id, actor.ID, actor.IsRoot)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	writeJSONReq(w, r, v)
}

func (s *Service) apiAgentPatch(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	id, ok := pathUint(r, "id")
	if !ok {
		writeErrorReq(w, r, 400, "invalid agent id")
		return
	}
	var body struct {
		Name            *string        `json:"name"`
		Description     *string        `json:"description"`
		Config          map[string]any `json:"config"`
		Password        string         `json:"password"`
		ConfirmPassword string         `json:"confirm_password"`
	}
	if err := decodeBody(r, &body); err != nil {
		badJSON(w, r, err)
		return
	}
	pw := body.Password
	if pw == "" {
		pw = body.ConfirmPassword
	}
	// Root editing plaintext secrets in an agent config requires a second
	// factor (current password) and is audited.
	if actor.IsRoot && body.Config != nil && accounts.HasSensitiveKeys(body.Config) {
		if !s.verifyAccountPassword(w, r, actor, pw) {
			return
		}
	}
	updated, err := s.accounts.UpdateAgent(id, actor, accounts.AgentPatch{Name: body.Name, Description: body.Description, Config: body.Config})
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	s.auditRequest(r, actor, id, "agent.update", "agent", strconv.FormatUint(uint64(id), 10), map[string]any{
		"name": updated.Name, "sensitive_config": body.Config != nil && accounts.HasSensitiveKeys(body.Config),
	})
	v, err := s.accounts.GetAgent(id, actor.ID, actor.IsRoot)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	writeJSONReq(w, r, v)
}

func (s *Service) apiAgentDelete(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	id, ok := pathUint(r, "id")
	if !ok {
		writeErrorReq(w, r, 400, "invalid agent id")
		return
	}
	if err := s.accounts.DeleteAgent(id, actor); err != nil {
		writeAccountErr(w, r, err)
		return
	}
	s.auditRequest(r, actor, id, "agent.delete", "agent", strconv.FormatUint(uint64(id), 10), nil)
	writeJSONReq(w, r, map[string]any{"ok": true})
}

func (s *Service) apiAgentRevealConfig(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	id, ok := pathUint(r, "id")
	if !ok {
		writeErrorReq(w, r, 400, "invalid agent id")
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	if err := decodeBody(r, &body); err != nil {
		badJSON(w, r, err)
		return
	}
	if !s.verifyAccountPassword(w, r, actor, body.Password) {
		return
	}
	v, err := s.accounts.RevealAgent(id, actor.ID, actor.IsRoot)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	s.auditRequest(r, actor, id, "agent.config.reveal", "agent", strconv.FormatUint(uint64(id), 10), map[string]any{"actor": actor.Username})
	writeJSONReq(w, r, v)
}

// ---------------------------------------------------------------------------
// members / invites / transfer
// ---------------------------------------------------------------------------

func (s *Service) apiAgentMembersList(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	id, ok := pathUint(r, "id")
	if !ok {
		writeErrorReq(w, r, 400, "invalid agent id")
		return
	}
	members, err := s.accounts.ListMembers(id, actor.ID, actor.IsRoot)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	writeJSONReq(w, r, members)
}

func (s *Service) apiAgentMembersAdd(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	id, ok := pathUint(r, "id")
	if !ok {
		writeErrorReq(w, r, 400, "invalid agent id")
		return
	}
	var body struct {
		UserID   string `json:"user_id"`
		User     string `json:"user"`
		Username string `json:"username"`
		Role     string `json:"role"`
	}
	if err := decodeBody(r, &body); err != nil {
		badJSON(w, r, err)
		return
	}
	ref := body.UserID
	if ref == "" {
		ref = body.Username
	}
	if ref == "" {
		ref = body.User
	}
	if body.Role == "" {
		body.Role = accounts.RoleViewer
	}
	m, err := s.accounts.AddMember(id, actor, ref, body.Role)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	s.auditRequest(r, actor, id, "agent.member.add", "user", strconv.FormatUint(uint64(m.UserID), 10), map[string]any{"role": m.Role})
	writeJSONReq(w, r, m)
}

func (s *Service) apiAgentMemberUpdate(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	id, ok := pathUint(r, "id")
	if !ok {
		writeErrorReq(w, r, 400, "invalid agent id")
		return
	}
	target, ok := pathUint(r, "userID")
	if !ok {
		writeErrorReq(w, r, 400, "invalid user id")
		return
	}
	var body struct {
		Role string `json:"role"`
	}
	if err := decodeBody(r, &body); err != nil {
		badJSON(w, r, err)
		return
	}
	m, err := s.accounts.UpdateMemberRole(id, actor, target, body.Role)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	s.auditRequest(r, actor, id, "agent.member.update", "user", strconv.FormatUint(uint64(target), 10), map[string]any{"role": m.Role})
	writeJSONReq(w, r, m)
}

func (s *Service) apiAgentMemberDelete(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	id, ok := pathUint(r, "id")
	if !ok {
		writeErrorReq(w, r, 400, "invalid agent id")
		return
	}
	target, ok := pathUint(r, "userID")
	if !ok {
		writeErrorReq(w, r, 400, "invalid user id")
		return
	}
	if err := s.accounts.RemoveMember(id, actor, target); err != nil {
		writeAccountErr(w, r, err)
		return
	}
	s.auditRequest(r, actor, id, "agent.member.remove", "user", strconv.FormatUint(uint64(target), 10), nil)
	writeJSONReq(w, r, map[string]any{"ok": true})
}

func (s *Service) apiAgentTransfer(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	id, ok := pathUint(r, "id")
	if !ok {
		writeErrorReq(w, r, 400, "invalid agent id")
		return
	}
	var body struct {
		UserID   string `json:"user_id"`
		Username string `json:"username"`
		User     string `json:"user"`
	}
	if err := decodeBody(r, &body); err != nil {
		badJSON(w, r, err)
		return
	}
	ref := body.UserID
	if ref == "" {
		ref = body.Username
	}
	if ref == "" {
		ref = body.User
	}
	updated, err := s.accounts.TransferOwnership(id, actor, ref)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	s.auditRequest(r, actor, id, "agent.transfer", "agent", strconv.FormatUint(uint64(id), 10), map[string]any{"new_owner": updated.OwnerUserID})
	v, err := s.accounts.GetAgent(id, actor.ID, actor.IsRoot)
	if err != nil {
		// The previous owner may now be only an admin; fall back to a fresh view.
		writeJSONReq(w, r, map[string]any{"ok": true, "owner_user_id": updated.OwnerUserID})
		return
	}
	writeJSONReq(w, r, v)
}

func (s *Service) apiAgentInviteCreate(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	id, ok := pathUint(r, "id")
	if !ok {
		writeErrorReq(w, r, 400, "invalid agent id")
		return
	}
	var body struct {
		Role       string `json:"role"`
		TTLSeconds int    `json:"ttl_seconds"`
	}
	_ = decodeBody(r, &body)
	if body.Role == "" {
		body.Role = accounts.RoleViewer
	}
	raw, tok, err := s.accounts.CreateAgentInvite(id, actor, body.Role, time.Duration(body.TTLSeconds)*time.Second)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	s.auditRequest(r, actor, id, "agent.invite.create", "agent", strconv.FormatUint(uint64(id), 10), map[string]any{"role": body.Role})
	writeJSONReq(w, r, map[string]any{
		"token": raw, "purpose": tok.Purpose, "role": body.Role,
		"expires_at": tok.ExpiresAt, "agent_id": id,
	})
}

func (s *Service) apiAgentInviteAccept(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	var body struct {
		Token string `json:"token"`
	}
	if err := decodeBody(r, &body); err != nil {
		badJSON(w, r, err)
		return
	}
	m, err := s.accounts.AcceptAgentInvite(body.Token, actor)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	s.auditRequest(r, actor, m.AgentID, "agent.invite.accept", "user", strconv.FormatUint(uint64(actor.ID), 10), map[string]any{"role": m.Role})
	writeJSONReq(w, r, m)
}

// ---------------------------------------------------------------------------
// agent bots
// ---------------------------------------------------------------------------

func (s *Service) apiAgentBotsList(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	id, ok := pathUint(r, "id")
	if !ok {
		writeErrorReq(w, r, 400, "invalid agent id")
		return
	}
	bots, err := s.accounts.ListAgentBots(id, actor.ID, actor.IsRoot)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	if st := s.agentStatus(id); st != nil {
		onlineByBot := map[string]bool{}
		if list, ok := st["bots"].([]map[string]any); ok {
			for _, b := range list {
				key := fmt.Sprint(b["adapter"]) + "\x00" + fmt.Sprint(b["bot_id"])
				online, _ := b["online"].(bool)
				onlineByBot[key] = online
			}
		}
		for i := range bots {
			key := strings.ToLower(strings.TrimSpace(bots[i].Adapter)) + "\x00" + strings.TrimSpace(bots[i].BotID)
			bots[i].Runtime = map[string]any{
				"online":       onlineByBot[key],
				"agent_online": st["online"],
			}
		}
	}
	writeJSONReq(w, r, bots)
}

func (s *Service) apiAgentBotsAdd(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	id, ok := pathUint(r, "id")
	if !ok {
		writeErrorReq(w, r, 400, "invalid agent id")
		return
	}
	var body struct {
		Adapter  string         `json:"adapter"`
		Platform string         `json:"platform"`
		BotID    string         `json:"bot_id"`
		Config   map[string]any `json:"config"`
		Enabled  *bool          `json:"enabled"`
	}
	if err := decodeBody(r, &body); err != nil {
		badJSON(w, r, err)
		return
	}
	enabled := true
	if body.Enabled != nil {
		enabled = *body.Enabled
	}
	v, err := s.accounts.AddAgentBot(id, actor, body.Adapter, body.Platform, body.BotID, body.Config, enabled)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	s.auditRequest(r, actor, id, "agent.bot.bind", "agent_bot", strconv.FormatUint(uint64(v.ID), 10), map[string]any{"adapter": v.Adapter, "platform": v.Platform, "bot_id": v.BotID})
	writeJSONReq(w, r, v)
}

func (s *Service) apiAgentBotUpdate(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	id, ok := pathUint(r, "id")
	if !ok {
		writeErrorReq(w, r, 400, "invalid agent id")
		return
	}
	botID, ok := pathUint(r, "botID")
	if !ok {
		writeErrorReq(w, r, 400, "invalid bot binding id")
		return
	}
	var body struct {
		Config  map[string]any `json:"config"`
		Enabled *bool          `json:"enabled"`
	}
	if err := decodeBody(r, &body); err != nil {
		badJSON(w, r, err)
		return
	}
	v, err := s.accounts.UpdateAgentBot(id, botID, actor, body.Config, body.Enabled)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	s.auditRequest(r, actor, id, "agent.bot.update", "agent_bot", strconv.FormatUint(uint64(botID), 10), nil)
	writeJSONReq(w, r, v)
}

func (s *Service) apiAgentBotDelete(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	id, ok := pathUint(r, "id")
	if !ok {
		writeErrorReq(w, r, 400, "invalid agent id")
		return
	}
	botID, ok := pathUint(r, "botID")
	if !ok {
		writeErrorReq(w, r, 400, "invalid bot binding id")
		return
	}
	if err := s.accounts.DeleteAgentBot(id, botID, actor); err != nil {
		writeAccountErr(w, r, err)
		return
	}
	s.auditRequest(r, actor, id, "agent.bot.unbind", "agent_bot", strconv.FormatUint(uint64(botID), 10), nil)
	writeJSONReq(w, r, map[string]any{"ok": true})
}

// ---------------------------------------------------------------------------
// group settings
// ---------------------------------------------------------------------------

// groupAdminProof resolves whether the caller is a verified group admin via a
// group_admin one-time token, or an IM identity bound to the caller carrying
// platform_role owner/admin.
func (s *Service) groupAdminProof(r *http.Request, actor *dbmodel.User, agentID uint, platform, groupID, token, imUserID, platformRole string) bool {
	if strings.TrimSpace(token) != "" {
		tok, err := s.accounts.PeekToken(token)
		if err != nil || tok.Purpose != accounts.PurposeGroupAdmin {
			return false
		}
		if tok.ScopeAgentID != agentID || tok.ScopePlatform != platform || tok.ScopeGroupID != groupID {
			return false
		}
		payload := accounts.TokenPayload(tok)
		if _, err := s.accounts.RedeemToken(token, accounts.PurposeGroupAdmin); err != nil {
			return false
		}
		ok, _ := s.accounts.VerifyGroupAdmin(agentID, platform, groupID, strconvFormatAny(payload["im_user_id"]), strconvFormatAny(payload["platform_role"]))
		return ok
	}
	if strings.TrimSpace(imUserID) == "" || strings.TrimSpace(platformRole) == "" {
		return false
	}
	u, _, err := s.accounts.ResolveIMIdentity(platform, imUserID)
	if err != nil || u.ID != actor.ID {
		return false
	}
	ok, _ := s.accounts.VerifyGroupAdmin(agentID, platform, groupID, imUserID, platformRole)
	return ok
}

func strconvFormatAny(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func (s *Service) apiAgentGroupsList(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	id, ok := pathUint(r, "id")
	if !ok {
		writeErrorReq(w, r, 400, "invalid agent id")
		return
	}
	rows, err := s.accounts.ListGroupSettings(id, actor.ID, actor.IsRoot)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	writeJSONReq(w, r, rows)
}

func (s *Service) apiAgentGroupGet(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	id, ok := pathUint(r, "id")
	if !ok {
		writeErrorReq(w, r, 400, "invalid agent id")
		return
	}
	platform := r.PathValue("platform")
	groupID := r.PathValue("groupID")
	q := r.URL.Query()
	proof := s.groupAdminProof(r, actor, id, platform, groupID, q.Get("token"), q.Get("im_user_id"), q.Get("platform_role"))
	v, err := s.accounts.GetGroupSetting(id, platform, groupID, actor, proof)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	writeJSONReq(w, r, v)
}

func (s *Service) apiAgentGroupPut(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	id, ok := pathUint(r, "id")
	if !ok {
		writeErrorReq(w, r, 400, "invalid agent id")
		return
	}
	platform := r.PathValue("platform")
	groupID := r.PathValue("groupID")
	var body struct {
		Settings     map[string]any            `json:"settings"`
		Model        *accounts.GroupModelInput `json:"model"`
		Token        string                    `json:"token"`
		IMUserID     string                    `json:"im_user_id"`
		PlatformRole string                    `json:"platform_role"`
	}
	if err := decodeBody(r, &body); err != nil {
		badJSON(w, r, err)
		return
	}
	proof := s.groupAdminProof(r, actor, id, platform, groupID, body.Token, body.IMUserID, body.PlatformRole)
	// Never let a caller write plaintext model api_key through the masked
	// placeholder path without identifying the group admin/agent admin.
	v, err := s.accounts.UpsertGroupSetting(id, platform, groupID, actor, proof, accounts.GroupSettingInput{
		Settings: body.Settings, Model: body.Model,
	})
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	s.auditRequest(r, actor, id, "group_setting.update", "group_setting", platform+":"+groupID, map[string]any{
		"version": v.Version, "group_admin_proof": proof,
	})
	writeJSONReq(w, r, v)
}

func (s *Service) apiAgentGroupDelete(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	id, ok := pathUint(r, "id")
	if !ok {
		writeErrorReq(w, r, 400, "invalid agent id")
		return
	}
	platform := r.PathValue("platform")
	groupID := r.PathValue("groupID")
	q := r.URL.Query()
	proof := s.groupAdminProof(r, actor, id, platform, groupID, q.Get("token"), q.Get("im_user_id"), q.Get("platform_role"))
	if err := s.accounts.DeleteGroupSetting(id, platform, groupID, actor, proof); err != nil {
		writeAccountErr(w, r, err)
		return
	}
	s.auditRequest(r, actor, id, "group_setting.delete", "group_setting", platform+":"+groupID, nil)
	writeJSONReq(w, r, map[string]any{"ok": true})
}

func (s *Service) apiAgentGroupVerifyAdmin(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAccount(w, r); !ok {
		return
	}
	id, ok := pathUint(r, "id")
	if !ok {
		writeErrorReq(w, r, 400, "invalid agent id")
		return
	}
	platform := r.PathValue("platform")
	groupID := r.PathValue("groupID")
	var body struct {
		IMUserID     string `json:"im_user_id"`
		PlatformRole string `json:"platform_role"`
	}
	_ = decodeBody(r, &body)
	isAdmin, reason := s.accounts.VerifyGroupAdmin(id, platform, groupID, body.IMUserID, body.PlatformRole)
	writeJSONReq(w, r, map[string]any{"is_admin": isAdmin, "reason": reason, "platform": platform, "group_id": groupID})
}

func (s *Service) apiAgentGroupReveal(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	id, ok := pathUint(r, "id")
	if !ok {
		writeErrorReq(w, r, 400, "invalid agent id")
		return
	}
	platform := r.PathValue("platform")
	groupID := r.PathValue("groupID")
	var body struct {
		Password string `json:"password"`
	}
	if err := decodeBody(r, &body); err != nil {
		badJSON(w, r, err)
		return
	}
	if !s.verifyAccountPassword(w, r, actor, body.Password) {
		return
	}
	v, err := s.accounts.RevealGroupSetting(id, platform, groupID, actor)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	s.auditRequest(r, actor, id, "group_setting.reveal_model_key", "group_setting", platform+":"+groupID, map[string]any{"version": v.Version})
	writeJSONReq(w, r, v)
}

// ---------------------------------------------------------------------------
// SSH sandbox targets
// ---------------------------------------------------------------------------

func (s *Service) apiAgentSandboxesList(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	id, ok := pathUint(r, "id")
	if !ok {
		writeErrorReq(w, r, 400, "invalid agent id")
		return
	}
	rows, err := s.accounts.ListSandboxes(id, actor.ID, actor.IsRoot)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	writeJSONReq(w, r, rows)
}

func (s *Service) apiAgentSandboxGet(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	id, ok := pathUint(r, "id")
	if !ok {
		writeErrorReq(w, r, 400, "invalid agent id")
		return
	}
	sid, ok := pathUint(r, "sandboxID")
	if !ok {
		writeErrorReq(w, r, 400, "invalid sandbox id")
		return
	}
	v, err := s.accounts.GetSandbox(id, sid, actor.ID, actor.IsRoot)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	writeJSONReq(w, r, v)
}

func (s *Service) apiAgentSandboxCreate(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	id, ok := pathUint(r, "id")
	if !ok {
		writeErrorReq(w, r, 400, "invalid agent id")
		return
	}
	var body struct {
		Name               string   `json:"name"`
		Host               string   `json:"host"`
		Port               int      `json:"port"`
		User               string   `json:"user"`
		AuthType           string   `json:"auth_type"`
		PrivateKey         string   `json:"private_key"`
		Password           string   `json:"password"`
		WorkingDir         string   `json:"working_dir"`
		HostKeyFingerprint string   `json:"host_key_fingerprint"`
		KnownHostsPath     string   `json:"known_hosts_path"`
		AllowNetwork       bool     `json:"allow_network"`
		AllowedTools       []string `json:"allowed_tools"`
		Enabled            *bool    `json:"enabled"`
	}
	if err := decodeBody(r, &body); err != nil {
		badJSON(w, r, err)
		return
	}
	v, err := s.accounts.CreateSandbox(id, actor, accounts.SandboxInput{
		Name: body.Name, Host: body.Host, Port: body.Port, User: body.User, AuthType: body.AuthType,
		PrivateKey: body.PrivateKey, Password: body.Password, WorkingDir: body.WorkingDir,
		HostKeyFingerprint: body.HostKeyFingerprint, KnownHostsPath: body.KnownHostsPath,
		AllowNetwork: body.AllowNetwork, AllowedTools: body.AllowedTools, Enabled: body.Enabled,
	})
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	s.auditRequest(r, actor, id, "sandbox.create", "sandbox_target", strconv.FormatUint(uint64(v.ID), 10), map[string]any{"name": v.Name, "host": v.Host, "port": v.Port, "auth_type": v.AuthType})
	writeJSONReq(w, r, v)
}

func (s *Service) apiAgentSandboxPatch(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	id, ok := pathUint(r, "id")
	if !ok {
		writeErrorReq(w, r, 400, "invalid agent id")
		return
	}
	sid, ok := pathUint(r, "sandboxID")
	if !ok {
		writeErrorReq(w, r, 400, "invalid sandbox id")
		return
	}
	var body struct {
		Name               *string   `json:"name"`
		Host               *string   `json:"host"`
		Port               *int      `json:"port"`
		User               *string   `json:"user"`
		AuthType           *string   `json:"auth_type"`
		PrivateKey         *string   `json:"private_key"`
		Password           *string   `json:"password"`
		WorkingDir         *string   `json:"working_dir"`
		HostKeyFingerprint *string   `json:"host_key_fingerprint"`
		KnownHostsPath     *string   `json:"known_hosts_path"`
		AllowNetwork       *bool     `json:"allow_network"`
		AllowedTools       *[]string `json:"allowed_tools"`
		Enabled            *bool     `json:"enabled"`
	}
	if err := decodeBody(r, &body); err != nil {
		badJSON(w, r, err)
		return
	}
	v, err := s.accounts.UpdateSandbox(id, sid, actor, accounts.SandboxPatch{
		Name: body.Name, Host: body.Host, Port: body.Port, User: body.User, AuthType: body.AuthType,
		PrivateKey: body.PrivateKey, Password: body.Password, WorkingDir: body.WorkingDir,
		HostKeyFingerprint: body.HostKeyFingerprint, KnownHostsPath: body.KnownHostsPath,
		AllowNetwork: body.AllowNetwork, AllowedTools: body.AllowedTools, Enabled: body.Enabled,
	})
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	s.auditRequest(r, actor, id, "sandbox.update", "sandbox_target", strconv.FormatUint(uint64(sid), 10), map[string]any{"name": v.Name, "host": v.Host, "port": v.Port, "auth_type": v.AuthType})
	writeJSONReq(w, r, v)
}

func (s *Service) apiAgentSandboxDelete(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	id, ok := pathUint(r, "id")
	if !ok {
		writeErrorReq(w, r, 400, "invalid agent id")
		return
	}
	sid, ok := pathUint(r, "sandboxID")
	if !ok {
		writeErrorReq(w, r, 400, "invalid sandbox id")
		return
	}
	if err := s.accounts.DeleteSandbox(id, sid, actor); err != nil {
		writeAccountErr(w, r, err)
		return
	}
	s.auditRequest(r, actor, id, "sandbox.delete", "sandbox_target", strconv.FormatUint(uint64(sid), 10), nil)
	writeJSONReq(w, r, map[string]any{"ok": true})
}

func (s *Service) apiAgentSandboxReveal(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.requireAccount(w, r)
	if !ok {
		return
	}
	id, ok := pathUint(r, "id")
	if !ok {
		writeErrorReq(w, r, 400, "invalid agent id")
		return
	}
	sid, ok := pathUint(r, "sandboxID")
	if !ok {
		writeErrorReq(w, r, 400, "invalid sandbox id")
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	if err := decodeBody(r, &body); err != nil {
		badJSON(w, r, err)
		return
	}
	if !s.verifyAccountPassword(w, r, actor, body.Password) {
		return
	}
	v, err := s.accounts.RevealSandbox(id, sid, actor)
	if err != nil {
		writeAccountErr(w, r, err)
		return
	}
	s.auditRequest(r, actor, id, "sandbox.reveal", "sandbox_target", strconv.FormatUint(uint64(sid), 10), map[string]any{"name": v.Name})
	writeJSONReq(w, r, v)
}
