package core

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Role is the framework permission ladder, ordered from weakest to strongest.
// The names mirror mioku/karin so plugin manifests can be shared:
//
//	master  配置里的 bot 主人（owners）
//	owner   主人，或当前群的群主
//	admin   主人/管理员，或当前群的群主/管理员
//	member  任何人
type Role string

const (
	RoleMember Role = "member"
	RoleAdmin  Role = "admin"
	RoleOwner  Role = "owner"
	RoleMaster Role = "master"
)

// Level returns the numeric weight of a role (member=0 .. master=3).
func (r Role) Level() int {
	switch r {
	case RoleMaster:
		return 3
	case RoleOwner:
		return 2
	case RoleAdmin:
		return 1
	default:
		return 0
	}
}

// Allows reports whether r satisfies the requirement need.
func (r Role) Allows(need Role) bool {
	if need == "" || need == RoleMember {
		return true
	}
	return r.Level() >= need.Level()
}

// ParseRole normalizes a role name; unknown values fall back to member.
func ParseRole(v string) Role {
	switch Role(v) {
	case RoleMaster, RoleOwner, RoleAdmin:
		return Role(v)
	default:
		return RoleMember
	}
}

// AccessAction is an explicit allow/block decision from the access-control file.
type AccessAction string

const (
	ActionAllow AccessAction = "allow"
	ActionBlock AccessAction = "block"
)

// AccessScope holds per-plugin and per-command rules for one scope.
type AccessScope struct {
	Plugins  map[string]AccessAction            `json:"plugins,omitempty"`
	Commands map[string]map[string]AccessAction `json:"commands,omitempty"`
	// Events optionally gates raw routes (message.group, notice.* ...).
	Events map[string]AccessAction `json:"events,omitempty"`
}

// AccessControl mirrors mioku's config/core/access-control.json. Resolution
// order is user -> group -> global, and inside a scope a command rule wins
// over a plugin rule.
type AccessControl struct {
	Version int                    `json:"version"`
	Global  AccessScope            `json:"global"`
	Groups  map[string]AccessScope `json:"groups"`
	Users   map[string]AccessScope `json:"users"`
}

// LoadAccessControl reads an access-control JSON file. A missing file yields
// an empty (nil) policy that allows everything.
func LoadAccessControl(path string) (*AccessControl, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	if len(raw) == 0 {
		return nil, nil
	}
	var a AccessControl
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, fmt.Errorf("access-control %s: %w", path, err)
	}
	if a.Version == 0 {
		a.Version = 1
	}
	return &a, nil
}

// SaveAccessControl persists the policy atomically.
func SaveAccessControl(path string, a *AccessControl) error {
	if a == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(a, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Resolve returns the effective action for plugin/command in a scope chain.
// An empty action means "no rule".
func (a *AccessControl) Resolve(userID, groupID, plugin, command string) AccessAction {
	if a == nil {
		return ""
	}
	scopes := make([]*AccessScope, 0, 3)
	if userID != "" {
		if s, ok := a.Users[userID]; ok {
			scopes = append(scopes, &s)
		}
	}
	if groupID != "" {
		if s, ok := a.Groups[groupID]; ok {
			scopes = append(scopes, &s)
		}
	}
	scopes = append(scopes, &a.Global)
	for _, s := range scopes {
		if s == nil {
			continue
		}
		if command != "" {
			if byPlugin, ok := s.Commands[plugin]; ok {
				if act, ok := byPlugin[command]; ok && act != "" {
					return act
				}
			}
		}
		if act, ok := s.Plugins[plugin]; ok && act != "" {
			return act
		}
	}
	return ""
}

// Permission resolves roles and access-control decisions for events.
type Permission struct {
	mu     sync.RWMutex
	owners map[string]struct{}
	admins map[string]struct{}
	access *AccessControl
}

// NewPermission creates an empty permission resolver.
func NewPermission() *Permission {
	return &Permission{owners: map[string]struct{}{}, admins: map[string]struct{}{}}
}

// SetOwners / SetAdmins replace the configured id lists.
func (p *Permission) SetOwners(ids []any) { p.set(ids, true) }
func (p *Permission) SetAdmins(ids []any) { p.set(ids, false) }

func (p *Permission) set(ids []any, owner bool) {
	m := make(map[string]struct{}, len(ids))
	for _, v := range ids {
		if s := toString(v); s != "" && s != "<nil>" {
			m[s] = struct{}{}
		}
	}
	p.mu.Lock()
	if owner {
		p.owners = m
	} else {
		p.admins = m
	}
	p.mu.Unlock()
}

// AddAdmin 运行期追加一个管理员 ID（不替换已有名单）。
//
// 用于适配器把自身控制台用户登记为管理员（例如 stdin 的 self_id）。
func (p *Permission) AddAdmin(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	p.mu.Lock()
	if p.admins == nil {
		p.admins = map[string]struct{}{}
	}
	p.admins[id] = struct{}{}
	p.mu.Unlock()
}

// SetAccess swaps the access-control policy.
func (p *Permission) SetAccess(a *AccessControl) {
	p.mu.Lock()
	p.access = a
	p.mu.Unlock()
}

// Access returns the current policy (may be nil).
func (p *Permission) Access() *AccessControl {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.access
}

// IsMaster reports whether id is a configured owner.
func (p *Permission) IsMaster(id string) bool {
	if p == nil {
		return false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	_, ok := p.owners[id]
	return ok
}

// IsConfiguredAdmin reports whether id is a configured admin.
func (p *Permission) IsConfiguredAdmin(id string) bool {
	if p == nil {
		return false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	_, ok := p.admins[id]
	return ok
}

// RoleOf computes the role of an event's sender, taking group identity into
// account exactly like mioku's permissions module.
func (p *Permission) RoleOf(e *Event) Role {
	if p == nil || e == nil {
		return RoleMember
	}
	id := e.UserID
	if id == "" {
		id = e.Sender.UserID
	}
	master := id != "" && p.IsMaster(id)
	groupOwner := e.MessageType == "group" && e.Sender.Role == "owner"
	owner := master || groupOwner
	groupAdmin := e.MessageType == "group" && (e.Sender.Role == "owner" || e.Sender.Role == "admin")
	admin := owner || p.IsConfiguredAdmin(id) || groupAdmin
	switch {
	case master:
		return RoleMaster
	case owner:
		return RoleOwner
	case admin:
		return RoleAdmin
	default:
		return RoleMember
	}
}

// Allows checks a role requirement for the event.
func (p *Permission) Allows(e *Event, need Role) bool {
	if p == nil {
		return need == "" || need == RoleMember
	}
	return p.RoleOf(e).Allows(need)
}

// Allowed applies access-control rules. Privileged users bypass rules, but not
// role requirements (which are checked separately via Allows).
func (p *Permission) Allowed(e *Event, plugin, command string) bool {
	if p == nil {
		return true
	}
	p.mu.RLock()
	access := p.access
	p.mu.RUnlock()
	if access == nil {
		return true
	}
	if p.RoleOf(e).Level() >= RoleAdmin.Level() {
		return true
	}
	userID, groupID := "", ""
	if e != nil {
		userID = e.UserID
		if userID == "" {
			userID = e.Sender.UserID
		}
		groupID = e.GroupID
	}
	return access.Resolve(userID, groupID, plugin, command) != ActionBlock
}
