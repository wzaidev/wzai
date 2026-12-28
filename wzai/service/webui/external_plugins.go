package webui

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/wzai/wzai/internal/accounts"
	"github.com/wzai/wzai/pluginabi"
)

// ---------------------------------------------------------------------------
// External plugin permission management API
// ---------------------------------------------------------------------------
//
// External plugins declare permissions in plugin.register. Sensitive
// capabilities (terminal/network/filesystem) must be approved explicitly by an
// administrator. These endpoints expose the permission/load state and allow
// root/admin operators to grant or revoke permissions.

func normalizeExternalPluginInfo(p ExternalPluginInfo) ExternalPluginInfo {
	if p.Kind == "" {
		p.Kind = "plugin"
	}
	if p.RequestedPermissions == nil {
		p.RequestedPermissions = []string{}
	}
	if p.GrantedPermissions == nil {
		p.GrantedPermissions = []string{}
	}
	if p.MissingPermissions == nil {
		p.MissingPermissions = []string{}
	}
	return p
}

func (s *Service) externalPluginList() []ExternalPluginInfo {
	if s.Bridge == nil || s.Bridge.ExternalPlugins == nil {
		return []ExternalPluginInfo{}
	}
	list := s.Bridge.ExternalPlugins()
	out := make([]ExternalPluginInfo, 0, len(list))
	for _, p := range list {
		out = append(out, normalizeExternalPluginInfo(p))
	}
	return out
}

func (s *Service) findExternalPlugin(name string) (ExternalPluginInfo, bool) {
	for _, p := range s.externalPluginList() {
		if p.Name == name {
			return p, true
		}
	}
	return ExternalPluginInfo{}, false
}

func (s *Service) apiExternalPlugins(w http.ResponseWriter, r *http.Request) {
	writeJSONReq(w, r, s.externalPluginList())
}

func (s *Service) apiReloadExternalPlugins(w http.ResponseWriter, r *http.Request) {
	if s.Bridge == nil || s.Bridge.ReloadExternalPlugins == nil {
		writeErrorReq(w, r, CodeInternal, "external plugin reload unavailable")
		return
	}
	actorName := ""
	if u, ok := s.userFromRequest(r); ok {
		actorName = u.Name
	}
	if err := s.Bridge.ReloadExternalPlugins(); err != nil {
		writeErrorReq(w, r, CodeInternal, err.Error())
		return
	}
	s.auditPluginPermissionAction(r, actorName, "plugin.external.reload", "reload", nil, nil)
	writeJSONReq(w, r, s.externalPluginList())
}

func (s *Service) apiGrantExternalPluginPermissions(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requirePluginManager(w, r)
	if !ok {
		return
	}
	if s.Bridge == nil || s.Bridge.GrantPluginPermissions == nil {
		writeErrorReq(w, r, CodeInternal, "plugin permission manager unavailable")
		return
	}
	name := strings.TrimSpace(r.PathValue("name"))
	if name == "" {
		writeErrorReq(w, r, CodeBadRequest, "plugin name is required")
		return
	}
	var body struct {
		Permissions []string `json:"permissions"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		badJSON(w, r, err)
		return
	}
	perms, err := validateExternalPluginPermissions(body.Permissions)
	if err != nil {
		writeErrorReq(w, r, CodeBadRequest, err.Error())
		return
	}
	if len(perms) == 0 {
		writeErrorReq(w, r, CodeBadRequest, "no permissions specified")
		return
	}
	// Granting a sensitive capability requires root or the admin permission;
	// merely having plugin management permission is not sufficient.
	for _, p := range perms {
		if pluginabi.IsSensitivePermission(p) && !s.isRootOrAdmin(u) {
			writeErrorReq(w, r, CodeForbidden, "forbidden: root or admin required to grant sensitive plugin permissions")
			return
		}
	}
	before, found := s.findExternalPlugin(name)
	if !found {
		writeErrorReq(w, r, CodeNotFound, "external plugin not found: "+name)
		return
	}
	if err := s.Bridge.GrantPluginPermissions(name, perms, u.Name); err != nil {
		writePluginPermissionError(w, r, err)
		return
	}
	s.auditPluginPermissionAction(r, u.Name, "plugin.permission.grant", name, perms, nil)

	var reloadErr error
	if s.Bridge.ReloadExternalPlugins != nil {
		reloadErr = s.Bridge.ReloadExternalPlugins()
	}
	updated, ok := s.findExternalPlugin(name)
	if !ok {
		updated = before
	}
	if reloadErr != nil {
		updated.Message = "permissions saved, but reload failed: " + reloadErr.Error()
	}
	writeJSONReq(w, r, normalizeExternalPluginInfo(updated))
}

func (s *Service) apiRevokeExternalPluginPermissions(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requirePluginManager(w, r)
	if !ok {
		return
	}
	if s.Bridge == nil || s.Bridge.RevokePluginPermissions == nil {
		writeErrorReq(w, r, CodeInternal, "plugin permission manager unavailable")
		return
	}
	name := strings.TrimSpace(r.PathValue("name"))
	if name == "" {
		writeErrorReq(w, r, CodeBadRequest, "plugin name is required")
		return
	}
	var body struct {
		Permissions []string `json:"permissions"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			badJSON(w, r, err)
			return
		}
	}
	perms, err := validateExternalPluginPermissions(body.Permissions)
	if err != nil {
		writeErrorReq(w, r, CodeBadRequest, err.Error())
		return
	}
	before, found := s.findExternalPlugin(name)
	if !found {
		writeErrorReq(w, r, CodeNotFound, "external plugin not found: "+name)
		return
	}
	if err := s.Bridge.RevokePluginPermissions(name, perms, u.Name); err != nil {
		writePluginPermissionError(w, r, err)
		return
	}
	audited := perms
	if len(audited) == 0 {
		audited = before.GrantedPermissions
	}
	s.auditPluginPermissionAction(r, u.Name, "plugin.permission.revoke", name, audited, nil)

	updated, ok := s.findExternalPlugin(name)
	if !ok {
		updated = before
	}
	updated = normalizeExternalPluginInfo(updated)
	if before.Loaded || updated.Loaded {
		updated.ReloadRequired = true
		updated.Message = "插件已加载，撤销权限需重载插件或重启后生效"
	}
	writeJSONReq(w, r, updated)
}

// requirePluginManager resolves the caller for permission mutations. Routes are
// already guarded by PermPlugins; this helper also returns the actor name.
func (s *Service) requirePluginManager(w http.ResponseWriter, r *http.Request) (*User, bool) {
	u, ok := s.userFromRequest(r)
	if !ok {
		writeErrorReq(w, r, CodeUnauthorized, "unauthorized")
		return nil, false
	}
	return u, true
}

// isRootOrAdmin reports whether u is root or carries the admin permission.
func (s *Service) isRootOrAdmin(u *User) bool {
	if u == nil {
		return false
	}
	if u.Name == "root" {
		return true
	}
	if s.users == nil {
		return false
	}
	for _, p := range s.users.PermsForUser(u.Name) {
		if p == "*" || p == PermAdmin {
			return true
		}
	}
	return false
}

func validateExternalPluginPermissions(perms []string) ([]string, error) {
	normalized := pluginabi.NormalizePermissions(perms)
	for _, p := range normalized {
		if !pluginabi.IsKnownPermission(p) {
			return nil, errors.New("unknown plugin permission \"" + p + "\"")
		}
	}
	return normalized, nil
}

func writePluginPermissionError(w http.ResponseWriter, r *http.Request, err error) {
	msg := err.Error()
	if strings.Contains(msg, "unknown plugin permission") ||
		strings.Contains(msg, "no permissions specified") ||
		strings.Contains(msg, "plugin name is required") {
		writeErrorReq(w, r, CodeBadRequest, msg)
		return
	}
	writeErrorReq(w, r, CodeInternal, msg)
}

// auditPluginPermissionAction records grant/revoke/reload actions in the
// DB-backed audit log when accounts are available. Legacy file-mode auth has no
// audit store, so the durable record is data/plugin_permissions.json itself.
func (s *Service) auditPluginPermissionAction(r *http.Request, actorName, action, plugin string, perms []string, extra map[string]any) {
	if s.accounts == nil {
		return
	}
	detail := map[string]any{"actor": actorName}
	if perms != nil {
		detail["permissions"] = perms
	}
	for k, v := range extra {
		detail[k] = v
	}
	if acc, ok := s.currentAccount(r); ok {
		s.auditRequest(r, acc, 0, action, "external_plugin", plugin, detail)
		return
	}
	s.accounts.Audit(accounts.AuditEntry{
		ActorName:  actorName,
		Action:     action,
		TargetType: "external_plugin",
		TargetID:   plugin,
		Detail:     detail,
		IP:         clientIP(r),
	})
}
