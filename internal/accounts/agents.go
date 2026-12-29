package accounts

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"gorm.io/gorm"

	secretcrypto "github.com/maibot/maibot/internal/crypto"
	"github.com/maibot/maibot/internal/db"
)

// Agent membership roles, ordered owner > admin > viewer.
const (
	RoleOwner  = "owner"
	RoleAdmin  = "admin"
	RoleViewer = "viewer"
)

// Global policy keys.
const (
	PolicySandbox = "sandbox_policy"
	PolicyQuotas  = "quotas"
)

func normalizeRole(role string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case RoleOwner:
		return RoleOwner, true
	case RoleAdmin:
		return RoleAdmin, true
	case RoleViewer:
		return RoleViewer, true
	default:
		return "", false
	}
}

func roleRank(role string) int {
	switch role {
	case RoleOwner:
		return 3
	case RoleAdmin:
		return 2
	case RoleViewer:
		return 1
	default:
		return 0
	}
}

// ---------------------------------------------------------------------------
// config helpers (encrypt sensitive values, mask on read)
// ---------------------------------------------------------------------------

func cloneMap(in map[string]any) map[string]any {
	if in == nil {
		return map[string]any{}
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return map[string]any{}
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return map[string]any{}
	}
	return out
}

func (s *Service) encryptSensitive(in any) (any, error) {
	switch t := in.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, v := range t {
			if sensitiveConfigKey(k) {
				if str, ok := v.(string); ok && str != "" && !secretcrypto.IsEncrypted(str) && str != secretcrypto.Mask {
					enc, err := s.encrypt(str)
					if err != nil {
						return nil, err
					}
					out[k] = enc
					continue
				}
			}
			ev, err := s.encryptSensitive(v)
			if err != nil {
				return nil, err
			}
			out[k] = ev
		}
		return out, nil
	case []any:
		out := make([]any, len(t))
		for i, v := range t {
			ev, err := s.encryptSensitive(v)
			if err != nil {
				return nil, err
			}
			out[i] = ev
		}
		return out, nil
	default:
		return t, nil
	}
}

func (s *Service) decryptSensitive(in any) (any, error) {
	switch t := in.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, v := range t {
			if sensitiveConfigKey(k) {
				if str, ok := v.(string); ok && secretcrypto.IsEncrypted(str) {
					dec, err := s.decrypt(str)
					if err != nil {
						return nil, err
					}
					out[k] = dec
					continue
				}
			}
			dv, err := s.decryptSensitive(v)
			if err != nil {
				return nil, err
			}
			out[k] = dv
		}
		return out, nil
	case []any:
		out := make([]any, len(t))
		for i, v := range t {
			dv, err := s.decryptSensitive(v)
			if err != nil {
				return nil, err
			}
			out[i] = dv
		}
		return out, nil
	default:
		return t, nil
	}
}

func maskSensitive(in any) any {
	switch t := in.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, v := range t {
			if sensitiveConfigKey(k) {
				if str, ok := v.(string); ok {
					if str == "" {
						out[k] = ""
					} else {
						out[k] = secretcrypto.Mask
					}
					continue
				}
			}
			out[k] = maskSensitive(v)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, v := range t {
			out[i] = maskSensitive(v)
		}
		return out
	default:
		return t
	}
}

func decodeJSONMap(raw string) map[string]any {
	out := map[string]any{}
	if strings.TrimSpace(raw) == "" {
		return out
	}
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

func encodeJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// HasSensitiveKeys reports whether a config map contains sensitive keys
// (used by the webui to demand secondary password confirmation from root).
func HasSensitiveKeys(cfg map[string]any) bool {
	return hasSensitiveValue(cfg)
}

func hasSensitiveValue(v any) bool {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			if sensitiveConfigKey(k) {
				if str, ok := val.(string); ok {
					if str != "" {
						return true
					}
				} else if val != nil {
					return true
				}
			}
			if hasSensitiveValue(val) {
				return true
			}
		}
	case []any:
		for _, item := range t {
			if hasSensitiveValue(item) {
				return true
			}
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// quotas & global policies
// ---------------------------------------------------------------------------

// GetPolicy returns a global policy/quotas map.
func (s *Service) GetPolicy(key string) (map[string]any, error) {
	if key != PolicySandbox && key != PolicyQuotas {
		return nil, fmt.Errorf("%w: unknown policy %q", ErrInvalidInput, key)
	}
	var row db.Setting
	if err := s.db.Where("key = ?", key).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return map[string]any{}, nil
		}
		return nil, err
	}
	return decodeJSONMap(row.Value), nil
}

// SetPolicy writes a global policy/quotas map (root-only at API level).
func (s *Service) SetPolicy(key string, value map[string]any, actorID uint) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	clean := string(raw)
	// Defense in depth: never allow secrets into policy blobs.
	clean = sanitizeDetail(value)
	row := db.Setting{Key: key, Value: clean, UpdatedBy: actorID, UpdatedAt: time.Now()}
	var existing db.Setting
	err = s.db.Where("key = ?", key).First(&existing).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		if cerr := s.db.Create(&row).Error; cerr != nil {
			return cerr
		}
	} else if err != nil {
		return err
	} else {
		existing.Value = row.Value
		existing.UpdatedBy = actorID
		existing.UpdatedAt = row.UpdatedAt
		if serr := s.db.Save(&existing).Error; serr != nil {
			return serr
		}
	}
	return nil
}

func (s *Service) quotaLimit(name string) int {
	p, err := s.GetPolicy(PolicyQuotas)
	if err != nil {
		return 0
	}
	if v, ok := p[name]; ok {
		switch t := v.(type) {
		case float64:
			return int(t)
		case int:
			return t
		}
	}
	return 0
}

// ---------------------------------------------------------------------------
// agents
// ---------------------------------------------------------------------------

// AgentView is the API view of an agent with the caller's role.
type AgentView struct {
	ID          uint           `json:"id"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	OwnerUserID uint           `json:"owner_user_id"`
	Role        string         `json:"role"`
	Config      map[string]any `json:"config"`
	// Runtime carries live online/routing status attached by the WebUI when a
	// human runtime status provider is registered (nil in headless tests).
	Runtime   map[string]any `json:"runtime,omitempty"`
	CreatedAt time.Time      `json:"created_at"`
	UpdatedAt time.Time      `json:"updated_at"`
}

func (s *Service) agentView(a *db.Agent, role string, revealConfig bool) (*AgentView, error) {
	cfg := decodeJSONMap(a.Config)
	var outCfg map[string]any
	if revealConfig {
		dec, err := s.decryptSensitive(cfg)
		if err != nil {
			return nil, err
		}
		outCfg = cloneMap(dec.(map[string]any))
	} else {
		outCfg = cloneMap(maskSensitive(cfg).(map[string]any))
	}
	return &AgentView{
		ID: a.ID, Name: a.Name, Description: a.Description, OwnerUserID: a.OwnerUserID,
		Role: role, Config: outCfg, CreatedAt: a.CreatedAt, UpdatedAt: a.UpdatedAt,
	}, nil
}

// GetAgentRole resolves the caller's role on an agent. Root always passes with
// the owner role.
func (s *Service) GetAgentRole(agentID uint, actorID uint, isRoot bool) (*db.Agent, string, error) {
	var a db.Agent
	if err := s.db.First(&a, agentID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, "", ErrNotFound
		}
		return nil, "", err
	}
	if isRoot {
		return &a, RoleOwner, nil
	}
	if a.OwnerUserID == actorID {
		return &a, RoleOwner, nil
	}
	var m db.AgentMember
	if err := s.db.Where("agent_id = ? AND user_id = ?", agentID, actorID).First(&m).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, "", ErrForbidden
		}
		return nil, "", err
	}
	return &a, m.Role, nil
}

func (s *Service) requireAgentRole(agentID uint, actorID uint, isRoot bool, minRole string) (*db.Agent, string, error) {
	a, role, err := s.GetAgentRole(agentID, actorID, isRoot)
	if err != nil {
		return nil, "", err
	}
	if roleRank(role) < roleRank(minRole) {
		return nil, "", ErrForbidden
	}
	return a, role, nil
}

// CreateAgent creates an agent owned by ownerID.
func (s *Service) CreateAgent(ownerID uint, name, description string, config map[string]any) (*db.Agent, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("%w: agent name required", ErrInvalidInput)
	}
	if _, err := s.GetUserByID(ownerID); err != nil {
		return nil, ErrUserNotFound
	}
	if limit := s.quotaLimit("max_agents_per_user"); limit > 0 {
		var count int64
		if err := s.db.Model(&db.Agent{}).Where("owner_user_id = ?", ownerID).Count(&count).Error; err != nil {
			return nil, err
		}
		if int(count) >= limit {
			return nil, ErrQuotaExceeded
		}
	}
	encCfg, err := s.encryptSensitive(cloneMap(config))
	if err != nil {
		return nil, err
	}
	a := &db.Agent{Name: name, Description: description, OwnerUserID: ownerID, Config: encodeJSON(encCfg)}
	err = s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(a).Error; err != nil {
			return err
		}
		m := db.AgentMember{AgentID: a.ID, UserID: ownerID, Role: RoleOwner, InvitedBy: ownerID}
		return tx.Create(&m).Error
	})
	if err != nil {
		return nil, err
	}
	s.Audit(AuditEntry{ActorID: ownerID, AgentID: a.ID, Action: "agent.create", TargetType: "agent", TargetID: formatID(a.ID), Detail: map[string]any{"name": name}})
	return a, nil
}

// ListAgentsForUser lists agents the user owns or belongs to. Root sees all.
func (s *Service) ListAgentsForUser(actorID uint, isRoot bool) ([]AgentView, error) {
	var agents []db.Agent
	if isRoot {
		if err := s.db.Order("id ASC").Find(&agents).Error; err != nil {
			return nil, err
		}
		out := make([]AgentView, 0, len(agents))
		for i := range agents {
			v, err := s.agentView(&agents[i], RoleOwner, false)
			if err != nil {
				return nil, err
			}
			v.Role = RoleOwner
			out = append(out, *v)
		}
		return out, nil
	}
	var members []db.AgentMember
	if err := s.db.Where("user_id = ?", actorID).Find(&members).Error; err != nil {
		return nil, err
	}
	roles := map[uint]string{}
	ids := make([]uint, 0, len(members))
	for _, m := range members {
		roles[m.AgentID] = m.Role
		ids = append(ids, m.AgentID)
	}
	if len(ids) == 0 {
		return []AgentView{}, nil
	}
	if err := s.db.Where("id IN ?", ids).Order("id ASC").Find(&agents).Error; err != nil {
		return nil, err
	}
	out := make([]AgentView, 0, len(agents))
	for i := range agents {
		role := roles[agents[i].ID]
		if agents[i].OwnerUserID == actorID {
			role = RoleOwner
		}
		v, err := s.agentView(&agents[i], role, false)
		if err != nil {
			return nil, err
		}
		out = append(out, *v)
	}
	return out, nil
}

// GetAgent returns one agent if the caller has at least viewer access.
func (s *Service) GetAgent(agentID, actorID uint, isRoot bool) (*AgentView, error) {
	a, role, err := s.GetAgentRole(agentID, actorID, isRoot)
	if err != nil {
		return nil, err
	}
	return s.agentView(a, role, false)
}

// RevealAgent decrypts sensitive config values; caller must verify the
// password and audit separately.
func (s *Service) RevealAgent(agentID, actorID uint, isRoot bool) (*AgentView, error) {
	a, role, err := s.requireAgentRole(agentID, actorID, isRoot, RoleAdmin)
	if err != nil {
		return nil, err
	}
	return s.agentView(a, role, true)
}

// AgentPatch holds optional agent updates.
type AgentPatch struct {
	Name        *string
	Description *string
	Config      map[string]any
}

// UpdateAgent mutates an agent (admin+). Config is merged at top level;
// sensitive values are encrypted before storage.
func (s *Service) UpdateAgent(agentID uint, actor *db.User, patch AgentPatch) (*db.Agent, error) {
	a, _, err := s.requireAgentRole(agentID, actor.ID, actor.IsRoot, RoleAdmin)
	if err != nil {
		return nil, err
	}
	updates := map[string]any{}
	if patch.Name != nil {
		name := strings.TrimSpace(*patch.Name)
		if name == "" {
			return nil, fmt.Errorf("%w: agent name required", ErrInvalidInput)
		}
		updates["name"] = name
	}
	if patch.Description != nil {
		updates["description"] = *patch.Description
	}
	if patch.Config != nil {
		current := decodeJSONMap(a.Config)
		for k, v := range patch.Config {
			if v == nil {
				delete(current, k)
				continue
			}
			current[k] = v
		}
		enc, eerr := s.encryptSensitive(current)
		if eerr != nil {
			return nil, eerr
		}
		updates["config"] = encodeJSON(enc)
	}
	if len(updates) > 0 {
		if err := s.db.Model(a).Updates(updates).Error; err != nil {
			return nil, err
		}
	}
	s.Audit(AuditEntry{ActorID: actor.ID, ActorName: actor.Username, AgentID: agentID, Action: "agent.update", TargetType: "agent", TargetID: formatID(agentID)})
	if err := s.db.First(a, agentID).Error; err != nil {
		return nil, err
	}
	return a, nil
}

// DeleteAgent removes an agent and all of its control-plane rows (owner/root).
func (s *Service) DeleteAgent(agentID uint, actor *db.User) error {
	if _, _, err := s.requireAgentRole(agentID, actor.ID, actor.IsRoot, RoleOwner); err != nil {
		return err
	}
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("agent_id = ?", agentID).Delete(&db.AgentMember{}).Error; err != nil {
			return err
		}
		if err := tx.Where("agent_id = ?", agentID).Delete(&db.AgentBot{}).Error; err != nil {
			return err
		}
		if err := tx.Where("agent_id = ?", agentID).Delete(&db.GroupSettingRevision{}).Error; err != nil {
			return err
		}
		if err := tx.Where("agent_id = ?", agentID).Delete(&db.GroupSetting{}).Error; err != nil {
			return err
		}
		if err := tx.Where("agent_id = ?", agentID).Delete(&db.SandboxTarget{}).Error; err != nil {
			return err
		}
		return tx.Delete(&db.Agent{}, agentID).Error
	})
	if err == nil {
		s.Audit(AuditEntry{ActorID: actor.ID, ActorName: actor.Username, AgentID: agentID, Action: "agent.delete", TargetType: "agent", TargetID: formatID(agentID)})
	}
	return err
}

// ---------------------------------------------------------------------------
// agent members
// ---------------------------------------------------------------------------

// MemberView is the API view of an agent member.
type MemberView struct {
	UserID      uint      `json:"user_id"`
	Username    string    `json:"username"`
	DisplayName string    `json:"display_name"`
	Role        string    `json:"role"`
	CreatedAt   time.Time `json:"created_at"`
}

// ListMembers lists agent members (viewer+).
func (s *Service) ListMembers(agentID, actorID uint, isRoot bool) ([]MemberView, error) {
	if _, _, err := s.requireAgentRole(agentID, actorID, isRoot, RoleViewer); err != nil {
		return nil, err
	}
	var rows []db.AgentMember
	if err := s.db.Where("agent_id = ?", agentID).Order("id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]MemberView, 0, len(rows))
	for _, r := range rows {
		mv := MemberView{UserID: r.UserID, Role: r.Role, CreatedAt: r.CreatedAt}
		if u, err := s.GetUserByID(r.UserID); err == nil {
			mv.Username = u.Username
			mv.DisplayName = u.DisplayName
		}
		out = append(out, mv)
	}
	return out, nil
}

func (s *Service) findAgentMember(agentID, userID uint) (*db.AgentMember, error) {
	var m db.AgentMember
	if err := s.db.Where("agent_id = ? AND user_id = ?", agentID, userID).First(&m).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &m, nil
}

// AddMember adds a user to an agent with role admin or viewer (owner/root).
// Adding a second owner must go through TransferOwnership.
func (s *Service) AddMember(agentID uint, actor *db.User, targetRef, role string) (*db.AgentMember, error) {
	if _, _, err := s.requireAgentRole(agentID, actor.ID, actor.IsRoot, RoleOwner); err != nil {
		return nil, err
	}
	r, ok := normalizeRole(role)
	if !ok || r == RoleOwner {
		return nil, fmt.Errorf("%w: role must be admin or viewer", ErrInvalidInput)
	}
	target, err := s.FindUser(targetRef)
	if err != nil {
		return nil, err
	}
	// Owner row is implicit, never duplicated.
	var a db.Agent
	if err := s.db.First(&a, agentID).Error; err != nil {
		return nil, ErrNotFound
	}
	if target.ID == a.OwnerUserID {
		if existing, err := s.findAgentMember(agentID, target.ID); err == nil {
			return existing, nil
		}
		// Repair a missing owner membership row.
		row := db.AgentMember{AgentID: agentID, UserID: target.ID, Role: RoleOwner, InvitedBy: actor.ID}
		if cerr := s.db.Create(&row).Error; cerr != nil {
			return nil, cerr
		}
		return &row, nil
	}
	if _, err := s.findAgentMember(agentID, target.ID); err == nil {
		return nil, ErrMemberExists
	}
	if limit := s.quotaLimit("max_members_per_agent"); limit > 0 {
		var count int64
		if err := s.db.Model(&db.AgentMember{}).Where("agent_id = ?", agentID).Count(&count).Error; err != nil {
			return nil, err
		}
		if int(count) >= limit {
			return nil, ErrQuotaExceeded
		}
	}
	row := db.AgentMember{AgentID: agentID, UserID: target.ID, Role: r, InvitedBy: actor.ID}
	if err := s.db.Create(&row).Error; err != nil {
		return nil, err
	}
	s.Audit(AuditEntry{ActorID: actor.ID, ActorName: actor.Username, AgentID: agentID, Action: "agent.member.add", TargetType: "user", TargetID: formatID(target.ID), Detail: map[string]any{"role": r, "username": target.Username}})
	return &row, nil
}

// UpdateMemberRole changes a member's role (owner/root). The owner membership
// row cannot be demoted here.
func (s *Service) UpdateMemberRole(agentID uint, actor *db.User, targetUserID uint, role string) (*db.AgentMember, error) {
	a, _, err := s.requireAgentRole(agentID, actor.ID, actor.IsRoot, RoleOwner)
	if err != nil {
		return nil, err
	}
	r, ok := normalizeRole(role)
	if !ok || r == RoleOwner {
		return nil, fmt.Errorf("%w: role must be admin or viewer", ErrInvalidInput)
	}
	if targetUserID == a.OwnerUserID {
		return nil, ErrLastOwner
	}
	m, err := s.findAgentMember(agentID, targetUserID)
	if err != nil {
		return nil, err
	}
	if err := s.db.Model(m).Update("role", r).Error; err != nil {
		return nil, err
	}
	m.Role = r
	s.Audit(AuditEntry{ActorID: actor.ID, ActorName: actor.Username, AgentID: agentID, Action: "agent.member.update", TargetType: "user", TargetID: formatID(targetUserID), Detail: map[string]any{"role": r}})
	return m, nil
}

// RemoveMember removes a member (owner/root). The owner cannot be removed.
func (s *Service) RemoveMember(agentID uint, actor *db.User, targetUserID uint) error {
	a, _, err := s.requireAgentRole(agentID, actor.ID, actor.IsRoot, RoleOwner)
	if err != nil {
		return err
	}
	if targetUserID == a.OwnerUserID {
		return ErrLastOwner
	}
	m, err := s.findAgentMember(agentID, targetUserID)
	if err != nil {
		return err
	}
	if err := s.db.Delete(m).Error; err != nil {
		return err
	}
	s.Audit(AuditEntry{ActorID: actor.ID, ActorName: actor.Username, AgentID: agentID, Action: "agent.member.remove", TargetType: "user", TargetID: formatID(targetUserID)})
	return nil
}

// TransferOwnership moves agent ownership to another user (current owner/root).
func (s *Service) TransferOwnership(agentID uint, actor *db.User, newOwnerRef string) (*db.Agent, error) {
	a, _, err := s.requireAgentRole(agentID, actor.ID, actor.IsRoot, RoleOwner)
	if err != nil {
		return nil, err
	}
	target, err := s.FindUser(newOwnerRef)
	if err != nil {
		return nil, err
	}
	if target.ID == a.OwnerUserID {
		return a, nil
	}
	oldOwner := a.OwnerUserID
	err = s.db.Transaction(func(tx *gorm.DB) error {
		var tm db.AgentMember
		terr := tx.Where("agent_id = ? AND user_id = ?", agentID, target.ID).First(&tm).Error
		if errors.Is(terr, gorm.ErrRecordNotFound) {
			tm = db.AgentMember{AgentID: agentID, UserID: target.ID, Role: RoleOwner, InvitedBy: actor.ID}
			if cerr := tx.Create(&tm).Error; cerr != nil {
				return cerr
			}
		} else if terr != nil {
			return terr
		} else if uerr := tx.Model(&tm).Updates(map[string]any{"role": RoleOwner}).Error; uerr != nil {
			return uerr
		}
		// Former owner becomes admin (unless root transferred to themselves).
		if oldOwner != target.ID {
			var om db.AgentMember
			if oerr := tx.Where("agent_id = ? AND user_id = ?", agentID, oldOwner).First(&om).Error; oerr == nil {
				if uerr := tx.Model(&om).Update("role", RoleAdmin).Error; uerr != nil {
					return uerr
				}
			} else if errors.Is(oerr, gorm.ErrRecordNotFound) {
				om = db.AgentMember{AgentID: agentID, UserID: oldOwner, Role: RoleAdmin, InvitedBy: actor.ID}
				if cerr := tx.Create(&om).Error; cerr != nil {
					return cerr
				}
			} else {
				return oerr
			}
		}
		return tx.Model(&db.Agent{}).Where("id = ?", agentID).Update("owner_user_id", target.ID).Error
	})
	if err != nil {
		return nil, err
	}
	s.Audit(AuditEntry{ActorID: actor.ID, ActorName: actor.Username, AgentID: agentID, Action: "agent.transfer", TargetType: "agent", TargetID: formatID(agentID), Detail: map[string]any{"from": oldOwner, "to": target.ID}})
	if err := s.db.First(a, agentID).Error; err != nil {
		return nil, err
	}
	return a, nil
}

// CreateAgentInvite issues a one-time token allowing a user to join an agent
// with the given role.
func (s *Service) CreateAgentInvite(agentID uint, actor *db.User, role string, ttl time.Duration) (string, *db.OneTimeToken, error) {
	if _, _, err := s.requireAgentRole(agentID, actor.ID, actor.IsRoot, RoleOwner); err != nil {
		return "", nil, err
	}
	r, ok := normalizeRole(role)
	if !ok || r == RoleOwner {
		return "", nil, fmt.Errorf("%w: role must be admin or viewer", ErrInvalidInput)
	}
	raw, tok, err := s.IssueToken(PurposeAgentInvite, TokenScope{AgentID: agentID, UserID: actor.ID}, ttl, map[string]any{"role": r}, actor.ID)
	if err != nil {
		return "", nil, err
	}
	s.Audit(AuditEntry{ActorID: actor.ID, ActorName: actor.Username, AgentID: agentID, Action: "agent.invite.create", TargetType: "agent", TargetID: formatID(agentID), Detail: map[string]any{"role": r}})
	return raw, tok, nil
}

// AcceptAgentInvite redeems an agent invite token and adds the user.
func (s *Service) AcceptAgentInvite(raw string, user *db.User) (*db.AgentMember, error) {
	tok, err := s.RedeemToken(raw, PurposeAgentInvite)
	if err != nil {
		return nil, err
	}
	payload := TokenPayload(tok)
	role := strconvFormat(payload["role"])
	if role == "" {
		role = RoleViewer
	}
	agentID := tok.ScopeAgentID
	if agentID == 0 {
		return nil, ErrTokenInvalid
	}
	r, ok := normalizeRole(role)
	if !ok || r == RoleOwner {
		return nil, ErrTokenInvalid
	}
	target, err := s.GetUserByID(user.ID)
	if err != nil {
		return nil, err
	}
	if _, err := s.findAgentMember(agentID, target.ID); err == nil {
		return nil, ErrMemberExists
	}
	var a db.Agent
	if err := s.db.First(&a, agentID).Error; err != nil {
		return nil, ErrNotFound
	}
	if target.ID == a.OwnerUserID {
		return nil, ErrMemberExists
	}
	m := db.AgentMember{AgentID: agentID, UserID: target.ID, Role: r, InvitedBy: tok.CreatedBy}
	if err := s.db.Create(&m).Error; err != nil {
		return nil, err
	}
	s.Audit(AuditEntry{ActorID: target.ID, ActorName: target.Username, AgentID: agentID, Action: "agent.invite.accept", TargetType: "user", TargetID: formatID(target.ID), Detail: map[string]any{"role": r}})
	return &m, nil
}

// ---------------------------------------------------------------------------
// agent bots
// ---------------------------------------------------------------------------

// BotView is the API view of an agent bot binding.
type BotView struct {
	ID       uint           `json:"id"`
	AgentID  uint           `json:"agent_id"`
	Adapter  string         `json:"adapter"`
	Platform string         `json:"platform"`
	BotID    string         `json:"bot_id"`
	Config   map[string]any `json:"config"`
	Enabled  bool           `json:"enabled"`
	// Runtime carries live online status attached by the WebUI when available.
	Runtime   map[string]any `json:"runtime,omitempty"`
	CreatedAt time.Time      `json:"created_at"`
	UpdatedAt time.Time      `json:"updated_at"`
}

func (s *Service) botView(b *db.AgentBot, reveal bool) (*BotView, error) {
	cfg := decodeJSONMap(b.Config)
	var out map[string]any
	if reveal {
		dec, err := s.decryptSensitive(cfg)
		if err != nil {
			return nil, err
		}
		out = cloneMap(dec.(map[string]any))
	} else {
		out = cloneMap(maskSensitive(cfg).(map[string]any))
	}
	return &BotView{
		ID: b.ID, AgentID: b.AgentID, Adapter: b.Adapter, Platform: b.Platform, BotID: b.BotID,
		Config: out, Enabled: b.Enabled, CreatedAt: b.CreatedAt, UpdatedAt: b.UpdatedAt,
	}, nil
}

// ListAgentBots lists bots bound to an agent (viewer+, config masked).
func (s *Service) ListAgentBots(agentID, actorID uint, isRoot bool) ([]BotView, error) {
	if _, _, err := s.requireAgentRole(agentID, actorID, isRoot, RoleViewer); err != nil {
		return nil, err
	}
	var rows []db.AgentBot
	if err := s.db.Where("agent_id = ?", agentID).Order("id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]BotView, 0, len(rows))
	for i := range rows {
		v, err := s.botView(&rows[i], false)
		if err != nil {
			return nil, err
		}
		out = append(out, *v)
	}
	return out, nil
}

// AddAgentBot binds a bot IM account to an agent (admin+). The
// (adapter, platform, bot_id) tuple is globally unique.
func (s *Service) AddAgentBot(agentID uint, actor *db.User, adapter, platform, botID string, config map[string]any, enabled bool) (*BotView, error) {
	if _, _, err := s.requireAgentRole(agentID, actor.ID, actor.IsRoot, RoleAdmin); err != nil {
		return nil, err
	}
	adapter = strings.TrimSpace(adapter)
	platform = strings.TrimSpace(platform)
	botID = strings.TrimSpace(botID)
	if adapter == "" || platform == "" || botID == "" {
		return nil, fmt.Errorf("%w: adapter, platform and bot_id are required", ErrInvalidInput)
	}
	if platform == "" {
		platform = adapter
	}
	var existing db.AgentBot
	err := s.db.Where("adapter = ? AND platform = ? AND bot_id = ?", adapter, platform, botID).First(&existing).Error
	if err == nil {
		return nil, ErrBotBound
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	if limit := s.quotaLimit("max_bots_per_agent"); limit > 0 {
		var count int64
		if err := s.db.Model(&db.AgentBot{}).Where("agent_id = ?", agentID).Count(&count).Error; err != nil {
			return nil, err
		}
		if int(count) >= limit {
			return nil, ErrQuotaExceeded
		}
	}
	enc, err := s.encryptSensitive(cloneMap(config))
	if err != nil {
		return nil, err
	}
	row := db.AgentBot{AgentID: agentID, Adapter: adapter, Platform: platform, BotID: botID, Config: encodeJSON(enc), Enabled: enabled}
	if err := s.db.Create(&row).Error; err != nil {
		return nil, err
	}
	s.Audit(AuditEntry{ActorID: actor.ID, ActorName: actor.Username, AgentID: agentID, Action: "agent.bot.bind", TargetType: "agent_bot", TargetID: formatID(row.ID), Detail: map[string]any{"adapter": adapter, "platform": platform, "bot_id": botID}})
	return s.botView(&row, false)
}

// UpdateAgentBot updates config/enabled of a bot binding (admin+).
func (s *Service) UpdateAgentBot(agentID, botRowID uint, actor *db.User, config map[string]any, enabled *bool) (*BotView, error) {
	if _, _, err := s.requireAgentRole(agentID, actor.ID, actor.IsRoot, RoleAdmin); err != nil {
		return nil, err
	}
	var row db.AgentBot
	if err := s.db.Where("id = ? AND agent_id = ?", botRowID, agentID).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	updates := map[string]any{}
	if config != nil {
		current := decodeJSONMap(row.Config)
		for k, v := range config {
			if v == nil {
				delete(current, k)
				continue
			}
			current[k] = v
		}
		enc, err := s.encryptSensitive(current)
		if err != nil {
			return nil, err
		}
		updates["config"] = encodeJSON(enc)
	}
	if enabled != nil {
		updates["enabled"] = *enabled
	}
	if len(updates) > 0 {
		if err := s.db.Model(&row).Updates(updates).Error; err != nil {
			return nil, err
		}
	}
	s.Audit(AuditEntry{ActorID: actor.ID, ActorName: actor.Username, AgentID: agentID, Action: "agent.bot.update", TargetType: "agent_bot", TargetID: formatID(row.ID)})
	if err := s.db.First(&row, row.ID).Error; err != nil {
		return nil, err
	}
	return s.botView(&row, false)
}

// DeleteAgentBot unbinds a bot from an agent (admin+).
func (s *Service) DeleteAgentBot(agentID, botRowID uint, actor *db.User) error {
	if _, _, err := s.requireAgentRole(agentID, actor.ID, actor.IsRoot, RoleAdmin); err != nil {
		return err
	}
	res := s.db.Where("id = ? AND agent_id = ?", botRowID, agentID).Delete(&db.AgentBot{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	s.Audit(AuditEntry{ActorID: actor.ID, ActorName: actor.Username, AgentID: agentID, Action: "agent.bot.unbind", TargetType: "agent_bot", TargetID: formatID(botRowID)})
	return nil
}

// ---------------------------------------------------------------------------
// IM identities
// ---------------------------------------------------------------------------

// IMIdentityView is the public shape of an IM identity binding.
type IMIdentityView struct {
	ID       uint      `json:"id"`
	UserID   uint      `json:"user_id"`
	Platform string    `json:"platform"`
	IMUserID string    `json:"im_user_id"`
	Nickname string    `json:"nickname"`
	Verified bool      `json:"verified"`
	BoundAt  time.Time `json:"bound_at"`
}

func imView(i *db.IMIdentity) IMIdentityView {
	return IMIdentityView{ID: i.ID, UserID: i.UserID, Platform: i.Platform, IMUserID: i.IMUserID, Nickname: i.Nickname, Verified: i.Verified, BoundAt: i.BoundAt}
}

// ListIMIdentities lists identities belonging to a user.
func (s *Service) ListIMIdentities(userID uint) ([]IMIdentityView, error) {
	var rows []db.IMIdentity
	if err := s.db.Where("user_id = ?", userID).Order("id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]IMIdentityView, 0, len(rows))
	for i := range rows {
		out = append(out, imView(&rows[i]))
	}
	return out, nil
}

// FindIMIdentity looks up an identity by (platform, im_user_id).
func (s *Service) FindIMIdentity(platform, imUserID string) (*db.IMIdentity, error) {
	platform = strings.TrimSpace(platform)
	imUserID = strings.TrimSpace(imUserID)
	if platform == "" || imUserID == "" {
		return nil, ErrInvalidInput
	}
	var row db.IMIdentity
	if err := s.db.Where("platform = ? AND im_user_id = ?", platform, imUserID).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &row, nil
}

// BindIMIdentity attaches (platform, im_user_id) to userID. Re-binding the
// same pair to the same user is idempotent; binding to another user conflicts.
func (s *Service) BindIMIdentity(userID uint, platform, imUserID, nickname string) (*db.IMIdentity, error) {
	platform = strings.TrimSpace(platform)
	imUserID = strings.TrimSpace(imUserID)
	if platform == "" || imUserID == "" {
		return nil, fmt.Errorf("%w: platform and im_user_id required", ErrInvalidInput)
	}
	u, err := s.GetUserByID(userID)
	if err != nil {
		return nil, ErrUserNotFound
	}
	existing, err := s.FindIMIdentity(platform, imUserID)
	if err == nil {
		if existing.UserID != userID {
			return nil, ErrIdentityBound
		}
		if nickname != "" && nickname != existing.Nickname {
			if uerr := s.db.Model(existing).Update("nickname", nickname).Error; uerr != nil {
				return nil, uerr
			}
			existing.Nickname = nickname
		}
		return existing, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	now := time.Now()
	row := db.IMIdentity{UserID: userID, Platform: platform, IMUserID: imUserID, Nickname: nickname, BoundAt: now, Verified: true}
	if cerr := s.db.Create(&row).Error; cerr != nil {
		return nil, cerr
	}
	s.Audit(AuditEntry{ActorID: userID, ActorName: u.Username, Action: "im_identity.bind", TargetType: "im_identity", TargetID: platform + ":" + imUserID, Detail: map[string]any{"platform": platform, "im_user_id": imUserID, "user_id": userID}})
	return &row, nil
}

// UnbindIMIdentity detaches an identity owned by userID.
func (s *Service) UnbindIMIdentity(userID uint, platform, imUserID string) error {
	row, err := s.FindIMIdentity(platform, imUserID)
	if err != nil {
		return err
	}
	if row.UserID != userID {
		return ErrForbidden
	}
	if err := s.db.Delete(row).Error; err != nil {
		return err
	}
	s.Audit(AuditEntry{ActorID: userID, Action: "im_identity.unbind", TargetType: "im_identity", TargetID: platform + ":" + imUserID, Detail: map[string]any{"platform": platform, "im_user_id": imUserID, "user_id": userID}})
	return nil
}

// AdminUnbindIMIdentity removes an identity regardless of owner.
func (s *Service) AdminUnbindIMIdentity(platform, imUserID string) error {
	row, err := s.FindIMIdentity(platform, imUserID)
	if err != nil {
		return err
	}
	if err := s.db.Delete(row).Error; err != nil {
		return err
	}
	return nil
}

// MergeIMIdentity moves an identity (bound to any user or unbound) onto
// targetUserID, merging multiple IM accounts under one wzai account.
func (s *Service) MergeIMIdentity(targetUserID uint, platform, imUserID, nickname string) (*db.IMIdentity, error) {
	u, err := s.GetUserByID(targetUserID)
	if err != nil {
		return nil, ErrUserNotFound
	}
	platform = strings.TrimSpace(platform)
	imUserID = strings.TrimSpace(imUserID)
	if platform == "" || imUserID == "" {
		return nil, fmt.Errorf("%w: platform and im_user_id required", ErrInvalidInput)
	}
	existing, err := s.FindIMIdentity(platform, imUserID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	if err == nil {
		if existing.UserID == targetUserID {
			return existing, nil
		}
		oldUserID := existing.UserID
		updates := map[string]any{"user_id": targetUserID}
		if nickname != "" {
			updates["nickname"] = nickname
		}
		if uerr := s.db.Model(existing).Updates(updates).Error; uerr != nil {
			return nil, uerr
		}
		existing.UserID = targetUserID
		s.Audit(AuditEntry{ActorID: targetUserID, ActorName: u.Username, Action: "im_identity.merge", TargetType: "im_identity", TargetID: platform + ":" + imUserID, Detail: map[string]any{"platform": platform, "im_user_id": imUserID, "from_user_id": oldUserID, "to_user_id": targetUserID}})
		return existing, nil
	}
	row, err := s.BindIMIdentity(targetUserID, platform, imUserID, nickname)
	if err != nil {
		return nil, err
	}
	s.Audit(AuditEntry{ActorID: targetUserID, ActorName: u.Username, Action: "im_identity.merge", TargetType: "im_identity", TargetID: platform + ":" + imUserID, Detail: map[string]any{"platform": platform, "im_user_id": imUserID, "to_user_id": targetUserID}})
	return row, nil
}

// ResolveIMIdentity maps an IM account to its wzai user (shared permissions
// and, within an agent, shared private memory).
func (s *Service) ResolveIMIdentity(platform, imUserID string) (*db.User, *db.IMIdentity, error) {
	ident, err := s.FindIMIdentity(platform, imUserID)
	if err != nil {
		return nil, nil, err
	}
	u, err := s.GetUserByID(ident.UserID)
	if err != nil {
		return nil, nil, err
	}
	return u, ident, nil
}

// IssueLinkIdentityToken mints a token for binding an IM identity to a user.
func (s *Service) IssueLinkIdentityToken(userID uint, platform, imUserID, nickname string, ttl time.Duration) (string, *db.OneTimeToken, error) {
	if platform == "" || imUserID == "" {
		return "", nil, fmt.Errorf("%w: platform and im_user_id required", ErrInvalidInput)
	}
	raw, tok, err := s.IssueToken(PurposeLinkIdentity, TokenScope{UserID: userID, Platform: platform}, ttl,
		map[string]any{"platform": platform, "im_user_id": imUserID, "nickname": nickname}, userID)
	if err != nil {
		return "", nil, err
	}
	s.Audit(AuditEntry{ActorID: userID, Action: "identity.link_token.issue", TargetType: "im_identity", TargetID: platform + ":" + imUserID})
	return raw, tok, nil
}

// RedeemLinkIdentityToken consumes a link_identity token and binds the
// identity it carries to userID.
func (s *Service) RedeemLinkIdentityToken(raw string, user *db.User) (*db.IMIdentity, error) {
	tok, err := s.RedeemToken(raw, PurposeLinkIdentity)
	if err != nil {
		return nil, err
	}
	if tok.ScopeUserID != 0 && tok.ScopeUserID != user.ID {
		return nil, ErrForbidden
	}
	p := TokenPayload(tok)
	platform := strconvFormat(p["platform"])
	imUserID := strconvFormat(p["im_user_id"])
	if platform == "" || imUserID == "" {
		return nil, ErrTokenInvalid
	}
	return s.BindIMIdentity(user.ID, platform, imUserID, strconvFormat(p["nickname"]))
}

// IssueIMLoginToken mints an im_login token for a verified IM identity.
func (s *Service) IssueIMLoginToken(userID uint, platform, imUserID string, ttl time.Duration) (string, *db.OneTimeToken, error) {
	raw, tok, err := s.IssueToken(PurposeIMLogin, TokenScope{UserID: userID, Platform: platform}, ttl,
		map[string]any{"platform": platform, "im_user_id": imUserID}, userID)
	if err != nil {
		return "", nil, err
	}
	return raw, tok, nil
}

// RedeemIMLoginToken consumes an im_login token, returning a fresh web session
// for the scoped active user.
func (s *Service) RedeemIMLoginToken(raw string) (*Session, *db.User, error) {
	tok, err := s.RedeemToken(raw, PurposeIMLogin)
	if err != nil {
		return nil, nil, err
	}
	if tok.ScopeUserID == 0 {
		return nil, nil, ErrTokenInvalid
	}
	u, err := s.GetUserByID(tok.ScopeUserID)
	if err != nil {
		return nil, nil, ErrTokenInvalid
	}
	if u.Disabled || u.Status == StatusPending || u.Status == StatusRejected {
		return nil, nil, ErrUserPending
	}
	sess, err := s.CreateSession(u.Username, s.RotationForUser(u.Username))
	if err != nil {
		return nil, nil, err
	}
	s.Audit(AuditEntry{ActorID: u.ID, ActorName: u.Username, Action: "auth.im_login", TargetType: "user", TargetID: formatID(u.ID)})
	return sess, u, nil
}

// ---------------------------------------------------------------------------
// group settings
// ---------------------------------------------------------------------------

// GroupSettingWhitelist enumerates the override keys accepted for a group.
var GroupSettingWhitelist = []string{
	"personality", "reply_style", "trigger_probability", "reply_frequency",
	"trigger_keywords", "keywords", "enabled", "group_memory",
	"group_memory_enabled", "reply_mode", "whitelist_groups",
	"blacklist_groups", "nicknames", "sandbox_target", "extra",
}

func validGroupSettingKeys() map[string]bool {
	m := make(map[string]bool, len(GroupSettingWhitelist))
	for _, k := range GroupSettingWhitelist {
		m[k] = true
	}
	return m
}

var validSandboxTargetNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ValidSandboxTargetName reports whether name is a safe sandbox target name
// (useful for both sandbox_targets rows and group-level sandbox_target
// overrides). Empty is not a valid target name per se, but group overrides
// treat an empty string as "no override".
func ValidSandboxTargetName(name string) bool {
	return validSandboxTargetNamePattern.MatchString(strings.TrimSpace(name))
}

func validateGroupSettings(in map[string]any) (map[string]any, error) {
	allowed := validGroupSettingKeys()
	out := make(map[string]any, len(in))
	for k, v := range in {
		if !allowed[k] {
			return nil, fmt.Errorf("%w: group setting key %q is not allowed", ErrInvalidInput, k)
		}
		switch k {
		case "sandbox_target":
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("%w: %s must be a string", ErrInvalidInput, k)
			}
			s = strings.TrimSpace(s)
			if s != "" && !ValidSandboxTargetName(s) {
				return nil, fmt.Errorf("%w: sandbox_target must be a safe name (1-64 chars: letters, digits, . _ -)", ErrInvalidInput)
			}
			v = s
		case "personality", "reply_style", "reply_mode":
			if _, ok := v.(string); !ok {
				return nil, fmt.Errorf("%w: %s must be a string", ErrInvalidInput, k)
			}
		case "trigger_probability", "reply_frequency":
			f, ok := toFloat(v)
			if !ok || f < 0 || f > 1 {
				return nil, fmt.Errorf("%w: %s must be a number in [0,1]", ErrInvalidInput, k)
			}
			v = f
		case "trigger_keywords", "keywords", "whitelist_groups", "blacklist_groups", "nicknames":
			list, ok := toStringSlice(v)
			if !ok {
				return nil, fmt.Errorf("%w: %s must be an array of strings", ErrInvalidInput, k)
			}
			v = list
		case "enabled", "group_memory", "group_memory_enabled":
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: %s must be a boolean", ErrInvalidInput, k)
			}
			v = b
		case "extra":
			if _, ok := v.(map[string]any); !ok {
				return nil, fmt.Errorf("%w: extra must be an object", ErrInvalidInput)
			}
		}
		out[k] = v
	}
	return out, nil
}

func toFloat(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, true
	case float32:
		return float64(t), true
	case int:
		return float64(t), true
	case int64:
		return float64(t), true
	default:
		return 0, false
	}
}

func toStringSlice(v any) ([]string, bool) {
	switch t := v.(type) {
	case []string:
		return append([]string{}, t...), true
	case []any:
		out := make([]string, 0, len(t))
		for _, item := range t {
			s, ok := item.(string)
			if !ok {
				return nil, false
			}
			out = append(out, s)
		}
		return out, true
	default:
		return nil, false
	}
}

// GroupSettingInput is the payload for creating/updating a group override.
type GroupSettingInput struct {
	Settings map[string]any
	Model    *GroupModelInput
}

// GroupModelInput is a group-scoped model configuration.
type GroupModelInput struct {
	Provider    string `json:"provider"`
	BaseURL     string `json:"base_url"`
	Model       string `json:"model"`
	APIKey      string `json:"api_key"`
	ClearAPIKey bool   `json:"clear_api_key"`
}

// GroupModelView is the masked model view.
type GroupModelView struct {
	Provider  string `json:"provider"`
	BaseURL   string `json:"base_url"`
	Model     string `json:"model"`
	APIKey    string `json:"api_key"`
	HasAPIKey bool   `json:"has_api_key"`
}

// GroupSettingView is the API view of a group override.
type GroupSettingView struct {
	ID        uint           `json:"id"`
	AgentID   uint           `json:"agent_id"`
	Platform  string         `json:"platform"`
	GroupID   string         `json:"group_id"`
	Version   int            `json:"version"`
	Settings  map[string]any `json:"settings"`
	Model     GroupModelView `json:"model"`
	UpdatedBy uint           `json:"updated_by"`
	CreatedAt time.Time      `json:"created_at"`
	UpdatedAt time.Time      `json:"updated_at"`
}

func (s *Service) groupView(row *db.GroupSetting, reveal bool) (*GroupSettingView, error) {
	apiKey := ""
	if row.ModelAPIKeyEnc != "" {
		if reveal {
			dec, err := s.decrypt(row.ModelAPIKeyEnc)
			if err != nil {
				return nil, err
			}
			apiKey = dec
		} else {
			apiKey = secretcrypto.Mask
		}
	}
	return &GroupSettingView{
		ID: row.ID, AgentID: row.AgentID, Platform: row.Platform, GroupID: row.GroupID,
		Version: row.Version, Settings: decodeJSONMap(row.Settings),
		Model: GroupModelView{
			Provider: row.ModelProvider, BaseURL: row.ModelBaseURL, Model: row.ModelName,
			APIKey: apiKey, HasAPIKey: row.ModelAPIKeyEnc != "",
		},
		UpdatedBy: row.UpdatedBy, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}, nil
}

func (s *Service) findGroupSetting(agentID uint, platform, groupID string) (*db.GroupSetting, error) {
	var row db.GroupSetting
	if err := s.db.Where("agent_id = ? AND platform = ? AND group_id = ?", agentID, platform, groupID).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &row, nil
}

// VerifyGroupAdmin decides whether an IM identity is a group owner/admin for
// the given agent/group. It trusts an explicit platform_role (owner/admin/
// administrator) supplied by the verified IM command layer, or falls back to
// checking that the bound wzai account is an agent owner/admin (or root).
func (s *Service) VerifyGroupAdmin(agentID uint, platform, groupID, imUserID, platformRole string) (bool, string) {
	switch strings.ToLower(strings.TrimSpace(platformRole)) {
	case "owner", "admin", "administrator", "group_owner", "group_admin":
		return true, "platform_role"
	}
	imUserID = strings.TrimSpace(imUserID)
	if imUserID == "" {
		return false, ""
	}
	var ident db.IMIdentity
	if err := s.db.Where("platform = ? AND im_user_id = ?", platform, imUserID).First(&ident).Error; err != nil {
		return false, ""
	}
	u, err := s.GetUserByID(ident.UserID)
	if err != nil {
		return false, ""
	}
	if u.IsRoot {
		return true, "bound_root"
	}
	_, role, err := s.GetAgentRole(agentID, u.ID, false)
	if err != nil {
		return false, ""
	}
	if roleRank(role) >= roleRank(RoleAdmin) {
		return true, "bound_agent_" + role
	}
	return false, ""
}

// GetGroupSetting returns a group override (viewer+ or verified group admin).
func (s *Service) GetGroupSetting(agentID uint, platform, groupID string, actor *db.User, groupAdmin bool) (*GroupSettingView, error) {
	if !groupAdmin {
		if _, _, err := s.requireAgentRole(agentID, actor.ID, actor.IsRoot, RoleViewer); err != nil {
			return nil, err
		}
	}
	row, err := s.findGroupSetting(agentID, platform, groupID)
	if err != nil {
		return nil, err
	}
	return s.groupView(row, false)
}

// ListGroupSettings lists every group override of an agent (viewer+).
func (s *Service) ListGroupSettings(agentID, actorID uint, isRoot bool) ([]GroupSettingView, error) {
	if _, _, err := s.requireAgentRole(agentID, actorID, isRoot, RoleViewer); err != nil {
		return nil, err
	}
	var rows []db.GroupSetting
	if err := s.db.Where("agent_id = ?", agentID).Order("id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]GroupSettingView, 0, len(rows))
	for i := range rows {
		v, err := s.groupView(&rows[i], false)
		if err != nil {
			return nil, err
		}
		out = append(out, *v)
	}
	return out, nil
}

// UpsertGroupSetting creates or updates a group override. Callers must be an
// agent admin/owner/root or a verified group admin.
func (s *Service) UpsertGroupSetting(agentID uint, platform, groupID string, actor *db.User, groupAdmin bool, input GroupSettingInput) (*GroupSettingView, error) {
	platform = strings.TrimSpace(platform)
	groupID = strings.TrimSpace(groupID)
	if platform == "" || groupID == "" {
		return nil, fmt.Errorf("%w: platform and group_id required", ErrInvalidInput)
	}
	if !groupAdmin {
		if _, _, err := s.requireAgentRole(agentID, actor.ID, actor.IsRoot, RoleAdmin); err != nil {
			return nil, err
		}
	}
	settings, err := validateGroupSettings(input.Settings)
	if err != nil {
		return nil, err
	}
	row, err := s.findGroupSetting(agentID, platform, groupID)
	existing := err == nil
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	now := time.Now()
	if !existing {
		row = &db.GroupSetting{AgentID: agentID, Platform: platform, GroupID: groupID, Version: 0, CreatedAt: now}
	}
	row.Version++
	row.Settings = encodeJSON(settings)
	row.UpdatedBy = actor.ID
	row.UpdatedAt = now
	if input.Model != nil {
		m := input.Model
		row.ModelProvider = strings.TrimSpace(m.Provider)
		row.ModelBaseURL = strings.TrimSpace(m.BaseURL)
		row.ModelName = strings.TrimSpace(m.Model)
		if m.ClearAPIKey {
			row.ModelAPIKeyEnc = ""
		} else if m.APIKey != "" && m.APIKey != secretcrypto.Mask {
			enc, eerr := s.encrypt(m.APIKey)
			if eerr != nil {
				return nil, eerr
			}
			row.ModelAPIKeyEnc = enc
		}
	}
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		if existing {
			if uerr := tx.Save(row).Error; uerr != nil {
				return uerr
			}
		} else {
			if cerr := tx.Create(row).Error; cerr != nil {
				return cerr
			}
		}
		rev := db.GroupSettingRevision{
			GroupSettingID: row.ID, AgentID: agentID, Platform: platform, GroupID: groupID,
			Version: row.Version, Settings: row.Settings,
			ModelProvider: row.ModelProvider, ModelBaseURL: row.ModelBaseURL, ModelName: row.ModelName,
			ModelAPIKeyEnc: row.ModelAPIKeyEnc, ChangedBy: actor.ID, CreatedAt: now,
		}
		return tx.Create(&rev).Error
	}); err != nil {
		return nil, err
	}
	s.invalidateGroupSetting(agentID, platform, groupID)
	s.Audit(AuditEntry{
		ActorID: actor.ID, ActorName: actor.Username, AgentID: agentID,
		Action: "group_setting.update", TargetType: "group_setting", TargetID: fmt.Sprintf("%s:%s", platform, groupID),
		Detail: map[string]any{"version": row.Version, "settings": settings, "model_provider": row.ModelProvider, "model": row.ModelName, "group_admin_override": groupAdmin},
	})
	return s.groupView(row, false)
}

// DeleteGroupSetting removes a group override (agent admin+ or group admin).
func (s *Service) DeleteGroupSetting(agentID uint, platform, groupID string, actor *db.User, groupAdmin bool) error {
	if !groupAdmin {
		if _, _, err := s.requireAgentRole(agentID, actor.ID, actor.IsRoot, RoleAdmin); err != nil {
			return err
		}
	}
	row, err := s.findGroupSetting(agentID, platform, groupID)
	if err != nil {
		return err
	}
	if err := s.db.Delete(row).Error; err != nil {
		return err
	}
	s.invalidateGroupSetting(agentID, platform, groupID)
	s.Audit(AuditEntry{ActorID: actor.ID, ActorName: actor.Username, AgentID: agentID, Action: "group_setting.delete", TargetType: "group_setting", TargetID: platform + ":" + groupID})
	return nil
}

// RevealGroupSetting decrypts the group-scoped model API key. The handler must
// verify the caller's password and audit.
func (s *Service) RevealGroupSetting(agentID uint, platform, groupID string, actor *db.User) (*GroupSettingView, error) {
	if _, _, err := s.requireAgentRole(agentID, actor.ID, actor.IsRoot, RoleAdmin); err != nil {
		return nil, err
	}
	row, err := s.findGroupSetting(agentID, platform, groupID)
	if err != nil {
		return nil, err
	}
	return s.groupView(row, true)
}

// IssueGroupAdminToken mints a one-time token proving group admin authority
// for the IM command flow.
func (s *Service) IssueGroupAdminToken(agentID uint, platform, groupID, imUserID, platformRole string, createdBy uint, ttl time.Duration) (string, *db.OneTimeToken, error) {
	if platform == "" || groupID == "" {
		return "", nil, fmt.Errorf("%w: platform and group_id required", ErrInvalidInput)
	}
	raw, tok, err := s.IssueToken(PurposeGroupAdmin, TokenScope{AgentID: agentID, Platform: platform, GroupID: groupID}, ttl,
		map[string]any{"platform": platform, "group_id": groupID, "im_user_id": imUserID, "platform_role": platformRole}, createdBy)
	if err != nil {
		return "", nil, err
	}
	return raw, tok, nil
}

// ---------------------------------------------------------------------------
// SSH sandbox targets
// ---------------------------------------------------------------------------

// SandboxInput is the create/update payload for an SSH sandbox target.
type SandboxInput struct {
	Name               string
	Host               string
	Port               int
	User               string
	AuthType           string
	PrivateKey         string
	Password           string
	WorkingDir         string
	HostKeyFingerprint string
	KnownHostsPath     string
	AllowNetwork       bool
	AllowedTools       []string
	Enabled            *bool
}

// SandboxView is the API view. Secret fields are masked unless revealed.
type SandboxView struct {
	ID                 uint      `json:"id"`
	AgentID            uint      `json:"agent_id"`
	Name               string    `json:"name"`
	Host               string    `json:"host"`
	Port               int       `json:"port"`
	User               string    `json:"user"`
	AuthType           string    `json:"auth_type"`
	PrivateKey         string    `json:"private_key,omitempty"`
	Password           string    `json:"password,omitempty"`
	HasPrivateKey      bool      `json:"has_private_key"`
	HasPassword        bool      `json:"has_password"`
	WorkingDir         string    `json:"working_dir"`
	HostKeyFingerprint string    `json:"host_key_fingerprint"`
	KnownHostsPath     string    `json:"known_hosts_path"`
	AllowNetwork       bool      `json:"allow_network"`
	AllowedTools       []string  `json:"allowed_tools"`
	Enabled            bool      `json:"enabled"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}

func (s *Service) sandboxView(row *db.SandboxTarget, reveal bool) (*SandboxView, error) {
	v := &SandboxView{
		ID: row.ID, AgentID: row.AgentID, Name: row.Name, Host: row.Host, Port: row.Port,
		User: row.User, AuthType: row.AuthType, WorkingDir: row.WorkingDir,
		HostKeyFingerprint: row.HostKeyFingerprint, KnownHostsPath: row.KnownHostsPath,
		AllowNetwork: row.AllowNetwork, Enabled: row.Enabled,
		HasPrivateKey: row.PrivateKeyEnc != "", HasPassword: row.PasswordEnc != "",
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
	v.AllowedTools = []string{}
	if row.AllowedTools != "" {
		_ = json.Unmarshal([]byte(row.AllowedTools), &v.AllowedTools)
	}
	if reveal {
		if row.PrivateKeyEnc != "" {
			dec, err := s.decrypt(row.PrivateKeyEnc)
			if err != nil {
				return nil, err
			}
			v.PrivateKey = dec
		}
		if row.PasswordEnc != "" {
			dec, err := s.decrypt(row.PasswordEnc)
			if err != nil {
				return nil, err
			}
			v.Password = dec
		}
	} else {
		if row.PrivateKeyEnc != "" {
			v.PrivateKey = secretcrypto.Mask
		}
		if row.PasswordEnc != "" {
			v.Password = secretcrypto.Mask
		}
	}
	return v, nil
}

// ListSandboxes lists an agent's SSH sandbox targets (viewer+, masked).
func (s *Service) ListSandboxes(agentID, actorID uint, isRoot bool) ([]SandboxView, error) {
	if _, _, err := s.requireAgentRole(agentID, actorID, isRoot, RoleViewer); err != nil {
		return nil, err
	}
	var rows []db.SandboxTarget
	if err := s.db.Where("agent_id = ?", agentID).Order("id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]SandboxView, 0, len(rows))
	for i := range rows {
		v, err := s.sandboxView(&rows[i], false)
		if err != nil {
			return nil, err
		}
		out = append(out, *v)
	}
	return out, nil
}

// CreateSandbox creates an SSH sandbox target (admin+/root).
func (s *Service) CreateSandbox(agentID uint, actor *db.User, in SandboxInput) (*SandboxView, error) {
	if _, _, err := s.requireAgentRole(agentID, actor.ID, actor.IsRoot, RoleAdmin); err != nil {
		return nil, err
	}
	in.Name = strings.TrimSpace(in.Name)
	in.Host = strings.TrimSpace(in.Host)
	if in.Name == "" || in.Host == "" {
		return nil, fmt.Errorf("%w: name and host required", ErrInvalidInput)
	}
	if !ValidSandboxTargetName(in.Name) {
		return nil, fmt.Errorf("%w: name must be a safe name (1-64 chars: letters, digits, . _ -)", ErrInvalidInput)
	}
	if in.Port == 0 {
		in.Port = 22
	}
	if in.Port < 1 || in.Port > 65535 {
		return nil, fmt.Errorf("%w: invalid port", ErrInvalidInput)
	}
	if in.AuthType == "" {
		if in.Password != "" && in.PrivateKey == "" {
			in.AuthType = "password"
		} else {
			in.AuthType = "key"
		}
	}
	switch in.AuthType {
	case "key", "password", "none":
	default:
		return nil, fmt.Errorf("%w: auth_type must be key, password or none", ErrInvalidInput)
	}
	var existing db.SandboxTarget
	if err := s.db.Where("agent_id = ? AND name = ?", agentID, in.Name).First(&existing).Error; err == nil {
		return nil, ErrSandboxExists
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	if limit := s.quotaLimit("max_sandboxes_per_agent"); limit > 0 {
		var count int64
		if err := s.db.Model(&db.SandboxTarget{}).Where("agent_id = ?", agentID).Count(&count).Error; err != nil {
			return nil, err
		}
		if int(count) >= limit {
			return nil, ErrQuotaExceeded
		}
	}
	keyEnc, err := s.encrypt(in.PrivateKey)
	if err != nil {
		return nil, err
	}
	pwEnc, err := s.encrypt(in.Password)
	if err != nil {
		return nil, err
	}
	tools := in.AllowedTools
	if tools == nil {
		tools = []string{}
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	row := db.SandboxTarget{
		AgentID: agentID, Name: in.Name, Host: in.Host, Port: in.Port, User: in.User,
		AuthType: in.AuthType, PrivateKeyEnc: keyEnc, PasswordEnc: pwEnc,
		WorkingDir: in.WorkingDir, HostKeyFingerprint: strings.TrimSpace(in.HostKeyFingerprint),
		KnownHostsPath: strings.TrimSpace(in.KnownHostsPath), AllowNetwork: in.AllowNetwork,
		AllowedTools: encodeJSON(tools), Enabled: enabled, CreatedBy: actor.ID,
	}
	if err := s.db.Create(&row).Error; err != nil {
		return nil, err
	}
	s.Audit(AuditEntry{ActorID: actor.ID, ActorName: actor.Username, AgentID: agentID, Action: "sandbox.create", TargetType: "sandbox_target", TargetID: formatID(row.ID), Detail: map[string]any{"name": in.Name, "host": in.Host, "port": in.Port, "auth_type": in.AuthType, "allow_network": in.AllowNetwork, "enabled": enabled}})
	return s.sandboxView(&row, false)
}

// SandboxPatch holds optional updates for a sandbox target.
type SandboxPatch struct {
	Name               *string
	Host               *string
	Port               *int
	User               *string
	AuthType           *string
	PrivateKey         *string
	Password           *string
	WorkingDir         *string
	HostKeyFingerprint *string
	KnownHostsPath     *string
	AllowNetwork       *bool
	AllowedTools       *[]string
	Enabled            *bool
}

// UpdateSandbox mutates a sandbox target (admin+/root).
func (s *Service) UpdateSandbox(agentID, sandboxID uint, actor *db.User, p SandboxPatch) (*SandboxView, error) {
	if _, _, err := s.requireAgentRole(agentID, actor.ID, actor.IsRoot, RoleAdmin); err != nil {
		return nil, err
	}
	var row db.SandboxTarget
	if err := s.db.Where("id = ? AND agent_id = ?", sandboxID, agentID).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if p.Name != nil {
		name := strings.TrimSpace(*p.Name)
		if name == "" {
			return nil, fmt.Errorf("%w: name required", ErrInvalidInput)
		}
		if !ValidSandboxTargetName(name) {
			return nil, fmt.Errorf("%w: name must be a safe name (1-64 chars: letters, digits, . _ -)", ErrInvalidInput)
		}
		if name != row.Name {
			var dup db.SandboxTarget
			if err := s.db.Where("agent_id = ? AND name = ? AND id <> ?", agentID, name, row.ID).First(&dup).Error; err == nil {
				return nil, ErrSandboxExists
			}
		}
		row.Name = name
	}
	if p.Host != nil {
		row.Host = strings.TrimSpace(*p.Host)
	}
	if p.Port != nil {
		if *p.Port < 1 || *p.Port > 65535 {
			return nil, fmt.Errorf("%w: invalid port", ErrInvalidInput)
		}
		row.Port = *p.Port
	}
	if p.User != nil {
		row.User = *p.User
	}
	if p.AuthType != nil {
		switch *p.AuthType {
		case "key", "password", "none":
			row.AuthType = *p.AuthType
		default:
			return nil, fmt.Errorf("%w: invalid auth_type", ErrInvalidInput)
		}
	}
	if p.PrivateKey != nil {
		if *p.PrivateKey == "" || *p.PrivateKey == secretcrypto.Mask {
			// empty or mask means "unchanged"
		} else {
			enc, err := s.encrypt(*p.PrivateKey)
			if err != nil {
				return nil, err
			}
			row.PrivateKeyEnc = enc
		}
	}
	if p.Password != nil {
		if *p.Password == "" || *p.Password == secretcrypto.Mask {
			// unchanged
		} else {
			enc, err := s.encrypt(*p.Password)
			if err != nil {
				return nil, err
			}
			row.PasswordEnc = enc
		}
	}
	if p.WorkingDir != nil {
		row.WorkingDir = *p.WorkingDir
	}
	if p.HostKeyFingerprint != nil {
		row.HostKeyFingerprint = strings.TrimSpace(*p.HostKeyFingerprint)
	}
	if p.KnownHostsPath != nil {
		row.KnownHostsPath = strings.TrimSpace(*p.KnownHostsPath)
	}
	if p.AllowNetwork != nil {
		row.AllowNetwork = *p.AllowNetwork
	}
	if p.AllowedTools != nil {
		row.AllowedTools = encodeJSON(*p.AllowedTools)
	}
	if p.Enabled != nil {
		row.Enabled = *p.Enabled
	}
	if err := s.db.Save(&row).Error; err != nil {
		return nil, err
	}
	s.Audit(AuditEntry{ActorID: actor.ID, ActorName: actor.Username, AgentID: agentID, Action: "sandbox.update", TargetType: "sandbox_target", TargetID: formatID(row.ID), Detail: map[string]any{"name": row.Name, "host": row.Host, "port": row.Port, "auth_type": row.AuthType, "allow_network": row.AllowNetwork, "enabled": row.Enabled}})
	return s.sandboxView(&row, false)
}

// DeleteSandbox removes a sandbox target (admin+/root).
func (s *Service) DeleteSandbox(agentID, sandboxID uint, actor *db.User) error {
	if _, _, err := s.requireAgentRole(agentID, actor.ID, actor.IsRoot, RoleAdmin); err != nil {
		return err
	}
	res := s.db.Where("id = ? AND agent_id = ?", sandboxID, agentID).Delete(&db.SandboxTarget{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	s.Audit(AuditEntry{ActorID: actor.ID, ActorName: actor.Username, AgentID: agentID, Action: "sandbox.delete", TargetType: "sandbox_target", TargetID: formatID(sandboxID)})
	return nil
}

// RevealSandbox returns decrypted credentials for a sandbox target. Admin+ or
// root only; the webui handler must verify the caller's password and audit.
func (s *Service) RevealSandbox(agentID, sandboxID uint, actor *db.User) (*SandboxView, error) {
	if _, _, err := s.requireAgentRole(agentID, actor.ID, actor.IsRoot, RoleAdmin); err != nil {
		return nil, err
	}
	var row db.SandboxTarget
	if err := s.db.Where("id = ? AND agent_id = ?", sandboxID, agentID).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return s.sandboxView(&row, true)
}

// FindSandbox returns one sandbox row (masked view) for a viewer+ caller.
func (s *Service) GetSandbox(agentID, sandboxID, actorID uint, isRoot bool) (*SandboxView, error) {
	if _, _, err := s.requireAgentRole(agentID, actorID, isRoot, RoleViewer); err != nil {
		return nil, err
	}
	var row db.SandboxTarget
	if err := s.db.Where("id = ? AND agent_id = ?", sandboxID, agentID).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return s.sandboxView(&row, false)
}
