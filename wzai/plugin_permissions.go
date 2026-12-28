package wzai

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/wzai/wzai/pluginabi"
	"github.com/wzai/wzai/pluginhost"
)

// Plugin permission model
// -----------------------
//
// External plugins declare permissions in plugin.register (PluginInfo.Permissions).
// Basic permissions (events/send_message/log/config/service/adapter) are
// informational and keep backwards compatibility for legacy plugins that
// declare nothing. Sensitive permissions (terminal/network/filesystem) require
// an explicit grant persisted in data/plugin_permissions.json. Until granted,
// a plugin that declares a sensitive permission is NOT loaded / setup is not
// called, and the state is visible through ListPluginPermissionStates.
//
// The host API layer (pluginhost) additionally checks the handle's granted set
// on every host.exec/host.http/host.readFile/host.writeFile (and host.call)
// request. Legacy plugins without declarations keep the old basic host APIs
// but are denied sensitive capabilities by default.

const (
	// PluginPermissionsRelPath is the persistent permission grant store,
	// relative to the runtime deployment directory (cwd).
	PluginPermissionsRelPath = "data/plugin_permissions.json"

	pluginPermissionsVersion = 1

	PluginPermissionStatusPending  = "pending"
	PluginPermissionStatusGranted  = "granted"
	PluginPermissionStatusDenied   = "denied"
	PluginPermissionStatusError    = "error"
	PluginPermissionStatusDisabled = "disabled"

	pluginPermissionActionGrant  = "grant"
	pluginPermissionActionRevoke = "revoke"
)

// PluginPermissionAudit is one audit trail entry for a grant/revoke action.
type PluginPermissionAudit struct {
	Action      string   `json:"action"`
	Permissions []string `json:"permissions,omitempty"`
	Actor       string   `json:"actor"`
	Time        string   `json:"time"`
}

// PluginPermissionRecord is the persisted grant record for a single plugin.
type PluginPermissionRecord struct {
	Permissions []string                `json:"permissions"`
	ApprovedBy  string                  `json:"approved_by,omitempty"`
	ApprovedAt  string                  `json:"approved_at,omitempty"`
	RevokedBy   string                  `json:"revoked_by,omitempty"`
	RevokedAt   string                  `json:"revoked_at,omitempty"`
	UpdatedAt   string                  `json:"updated_at,omitempty"`
	History     []PluginPermissionAudit `json:"history,omitempty"`
}

// PluginPermissionsFile is the on-disk permission store format:
//
//	{
//	  "version": 1,
//	  "plugins": {
//	    "echo": {
//	      "permissions": ["terminal", "network"],
//	      "approved_by": "admin",
//	      "approved_at": "2026-01-01T00:00:00Z",
//	      ...
//	    }
//	  }
//	}
type PluginPermissionsFile struct {
	Version int                               `json:"version"`
	Plugins map[string]PluginPermissionRecord `json:"plugins"`
}

// PluginPermissionState is a queryable per-plugin permission/load state for the
// CLI and WebUI. Status is one of: pending, granted, denied, error, disabled.
type PluginPermissionState struct {
	Name       string   `json:"name"`
	Path       string   `json:"path,omitempty"`
	Kind       string   `json:"kind,omitempty"`
	Status     string   `json:"status"`
	Declared   []string `json:"declared,omitempty"`
	Granted    []string `json:"granted,omitempty"`
	Missing    []string `json:"missing,omitempty"`
	Reason     string   `json:"reason,omitempty"`
	ApprovedBy string   `json:"approved_by,omitempty"`
	ApprovedAt string   `json:"approved_at,omitempty"`
	RevokedBy  string   `json:"revoked_by,omitempty"`
	RevokedAt  string   `json:"revoked_at,omitempty"`
	UpdatedAt  string   `json:"updated_at,omitempty"`
	LastSeen   string   `json:"last_seen,omitempty"`
}

var (
	pluginPermissionsFileMu sync.Mutex
	pluginObservationsMu    sync.Mutex
	// pluginObservations is keyed by canonical cwd -> plugin name.
	pluginObservations = map[string]map[string]permissionObservation{}

	pluginTempSeqMu sync.Mutex
	pluginTempSeq   uint64
)

type permissionObservation struct {
	Name        string
	Path        string
	Kind        string
	Declared    []string
	FixedStatus string // "", "error", "disabled"
	Reason      string
	LastSeen    time.Time
}

func canonicalCWD(cwd string) string {
	if strings.TrimSpace(cwd) == "" {
		cwd = "."
	}
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return filepath.Clean(cwd)
	}
	return abs
}

// pluginPermissionsPath returns the permission store path for cwd.
func pluginPermissionsPath(cwd string) string {
	return filepath.Join(cwd, filepath.FromSlash(PluginPermissionsRelPath))
}

// loadPluginPermissionsFile reads and validates the permission store.
// Missing file => empty store. Corrupt/invalid file => error (fail closed).
func loadPluginPermissionsFile(cwd string) (*PluginPermissionsFile, error) {
	path := pluginPermissionsPath(cwd)
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &PluginPermissionsFile{
				Version: pluginPermissionsVersion,
				Plugins: map[string]PluginPermissionRecord{},
			}, nil
		}
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil, fmt.Errorf("plugin permissions file %s is empty/corrupt", path)
	}
	var f PluginPermissionsFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("plugin permissions file %s is corrupt: %w", path, err)
	}
	if f.Version != 0 && f.Version != pluginPermissionsVersion {
		return nil, fmt.Errorf("plugin permissions file %s has unsupported version %d", path, f.Version)
	}
	if f.Plugins == nil {
		f.Plugins = map[string]PluginPermissionRecord{}
	}
	for name, rec := range f.Plugins {
		rec.Permissions = pluginabi.NormalizePermissions(rec.Permissions)
		sort.Strings(rec.Permissions)
		f.Plugins[name] = rec
	}
	return &f, nil
}

// savePluginPermissionsFile atomically writes the permission store.
func savePluginPermissionsFile(cwd string, f *PluginPermissionsFile) error {
	if f.Version == 0 {
		f.Version = pluginPermissionsVersion
	}
	if f.Plugins == nil {
		f.Plugins = map[string]PluginPermissionRecord{}
	}
	path := pluginPermissionsPath(cwd)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create permission store dir: %w", err)
	}
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return fmt.Errorf("encode plugin permissions: %w", err)
	}
	raw = append(raw, '\n')

	pluginTempSeqMu.Lock()
	pluginTempSeq++
	seq := pluginTempSeq
	pluginTempSeqMu.Unlock()
	tmp := fmt.Sprintf("%s.tmp-%d-%d", path, os.Getpid(), seq)
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return fmt.Errorf("write temp permission store: %w", err)
	}
	if file, err := os.OpenFile(tmp, os.O_RDWR, 0o644); err == nil {
		_ = file.Sync()
		_ = file.Close()
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("replace permission store: %w", err)
	}
	return nil
}

// ReadPluginPermissions returns the parsed permission store for cwd. It fails
// closed: a corrupt file returns both an empty store and an error.
func ReadPluginPermissions(cwd string) (*PluginPermissionsFile, error) {
	pluginPermissionsFileMu.Lock()
	defer pluginPermissionsFileMu.Unlock()
	f, err := loadPluginPermissionsFile(cwd)
	if err != nil {
		return &PluginPermissionsFile{
			Version: pluginPermissionsVersion,
			Plugins: map[string]PluginPermissionRecord{},
		}, err
	}
	return f, nil
}

func validatePermissionList(perms []string) ([]string, error) {
	normalized := pluginabi.NormalizePermissions(perms)
	for _, p := range normalized {
		if !pluginabi.IsKnownPermission(p) {
			return nil, fmt.Errorf("unknown plugin permission %q", p)
		}
	}
	return normalized, nil
}

// GrantPluginPermissions grants permissions to a plugin and persists the
// approval audit record (actor + timestamp + history) in
// data/plugin_permissions.json.
func GrantPluginPermissions(cwd, name string, perms []string, actor string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("plugin name is required")
	}
	normalized, err := validatePermissionList(perms)
	if err != nil {
		return err
	}
	if len(normalized) == 0 {
		return fmt.Errorf("no permissions specified")
	}
	if strings.TrimSpace(actor) == "" {
		actor = "unknown"
	}
	now := time.Now().UTC().Format(time.RFC3339)

	pluginPermissionsFileMu.Lock()
	defer pluginPermissionsFileMu.Unlock()
	f, err := loadPluginPermissionsFile(cwd)
	if err != nil {
		// Fail closed: do not overwrite a corrupt audit store silently.
		return err
	}
	rec := f.Plugins[name]
	set := map[string]bool{}
	for _, p := range rec.Permissions {
		set[pluginabi.NormalizePermission(p)] = true
	}
	for _, p := range normalized {
		set[p] = true
	}
	rec.Permissions = sortedPermissionSet(set)
	rec.ApprovedBy = actor
	rec.ApprovedAt = now
	rec.UpdatedAt = now
	rec.RevokedBy = ""
	rec.RevokedAt = ""
	rec.History = append(rec.History, PluginPermissionAudit{
		Action:      pluginPermissionActionGrant,
		Permissions: normalized,
		Actor:       actor,
		Time:        now,
	})
	f.Plugins[name] = rec
	if err := savePluginPermissionsFile(cwd, f); err != nil {
		return err
	}
	return nil
}

// RevokePluginPermissions revokes permissions from a plugin. An empty perms
// slice revokes all currently granted permissions. The audit record stays in
// the store so ListPluginPermissionStates can report a denied state.
func RevokePluginPermissions(cwd, name string, perms []string, actor string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("plugin name is required")
	}
	normalized, err := validatePermissionList(perms)
	if err != nil {
		return err
	}
	if strings.TrimSpace(actor) == "" {
		actor = "unknown"
	}
	now := time.Now().UTC().Format(time.RFC3339)

	pluginPermissionsFileMu.Lock()
	defer pluginPermissionsFileMu.Unlock()
	f, err := loadPluginPermissionsFile(cwd)
	if err != nil {
		return err
	}
	rec, ok := f.Plugins[name]
	if !ok {
		rec = PluginPermissionRecord{}
	}
	revoked := normalized
	if len(normalized) == 0 {
		revoked = append([]string(nil), rec.Permissions...)
		rec.Permissions = nil
	} else {
		remove := map[string]bool{}
		for _, p := range normalized {
			remove[p] = true
		}
		var kept []string
		for _, p := range rec.Permissions {
			if !remove[pluginabi.NormalizePermission(p)] {
				kept = append(kept, pluginabi.NormalizePermission(p))
			}
		}
		rec.Permissions = kept
	}
	sort.Strings(rec.Permissions)
	rec.RevokedBy = actor
	rec.RevokedAt = now
	rec.UpdatedAt = now
	rec.History = append(rec.History, PluginPermissionAudit{
		Action:      pluginPermissionActionRevoke,
		Permissions: revoked,
		Actor:       actor,
		Time:        now,
	})
	f.Plugins[name] = rec
	return savePluginPermissionsFile(cwd, f)
}

// CheckPluginPermission reports whether the named permission is currently
// granted for the plugin. Basic/known non-sensitive permissions always return
// true. Corrupt stores fail closed (false + error).
func CheckPluginPermission(cwd, name, perm string) (bool, error) {
	p := pluginabi.NormalizePermission(perm)
	if !pluginabi.IsSensitivePermission(p) {
		return pluginabi.IsKnownPermission(p), nil
	}
	pluginPermissionsFileMu.Lock()
	defer pluginPermissionsFileMu.Unlock()
	f, err := loadPluginPermissionsFile(cwd)
	if err != nil {
		return false, err
	}
	rec, ok := f.Plugins[strings.TrimSpace(name)]
	if !ok {
		return false, nil
	}
	for _, granted := range rec.Permissions {
		if pluginabi.NormalizePermission(granted) == p {
			return true, nil
		}
	}
	return false, nil
}

func sortedPermissionSet(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

type pluginPermissionOutcome struct {
	Granted      []string
	Declared     []string
	Missing      []string
	Status       string
	Record       PluginPermissionRecord
	StoreError   error
	StoreWarning string
}

// evaluatePluginPermissions computes the effective grants and missing sensitive
// permissions for a plugin based on its declaration and the persisted store.
func evaluatePluginPermissions(cwd, name string, declared []string) pluginPermissionOutcome {
	declared = pluginabi.NormalizePermissions(declared)
	out := pluginPermissionOutcome{
		Declared: declared,
		Status:   PluginPermissionStatusGranted,
	}
	store, err := ReadPluginPermissions(cwd)
	if err != nil {
		out.StoreError = err
		out.StoreWarning = "plugin permission store is corrupt; failing closed for sensitive permissions"
		for _, p := range declared {
			if pluginabi.IsSensitivePermission(p) {
				out.Missing = append(out.Missing, p)
			}
		}
		if len(out.Missing) > 0 {
			out.Status = PluginPermissionStatusDenied
			out.Record.RevokedBy = "system"
			out.Record.RevokedAt = time.Now().UTC().Format(time.RFC3339)
		}
		return out
	}
	rec := store.Plugins[name]
	out.Record = rec
	grantedSet := map[string]bool{}
	for _, p := range rec.Permissions {
		n := pluginabi.NormalizePermission(p)
		if pluginabi.IsKnownPermission(n) {
			grantedSet[n] = true
		}
	}
	// Effective grants include all explicit sensitive grants (declared or
	// legacy). Basic permissions remain implicit for backward compatibility.
	var granted []string
	for p := range grantedSet {
		if pluginabi.IsSensitivePermission(p) {
			granted = append(granted, p)
		}
	}
	sort.Strings(granted)
	out.Granted = granted
	for _, p := range declared {
		if pluginabi.IsSensitivePermission(p) && !grantedSet[p] {
			out.Missing = append(out.Missing, p)
		}
	}
	if len(out.Missing) > 0 {
		if rec.RevokedAt != "" {
			out.Status = PluginPermissionStatusDenied
		} else {
			out.Status = PluginPermissionStatusPending
		}
	}
	return out
}

// applyPermissionsToHandle pushes declared/granted permissions and the sandbox
// policy onto the plugin handle.
func (r *Runtime) applyPermissionsToHandle(info pluginhost.PluginInfo, handle *pluginhost.Handle) pluginPermissionOutcome {
	outcome := evaluatePluginPermissions(r.cwd, info.Name, info.Permissions)
	if handle != nil {
		handle.SetPermissions(info.Permissions, outcome.Granted)
		workDir := filepath.Join(r.cwd, "data", "plugins", sanitizePluginDirName(info.Name))
		handle.ConfigureSandbox(pluginhost.SandboxConfig{WorkDir: workDir})
	}
	return outcome
}

func sanitizePluginDirName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return "_unknown"
	}
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), ".")
	if out == "" || out == "." || out == ".." {
		return "_"
	}
	return out
}

// ---------------------------------------------------------------------------
// Observation state (for ListPluginPermissionStates / WebUI / CLI)
// ---------------------------------------------------------------------------

// ResetPluginPermissionObservations clears recorded scan observations for cwd.
func ResetPluginPermissionObservations(cwd string) {
	key := canonicalCWD(cwd)
	pluginObservationsMu.Lock()
	delete(pluginObservations, key)
	pluginObservationsMu.Unlock()
}

// observePluginPermissions records a plugin discovered during scanning or a
// load/register failure so it can be queried later.
func observePluginPermissions(cwd, name, path, kind string, declared []string, fixedStatus, reason string) {
	name = strings.TrimSpace(name)
	if name == "" {
		name = filepath.Base(path)
	}
	key := canonicalCWD(cwd)
	pluginObservationsMu.Lock()
	defer pluginObservationsMu.Unlock()
	if pluginObservations[key] == nil {
		pluginObservations[key] = map[string]permissionObservation{}
	}
	pluginObservations[key][name] = permissionObservation{
		Name:        name,
		Path:        path,
		Kind:        kind,
		Declared:    pluginabi.NormalizePermissions(declared),
		FixedStatus: fixedStatus,
		Reason:      reason,
		LastSeen:    time.Now().UTC(),
	}
}

// ListPluginPermissionStates returns the permission/load states of all known
// external plugins and adapters for the deployment directory cwd. It merges
// recorded scan observations with the persisted grant store, so it works both
// during a running process (after scan/load attempts) and for granting UI.
func ListPluginPermissionStates(cwd string) ([]PluginPermissionState, error) {
	store, storeErr := ReadPluginPermissions(cwd)
	key := canonicalCWD(cwd)

	pluginObservationsMu.Lock()
	obs := make(map[string]permissionObservation, len(pluginObservations[key]))
	for k, v := range pluginObservations[key] {
		obs[k] = v
	}
	pluginObservationsMu.Unlock()

	states := map[string]PluginPermissionState{}
	for name, o := range obs {
		st := PluginPermissionState{
			Name:     o.Name,
			Path:     o.Path,
			Kind:     o.Kind,
			Declared: append([]string(nil), o.Declared...),
			LastSeen: o.LastSeen.UTC().Format(time.RFC3339),
		}
		if o.FixedStatus != "" {
			st.Status = o.FixedStatus
			st.Reason = o.Reason
			st.Granted = effectiveGrantedForDeclared(store, o.Name, o.Declared)
			st.Missing = missingForDeclared(store, o.Name, o.Declared)
		} else {
			outcome := evaluatePluginPermissions(cwd, o.Name, o.Declared)
			st.Status = outcome.Status
			st.Granted = outcome.Granted
			st.Missing = outcome.Missing
			st.ApprovedBy = outcome.Record.ApprovedBy
			st.ApprovedAt = outcome.Record.ApprovedAt
			st.RevokedBy = outcome.Record.RevokedBy
			st.RevokedAt = outcome.Record.RevokedAt
			st.UpdatedAt = outcome.Record.UpdatedAt
			if outcome.StoreWarning != "" {
				st.Reason = outcome.StoreWarning
			} else if len(outcome.Missing) > 0 {
				st.Reason = "awaiting approval for: " + strings.Join(outcome.Missing, ", ")
			}
		}
		states[name] = st
	}
	// Include grant records that were not observed in this process (e.g. the
	// plugin is currently pending/not scanned yet, or grants were pre-seeded).
	if store != nil {
		for name, rec := range store.Plugins {
			if _, exists := states[name]; exists {
				continue
			}
			var granted []string
			for _, p := range rec.Permissions {
				if pluginabi.IsSensitivePermission(p) {
					granted = append(granted, pluginabi.NormalizePermission(p))
				}
			}
			sort.Strings(granted)
			st := PluginPermissionState{
				Name:       name,
				Granted:    granted,
				ApprovedBy: rec.ApprovedBy,
				ApprovedAt: rec.ApprovedAt,
				RevokedBy:  rec.RevokedBy,
				RevokedAt:  rec.RevokedAt,
				UpdatedAt:  rec.UpdatedAt,
			}
			switch {
			case len(granted) > 0:
				st.Status = PluginPermissionStatusGranted
			case rec.RevokedAt != "":
				st.Status = PluginPermissionStatusDenied
				st.Reason = "permissions revoked"
			default:
				st.Status = PluginPermissionStatusPending
			}
			states[name] = st
		}
	}

	out := make([]PluginPermissionState, 0, len(states))
	for _, st := range states {
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, storeErr
}

func effectiveGrantedForDeclared(store *PluginPermissionsFile, name string, declared []string) []string {
	if store == nil {
		return nil
	}
	rec, ok := store.Plugins[name]
	if !ok {
		return nil
	}
	set := map[string]bool{}
	for _, p := range rec.Permissions {
		if pluginabi.IsSensitivePermission(p) {
			set[pluginabi.NormalizePermission(p)] = true
		}
	}
	var out []string
	for p := range set {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func missingForDeclared(store *PluginPermissionsFile, name string, declared []string) []string {
	granted := map[string]bool{}
	if store != nil {
		if rec, ok := store.Plugins[name]; ok {
			for _, p := range rec.Permissions {
				granted[pluginabi.NormalizePermission(p)] = true
			}
		}
	}
	var out []string
	for _, p := range pluginabi.NormalizePermissions(declared) {
		if pluginabi.IsSensitivePermission(p) && !granted[p] {
			out = append(out, p)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Runtime convenience methods (used by future WebUI/CLI hooks without
// requiring changes to runtime.go)
// ---------------------------------------------------------------------------

func (r *Runtime) PluginPermissionStates() ([]PluginPermissionState, error) {
	if r == nil {
		return nil, fmt.Errorf("nil runtime")
	}
	return ListPluginPermissionStates(r.cwd)
}

func (r *Runtime) GrantPluginPermissions(name string, perms []string, actor string) error {
	if r == nil {
		return fmt.Errorf("nil runtime")
	}
	if err := GrantPluginPermissions(r.cwd, name, perms, actor); err != nil {
		return err
	}
	if r.logger != nil {
		r.logger.Info("external plugin permissions granted",
			"plugin", name, "permissions", pluginabi.NormalizePermissions(perms), "actor", actor)
	}
	return nil
}

func (r *Runtime) RevokePluginPermissions(name string, perms []string, actor string) error {
	if r == nil {
		return fmt.Errorf("nil runtime")
	}
	if err := RevokePluginPermissions(r.cwd, name, perms, actor); err != nil {
		return err
	}
	if r.logger != nil {
		r.logger.Info("external plugin permissions revoked",
			"plugin", name, "permissions", pluginabi.NormalizePermissions(perms), "actor", actor)
	}
	return nil
}

func (r *Runtime) CheckPluginPermission(name, perm string) (bool, error) {
	if r == nil {
		return false, fmt.Errorf("nil runtime")
	}
	return CheckPluginPermission(r.cwd, name, perm)
}

// ReloadExternalPlugins rescans the external directory and loads any
// previously pending/blocked plugin or adapter whose permissions have now been
// approved. Already-loaded plugins are left untouched (except duplicate paths
// are skipped because each library is loaded once per scan; the native host
// here is per-scan, so this method is intended for startup-less rescan after
// approval). It returns nil even when individual plugins fail (errors logged).
func (r *Runtime) ReloadExternalPlugins() error {
	if r == nil {
		return fmt.Errorf("nil runtime")
	}
	plugins := r.scanExternalPlugins()
	loaded := 0
	for _, p := range plugins {
		r.pluginMu.Lock()
		_, exists := r.plugins[p.Name]
		r.pluginMu.Unlock()
		if exists {
			continue
		}
		if err := r.loadPlugin(p, false, p.Manifest); err != nil {
			if r.logger != nil {
				r.logger.Warn("external plugin reload failed", "plugin", p.Name, "err", err)
			}
			continue
		}
		loaded++
	}
	if r.logger != nil {
		r.logger.Info("external plugin rescan complete", "loaded", loaded)
	}
	return nil
}
