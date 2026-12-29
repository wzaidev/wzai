package webui

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/wzai/wzai/internal/accounts"
)

// ---------------------------------------------------------------------------
// External plugin market: persisted state, index sources, install/uninstall
// ---------------------------------------------------------------------------
//
// State lives in <deployment-root>/data/plugin_market.json and is written
// atomically. Installed native libraries are placed under <external_dir>/ with
// a market-managed name (<id><ext>). Only files recorded in the market store
// and validated to be inside the external directory can be uninstalled.
//
// The catalog index schema (schema 1) is:
//
//	{
//	  "schema": 1,
//	  "name": "wzai-official-extras",
//	  "updated_at": "...",
//	  "plugins": [{
//	    "id": "telegram", "name": "...", "version": "1.0.0",
//	    "kind": "adapter", "permissions": [...], "tags": [...],
//	    "platforms": {
//	      "windows-amd64": {"url": "https://...", "sha256": "<64hex>", "size": 123}
//	    }
//	  }]
//	}
//
// Only http/https URLs are accepted; file://, data:// and other schemes are
// rejected before any network or filesystem work.

const (
	PluginMarketRelPath     = "data/plugin_market.json"
	pluginMarketFileVersion = 1

	officialMarketSourceID   = "official"
	officialMarketSourceName = "wzai-official-extras"
	officialMarketSourceURL  = "https://raw.githubusercontent.com/wzaidev/wzai-official-extras/main/index.json"

	defaultMarketFetchTimeout    = 15 * time.Second
	defaultMarketDownloadTimeout = 5 * time.Minute
	defaultMarketCacheTTL        = 5 * time.Minute
	defaultMarketMaxIndexBytes   = 2 << 20   // 2 MiB
	defaultMarketMaxAssetBytes   = 100 << 20 // 100 MiB
	maxMarketURLRedirects        = 5

	AuditMarketSourceAdd   = "plugin.market.source.add"
	AuditMarketSourceDel   = "plugin.market.source.remove"
	AuditMarketInstall     = "plugin.market.install"
	AuditMarketUpdate      = "plugin.market.update"
	AuditMarketUninstall   = "plugin.market.uninstall"
	pluginMarketTargetType = "plugin_market"
)

var (
	pluginMarketFileMu sync.Mutex
	pluginMarketTempMu sync.Mutex
	pluginMarketTempN  uint64

	marketIDRe      = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	marketVersionRe = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._+-]*$`)
	marketSHA256Re  = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
)

// PluginMarketSource is one configured catalog index source.
type PluginMarketSource struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	URL     string `json:"url"`
	Enabled bool   `json:"enabled"`
	Default bool   `json:"default"`
	AddedAt string `json:"added_at"`
}

// PluginMarketAsset is one platform binary entry in a catalog index.
type PluginMarketAsset struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size,omitempty"`
}

// PluginMarketPlugin is one catalog entry (without source/install annotations).
type PluginMarketPlugin struct {
	ID          string                       `json:"id"`
	Name        string                       `json:"name"`
	Description string                       `json:"description"`
	Version     string                       `json:"version"`
	Kind        string                       `json:"kind"`
	License     string                       `json:"license,omitempty"`
	Permissions []string                     `json:"permissions"`
	Tags        []string                     `json:"tags"`
	Homepage    string                       `json:"homepage,omitempty"`
	Platforms   map[string]PluginMarketAsset `json:"platforms"`
}

// PluginMarketIndex is a parsed and validated catalog index.
type PluginMarketIndex struct {
	Schema    int                  `json:"schema"`
	Name      string               `json:"name"`
	UpdatedAt string               `json:"updated_at,omitempty"`
	Plugins   []PluginMarketPlugin `json:"plugins"`
}

// PluginMarketInstalled is the persisted metadata for a market-installed plugin.
type PluginMarketInstalled struct {
	ID          string `json:"id"`
	Name        string `json:"name,omitempty"`
	Kind        string `json:"kind,omitempty"`
	Version     string `json:"version"`
	SourceID    string `json:"source_id"`
	Asset       string `json:"asset"`
	SHA256      string `json:"sha256"`
	InstalledAt string `json:"installed_at"`
	Path        string `json:"path"`
	Enabled     bool   `json:"enabled"`
}

type pluginMarketFile struct {
	Version   int                              `json:"version"`
	Sources   []PluginMarketSource             `json:"sources"`
	Installed map[string]PluginMarketInstalled `json:"installed"`
}

type marketCacheEntry struct {
	Index     *PluginMarketIndex
	FetchedAt time.Time
}

func defaultPluginMarketFile() *pluginMarketFile {
	return &pluginMarketFile{
		Version: pluginMarketFileVersion,
		Sources: []PluginMarketSource{{
			ID:      officialMarketSourceID,
			Name:    officialMarketSourceName,
			URL:     officialMarketSourceURL,
			Enabled: true,
			Default: true,
			AddedAt: time.Now().UTC().Format(time.RFC3339),
		}},
		Installed: map[string]PluginMarketInstalled{},
	}
}

func pluginMarketPath(root string) string {
	return filepath.Join(root, filepath.FromSlash(PluginMarketRelPath))
}

func (s *Service) marketRootDir() string {
	if s != nil && s.Bridge != nil && s.Bridge.CWD != nil {
		if cwd := strings.TrimSpace(s.Bridge.CWD()); cwd != "" {
			return cwd
		}
	}
	if s != nil && strings.TrimSpace(s.marketRoot) != "" {
		return s.marketRoot
	}
	if s != nil && strings.TrimSpace(s.dataDir) != "" {
		clean := filepath.Clean(s.dataDir)
		if strings.EqualFold(filepath.Base(clean), "webui") {
			parent := filepath.Dir(clean)
			if strings.EqualFold(filepath.Base(parent), "data") {
				return filepath.Dir(parent)
			}
			return parent
		}
		return filepath.Dir(clean)
	}
	return "."
}

func (s *Service) marketExternalDir() string {
	root := s.marketRootDir()
	if s != nil && s.Bridge != nil && s.Bridge.ExternalDir != nil {
		if dir := strings.TrimSpace(s.Bridge.ExternalDir()); dir != "" {
			if filepath.IsAbs(dir) {
				return filepath.Clean(dir)
			}
			return filepath.Join(root, dir)
		}
	}
	return filepath.Join(root, "plugins_ext")
}

func (s *Service) marketCacheTTLVal() time.Duration {
	if s != nil && s.marketCacheTTL > 0 {
		return s.marketCacheTTL
	}
	return defaultMarketCacheTTL
}

func (s *Service) marketFetchTimeoutVal() time.Duration {
	if s != nil && s.marketFetchTimeout > 0 {
		return s.marketFetchTimeout
	}
	return defaultMarketFetchTimeout
}

func (s *Service) marketMaxIndexBytesVal() int64 {
	if s != nil && s.marketMaxIndexBytes > 0 {
		return s.marketMaxIndexBytes
	}
	return defaultMarketMaxIndexBytes
}

func (s *Service) marketMaxAssetBytesVal() int64 {
	if s != nil && s.marketMaxAssetBytes > 0 {
		return s.marketMaxAssetBytes
	}
	return defaultMarketMaxAssetBytes
}

func (s *Service) marketDownloadTimeoutVal() time.Duration {
	return defaultMarketDownloadTimeout
}

func (s *Service) marketIndexClient() *http.Client {
	timeout := s.marketFetchTimeoutVal()
	if s != nil && s.marketHTTPClient != nil {
		return s.marketHTTPClient
	}
	return &http.Client{
		Timeout:       timeout,
		CheckRedirect: marketCheckRedirect,
	}
}

func (s *Service) marketDownloadClient() *http.Client {
	if s != nil && s.marketHTTPClient != nil {
		return s.marketHTTPClient
	}
	return &http.Client{
		Timeout:       s.marketDownloadTimeoutVal(),
		CheckRedirect: marketCheckRedirect,
	}
}

func marketCheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxMarketURLRedirects {
		return errors.New("too many redirects")
	}
	if _, err := validateMarketURL(req.URL.String()); err != nil {
		return fmt.Errorf("redirect blocked: %w", err)
	}
	return nil
}

// validateMarketURL enforces the http/https only policy used for both index
// sources and downloaded assets. Localhost/private hosts are allowed so local
// mirrors and httptest servers work; file://, data:// and credential-bearing
// URLs are rejected.
func validateMarketURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("url is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid url: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("unsupported url scheme %q: only http/https are allowed", u.Scheme)
	}
	if u.Host == "" || u.Hostname() == "" {
		return nil, errors.New("url host is required")
	}
	if u.User != nil {
		return nil, errors.New("url must not contain credentials")
	}
	return u, nil
}

func validateMarketPluginID(id string) error {
	if id == "" {
		return errors.New("plugin id is required")
	}
	if len(id) > 64 || !marketIDRe.MatchString(id) {
		return fmt.Errorf("invalid plugin id %q: must match [a-z0-9][a-z0-9_-]*", id)
	}
	return nil
}

func validateMarketVersion(v string) error {
	v = strings.TrimSpace(v)
	if v == "" {
		return errors.New("version is required")
	}
	if len(v) > 64 || !marketVersionRe.MatchString(v) {
		return fmt.Errorf("invalid version %q", v)
	}
	return nil
}

func validateMarketIndex(idx *PluginMarketIndex) error {
	if idx == nil {
		return errors.New("empty index")
	}
	if idx.Schema != 1 {
		return fmt.Errorf("unsupported index schema %d (expected 1)", idx.Schema)
	}
	seen := map[string]bool{}
	for i := range idx.Plugins {
		p := &idx.Plugins[i]
		p.ID = strings.TrimSpace(p.ID)
		if err := validateMarketPluginID(p.ID); err != nil {
			return err
		}
		if seen[p.ID] {
			return fmt.Errorf("duplicate plugin id %q", p.ID)
		}
		seen[p.ID] = true
		p.Name = strings.TrimSpace(p.Name)
		if p.Name == "" {
			p.Name = p.ID
		}
		p.Description = strings.TrimSpace(p.Description)
		p.Version = strings.TrimSpace(p.Version)
		if err := validateMarketVersion(p.Version); err != nil {
			return fmt.Errorf("plugin %s: %w", p.ID, err)
		}
		p.Kind = strings.ToLower(strings.TrimSpace(p.Kind))
		if p.Kind == "" {
			p.Kind = "plugin"
		}
		if p.Kind != "plugin" && p.Kind != "adapter" && p.Kind != "bundle" {
			return fmt.Errorf("plugin %s: invalid kind %q", p.ID, p.Kind)
		}
		if p.Permissions == nil {
			p.Permissions = []string{}
		}
		for j := range p.Permissions {
			p.Permissions[j] = strings.TrimSpace(p.Permissions[j])
		}
		if p.Tags == nil {
			p.Tags = []string{}
		}
		for j := range p.Tags {
			p.Tags[j] = strings.TrimSpace(p.Tags[j])
		}
		if p.Homepage != "" {
			// Homepage is informational; still reject non-http(s) if present.
			if _, err := validateMarketURL(p.Homepage); err != nil {
				return fmt.Errorf("plugin %s: invalid homepage: %w", p.ID, err)
			}
		}
		if len(p.Platforms) == 0 {
			return fmt.Errorf("plugin %s: no platforms declared", p.ID)
		}
		for platform, asset := range p.Platforms {
			if !isSupportedMarketPlatform(platform) {
				return fmt.Errorf("plugin %s: unsupported platform %q", p.ID, platform)
			}
			if _, err := validateMarketURL(asset.URL); err != nil {
				return fmt.Errorf("plugin %s platform %s: %w", p.ID, platform, err)
			}
			if !marketSHA256Re.MatchString(asset.SHA256) {
				return fmt.Errorf("plugin %s platform %s: sha256 must be 64 hex characters", p.ID, platform)
			}
			if asset.Size < 0 {
				return fmt.Errorf("plugin %s platform %s: invalid size", p.ID, platform)
			}
			asset.SHA256 = strings.ToLower(asset.SHA256)
			p.Platforms[platform] = asset
		}
	}
	return nil
}

var supportedMarketPlatforms = map[string]bool{
	"windows-amd64":    true,
	"linux-amd64":      true,
	"linux-arm64":      true,
	"linux-musl-amd64": true,
	"linux-musl-arm64": true,
	"darwin-amd64":     true,
	"darwin-arm64":     true,
}

// marketMuslDetector is overridable in tests; by default it detects musl libc
// Linux systems (Alpine, musl-based distributions) so the market selects the
// musl-built .so instead of the glibc one.
var marketMuslDetector = detectMuslLibc

func isSupportedMarketPlatform(platform string) bool {
	return supportedMarketPlatforms[platform]
}

func detectMuslLibc() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	if _, err := os.Stat("/etc/alpine-release"); err == nil {
		return true
	}
	matches, _ := filepath.Glob("/lib/ld-musl-*.so.1")
	if len(matches) == 0 {
		matches, _ = filepath.Glob("/usr/lib/ld-musl-*.so.1")
	}
	return len(matches) > 0
}

func currentMarketPlatform() string {
	platform := runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "linux" && marketMuslDetector != nil && marketMuslDetector() {
		platform = "linux-musl-" + runtime.GOARCH
	}
	return platform
}

func platformPluginExt(platform string) string {
	switch {
	case strings.HasPrefix(platform, "windows-"):
		return ".dll"
	case strings.HasPrefix(platform, "darwin-"):
		return ".dylib"
	case strings.HasPrefix(platform, "linux-"):
		return ".so"
	default:
		return ""
	}
}

func normalizeStoredSource(src PluginMarketSource) (PluginMarketSource, error) {
	src.ID = strings.TrimSpace(src.ID)
	src.Name = strings.TrimSpace(src.Name)
	src.URL = strings.TrimSpace(src.URL)
	if src.ID == "" || len(src.ID) > 64 || !marketIDRe.MatchString(src.ID) {
		return src, fmt.Errorf("invalid source id %q", src.ID)
	}
	if src.Name == "" {
		src.Name = src.ID
	}
	if _, err := validateMarketURL(src.URL); err != nil {
		return src, fmt.Errorf("source %s: %w", src.ID, err)
	}
	return src, nil
}

// loadPluginMarketFile reads and validates the market store. Missing file =>
// default store (with the official source). Corrupt/invalid content => error
// (fail closed; callers must not overwrite the file).
func loadPluginMarketFile(root string) (*pluginMarketFile, bool, error) {
	path := pluginMarketPath(root)
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return defaultPluginMarketFile(), true, nil
		}
		return nil, false, fmt.Errorf("read %s: %w", path, err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil, false, fmt.Errorf("plugin market store %s is empty/corrupt", path)
	}
	var f pluginMarketFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, false, fmt.Errorf("plugin market store %s is corrupt: %w", path, err)
	}
	if f.Version != 0 && f.Version != pluginMarketFileVersion {
		return nil, false, fmt.Errorf("plugin market store %s has unsupported version %d", path, f.Version)
	}
	if f.Version == 0 {
		f.Version = pluginMarketFileVersion
	}
	if len(f.Sources) == 0 {
		return nil, false, fmt.Errorf("plugin market store %s has no index sources", path)
	}
	seenIDs := map[string]bool{}
	seenURLs := map[string]bool{}
	for i := range f.Sources {
		src, err := normalizeStoredSource(f.Sources[i])
		if err != nil {
			return nil, false, fmt.Errorf("plugin market store %s: %w", path, err)
		}
		if seenIDs[src.ID] {
			return nil, false, fmt.Errorf("plugin market store %s: duplicate source id %q", path, src.ID)
		}
		if seenURLs[src.URL] {
			return nil, false, fmt.Errorf("plugin market store %s: duplicate source url %q", path, src.URL)
		}
		seenIDs[src.ID] = true
		seenURLs[src.URL] = true
		f.Sources[i] = src
	}
	if f.Installed == nil {
		f.Installed = map[string]PluginMarketInstalled{}
	}
	for key, rec := range f.Installed {
		if rec.ID == "" {
			rec.ID = key
		}
		if err := validateMarketPluginID(rec.ID); err != nil {
			return nil, false, fmt.Errorf("plugin market store %s: installed %q: %w", path, key, err)
		}
		if key != rec.ID {
			return nil, false, fmt.Errorf("plugin market store %s: installed key %q does not match id %q", path, key, rec.ID)
		}
		if rec.Version != "" && validateMarketVersion(rec.Version) != nil {
			return nil, false, fmt.Errorf("plugin market store %s: installed %s has invalid version", path, rec.ID)
		}
		if rec.SHA256 != "" && !marketSHA256Re.MatchString(rec.SHA256) {
			return nil, false, fmt.Errorf("plugin market store %s: installed %s has invalid sha256", path, rec.ID)
		}
		rec.SHA256 = strings.ToLower(rec.SHA256)
		f.Installed[key] = rec
	}
	return &f, false, nil
}

// savePluginMarketFile atomically writes the market store.
func savePluginMarketFile(root string, f *pluginMarketFile) error {
	if f.Version == 0 {
		f.Version = pluginMarketFileVersion
	}
	if f.Sources == nil {
		f.Sources = []PluginMarketSource{}
	}
	if f.Installed == nil {
		f.Installed = map[string]PluginMarketInstalled{}
	}
	path := pluginMarketPath(root)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create plugin market dir: %w", err)
	}
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return fmt.Errorf("encode plugin market store: %w", err)
	}
	raw = append(raw, '\n')

	pluginMarketTempMu.Lock()
	pluginMarketTempN++
	seq := pluginMarketTempN
	pluginMarketTempMu.Unlock()
	tmp := fmt.Sprintf("%s.tmp-%d-%d", path, os.Getpid(), seq)
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return fmt.Errorf("write temp plugin market store: %w", err)
	}
	if file, err := os.OpenFile(tmp, os.O_RDWR, 0o644); err == nil {
		_ = file.Sync()
		_ = file.Close()
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("replace plugin market store: %w", err)
	}
	return nil
}

func readPluginMarketStore(root string) (*pluginMarketFile, error) {
	pluginMarketFileMu.Lock()
	defer pluginMarketFileMu.Unlock()
	f, missing, err := loadPluginMarketFile(root)
	if err != nil {
		return nil, err
	}
	if missing {
		if err := savePluginMarketFile(root, f); err != nil {
			return nil, err
		}
	}
	return f, nil
}

func updatePluginMarketStore(root string, mutate func(f *pluginMarketFile) error) error {
	pluginMarketFileMu.Lock()
	defer pluginMarketFileMu.Unlock()
	f, missing, err := loadPluginMarketFile(root)
	if err != nil {
		return err
	}
	if err := mutate(f); err != nil {
		return err
	}
	if missing {
		// mutate may have preserved the default source; still validate before
		// writing so we never persist a malformed file.
		if f.Version == 0 {
			f.Version = pluginMarketFileVersion
		}
	}
	return savePluginMarketFile(root, f)
}

func snapshotPluginMarketStore(root string) (*pluginMarketFile, error) {
	f, err := readPluginMarketStore(root)
	if err != nil {
		return nil, err
	}
	cp := &pluginMarketFile{
		Version:   f.Version,
		Sources:   append([]PluginMarketSource(nil), f.Sources...),
		Installed: make(map[string]PluginMarketInstalled, len(f.Installed)),
	}
	for k, v := range f.Installed {
		cp.Installed[k] = v
	}
	return cp, nil
}

// fetchMarketIndex fetches, size-limits, parses and validates a catalog index.
func (s *Service) fetchMarketIndex(ctx context.Context, rawURL string) (*PluginMarketIndex, int64, error) {
	if _, err := validateMarketURL(rawURL); err != nil {
		return nil, 0, err
	}
	maxBytes := s.marketMaxIndexBytesVal()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("create index request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "wzai-plugin-market/1")
	resp, err := s.marketIndexClient().Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("fetch index failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, 0, fmt.Errorf("fetch index failed: HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > maxBytes {
		return nil, 0, fmt.Errorf("index exceeds size limit (%d bytes)", maxBytes)
	}
	raw, err := readLimited(resp.Body, maxBytes)
	if err != nil {
		return nil, 0, fmt.Errorf("read index: %w", err)
	}
	var idx PluginMarketIndex
	if err := json.Unmarshal(raw, &idx); err != nil {
		return nil, 0, fmt.Errorf("invalid index JSON: %w", err)
	}
	if err := validateMarketIndex(&idx); err != nil {
		return nil, 0, fmt.Errorf("invalid index: %w", err)
	}
	idx.Name = strings.TrimSpace(idx.Name)
	return &idx, int64(len(raw)), nil
}

func readLimited(r io.Reader, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		return nil, errors.New("invalid size limit")
	}
	limit := maxBytes + 1
	buf, err := io.ReadAll(io.LimitReader(r, limit))
	if err != nil {
		return nil, err
	}
	if int64(len(buf)) > maxBytes {
		return nil, fmt.Errorf("response exceeds size limit (%d bytes)", maxBytes)
	}
	return buf, nil
}

func (s *Service) getCachedMarketIndex(root, sourceURL string) (*PluginMarketIndex, bool) {
	ttl := s.marketCacheTTLVal()
	if ttl <= 0 {
		return nil, false
	}
	key := root + "\x00" + sourceURL
	s.marketCacheMu.Lock()
	defer s.marketCacheMu.Unlock()
	entry, ok := s.marketCache[key]
	if !ok || entry.Index == nil {
		return nil, false
	}
	if time.Since(entry.FetchedAt) > ttl {
		delete(s.marketCache, key)
		return nil, false
	}
	return entry.Index, true
}

func (s *Service) setCachedMarketIndex(root, sourceURL string, idx *PluginMarketIndex) {
	key := root + "\x00" + sourceURL
	s.marketCacheMu.Lock()
	if s.marketCache == nil {
		s.marketCache = map[string]marketCacheEntry{}
	}
	s.marketCache[key] = marketCacheEntry{Index: idx, FetchedAt: time.Now()}
	s.marketCacheMu.Unlock()
}

func (s *Service) clearCachedMarketSource(root, sourceURL string) {
	key := root + "\x00" + sourceURL
	s.marketCacheMu.Lock()
	delete(s.marketCache, key)
	s.marketCacheMu.Unlock()
}

// fetchSourceIndex returns a source's index, using the in-memory cache unless
// refresh is requested. The cache is per Service instance.
func (s *Service) fetchSourceIndex(ctx context.Context, root, sourceURL string, refresh bool) (*PluginMarketIndex, error) {
	if !refresh {
		if idx, ok := s.getCachedMarketIndex(root, sourceURL); ok {
			return idx, nil
		}
	}
	idx, _, err := s.fetchMarketIndex(ctx, sourceURL)
	if err != nil {
		// Drop a stale cache entry so a failing refresh does not keep serving
		// the old catalog as if it were current.
		s.clearCachedMarketSource(root, sourceURL)
		return nil, err
	}
	s.setCachedMarketIndex(root, sourceURL, idx)
	return idx, nil
}

func newMarketSourceID(name string, existing map[string]bool) string {
	base := strings.ToLower(strings.TrimSpace(name))
	var b strings.Builder
	for _, r := range base {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else if r == ' ' || r == '-' || r == '_' || r == '.' {
			b.WriteByte('-')
		}
		if b.Len() >= 24 {
			break
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		slug = "source"
	}
	candidate := slug
	for i := 0; existing[candidate]; i++ {
		suffix := randID(3)
		if i > 0 {
			suffix = fmt.Sprintf("%s%d", randID(2), i)
		}
		candidate = slug + "-" + suffix
	}
	return candidate
}

func (s *Service) auditMarketAction(r *http.Request, actorName, action, targetID string, detail map[string]any) {
	if s.accounts == nil {
		return
	}
	if detail == nil {
		detail = map[string]any{}
	}
	if actorName != "" {
		if _, ok := detail["actor"]; !ok {
			detail["actor"] = actorName
		}
	}
	if acc, ok := s.currentAccount(r); ok {
		s.auditRequest(r, acc, 0, action, pluginMarketTargetType, targetID, detail)
		return
	}
	s.accounts.Audit(accounts.AuditEntry{
		ActorName:  actorName,
		Action:     action,
		TargetType: pluginMarketTargetType,
		TargetID:   targetID,
		Detail:     detail,
		IP:         clientIP(r),
	})
}

// requireMarketManager enforces that the caller is root or has the admin
// permission. Route wiring already guarantees PermPlugins + authentication.
func (s *Service) requireMarketManager(w http.ResponseWriter, r *http.Request) (*User, bool) {
	u, ok := s.userFromRequest(r)
	if !ok {
		writeErrorReq(w, r, CodeUnauthorized, "unauthorized")
		return nil, false
	}
	if !s.isRootOrAdmin(u) {
		writeErrorReq(w, r, CodeForbidden, "forbidden: root or admin required to manage plugin market")
		return nil, false
	}
	return u, true
}

// ---------------------------------------------------------------------------
// Market API handlers
// ---------------------------------------------------------------------------

func (s *Service) apiMarketSourcesList(w http.ResponseWriter, r *http.Request) {
	root := s.marketRootDir()
	f, err := readPluginMarketStore(root)
	if err != nil {
		writeErrorReq(w, r, CodeInternal, err.Error())
		return
	}
	out := append([]PluginMarketSource(nil), f.Sources...)
	if out == nil {
		out = []PluginMarketSource{}
	}
	writeJSONReq(w, r, out)
}

func (s *Service) apiMarketSourcesAdd(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireMarketManager(w, r)
	if !ok {
		return
	}
	var body struct {
		URL  string `json:"url"`
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		badJSON(w, r, err)
		return
	}
	rawURL := strings.TrimSpace(body.URL)
	if _, err := validateMarketURL(rawURL); err != nil {
		writeErrorReq(w, r, CodeBadRequest, err.Error())
		return
	}
	root := s.marketRootDir()
	// Fetch/validate the index before accepting the source so a broken or
	// non-index URL never makes it into the store.
	ctx, cancel := context.WithTimeout(r.Context(), s.marketFetchTimeoutVal())
	defer cancel()
	idx, _, err := s.fetchMarketIndex(ctx, rawURL)
	if err != nil {
		writeErrorReq(w, r, CodeBadRequest, "failed to fetch index: "+err.Error())
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		name = strings.TrimSpace(idx.Name)
	}
	if name == "" {
		if pu, perr := url.Parse(rawURL); perr == nil {
			name = pu.Host
		}
	}
	if len(name) > 128 {
		name = name[:128]
	}

	var created PluginMarketSource
	err = updatePluginMarketStore(root, func(f *pluginMarketFile) error {
		existingIDs := map[string]bool{}
		for _, src := range f.Sources {
			existingIDs[src.ID] = true
			if src.URL == rawURL {
				return errMarketConflict{msg: "source already exists"}
			}
		}
		id := newMarketSourceID(name, existingIDs)
		created = PluginMarketSource{
			ID:      id,
			Name:    name,
			URL:     rawURL,
			Enabled: true,
			AddedAt: time.Now().UTC().Format(time.RFC3339),
		}
		f.Sources = append(f.Sources, created)
		return nil
	})
	if err != nil {
		var conflict errMarketConflict
		if errors.As(err, &conflict) {
			writeErrorReq(w, r, CodeConflict, conflict.Error())
			return
		}
		writeErrorReq(w, r, CodeInternal, err.Error())
		return
	}
	s.setCachedMarketIndex(root, rawURL, idx)
	s.auditMarketAction(r, u.Name, AuditMarketSourceAdd, created.ID, map[string]any{
		"url": created.URL, "name": created.Name,
	})
	writeJSONReq(w, r, created)
}

type errMarketConflict struct{ msg string }

func (e errMarketConflict) Error() string { return e.msg }

func (s *Service) apiMarketSourcesDelete(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireMarketManager(w, r)
	if !ok {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeErrorReq(w, r, CodeBadRequest, "source id is required")
		return
	}
	root := s.marketRootDir()
	var removed PluginMarketSource
	err := updatePluginMarketStore(root, func(f *pluginMarketFile) error {
		idx := -1
		enabledCount := 0
		for i, src := range f.Sources {
			if src.Enabled {
				enabledCount++
			}
			if src.ID == id {
				idx = i
			}
		}
		if idx < 0 {
			return errMarketNotFound{msg: "market source not found: " + id}
		}
		removed = f.Sources[idx]
		if removed.Enabled && enabledCount <= 1 {
			return errMarketConflict{msg: "cannot remove the last enabled market source"}
		}
		f.Sources = append(f.Sources[:idx], f.Sources[idx+1:]...)
		if len(f.Sources) == 0 {
			return errMarketConflict{msg: "cannot remove the last market source"}
		}
		return nil
	})
	if err != nil {
		var conflict errMarketConflict
		var notFound errMarketNotFound
		switch {
		case errors.As(err, &conflict):
			writeErrorReq(w, r, CodeConflict, conflict.Error())
		case errors.As(err, &notFound):
			writeErrorReq(w, r, CodeNotFound, notFound.Error())
		default:
			writeErrorReq(w, r, CodeInternal, err.Error())
		}
		return
	}
	s.clearCachedMarketSource(root, removed.URL)
	s.auditMarketAction(r, u.Name, AuditMarketSourceDel, removed.ID, map[string]any{
		"url": removed.URL, "name": removed.Name,
	})
	writeJSONReq(w, r, map[string]any{"ok": true, "id": removed.ID})
}

type errMarketNotFound struct{ msg string }

func (e errMarketNotFound) Error() string { return e.msg }

// PluginMarketCatalogEntry is a catalog plugin annotated with source and
// install state for the current platform.
type PluginMarketCatalogEntry struct {
	PluginMarketPlugin
	SourceID         string             `json:"source_id"`
	SourceName       string             `json:"source_name"`
	Installed        bool               `json:"installed"`
	InstalledVersion string             `json:"installed_version"`
	UpdateAvailable  bool               `json:"update_available"`
	Platform         string             `json:"platform"`
	AssetAvailable   bool               `json:"asset_available"`
	Asset            *PluginMarketAsset `json:"asset,omitempty"`
}

// PluginMarketSourceError reports a per-source fetch/validation failure.
type PluginMarketSourceError struct {
	SourceID   string `json:"source_id"`
	SourceName string `json:"source_name"`
	URL        string `json:"url"`
	Error      string `json:"error"`
}

// PluginMarketCatalog is the merged catalog response.
type PluginMarketCatalog struct {
	Plugins      []PluginMarketCatalogEntry `json:"plugins"`
	SourceErrors []PluginMarketSourceError  `json:"source_errors"`
	Platform     string                     `json:"platform"`
}

func (s *Service) apiMarketCatalog(w http.ResponseWriter, r *http.Request) {
	root := s.marketRootDir()
	store, err := snapshotPluginMarketStore(root)
	if err != nil {
		writeErrorReq(w, r, CodeInternal, err.Error())
		return
	}
	refresh := false
	switch strings.ToLower(strings.TrimSpace(r.URL.Query().Get("refresh"))) {
	case "1", "true", "yes":
		refresh = true
	}
	platform := currentMarketPlatform()
	platformExt := platformPluginExt(platform)

	type result struct {
		idx *PluginMarketIndex
		err error
	}
	results := make([]result, len(store.Sources))
	var wg sync.WaitGroup
	for i, src := range store.Sources {
		if !src.Enabled {
			continue
		}
		wg.Add(1)
		go func(i int, src PluginMarketSource) {
			defer wg.Done()
			if _, verr := validateMarketURL(src.URL); verr != nil {
				results[i] = result{err: verr}
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), s.marketFetchTimeoutVal())
			defer cancel()
			idx, ferr := s.fetchSourceIndex(ctx, root, src.URL, refresh)
			results[i] = result{idx: idx, err: ferr}
		}(i, src)
	}
	wg.Wait()

	catalog := PluginMarketCatalog{
		Plugins:      []PluginMarketCatalogEntry{},
		SourceErrors: []PluginMarketSourceError{},
		Platform:     platform,
	}
	for i, src := range store.Sources {
		if !src.Enabled {
			continue
		}
		res := results[i]
		if res.err != nil {
			catalog.SourceErrors = append(catalog.SourceErrors, PluginMarketSourceError{
				SourceID: src.ID, SourceName: src.Name, URL: src.URL, Error: res.err.Error(),
			})
			continue
		}
		if res.idx == nil {
			continue
		}
		for _, p := range res.idx.Plugins {
			entry := PluginMarketCatalogEntry{
				PluginMarketPlugin: p,
				SourceID:           src.ID,
				SourceName:         src.Name,
				Platform:           platform,
			}
			if asset, ok := p.Platforms[platform]; ok {
				entry.AssetAvailable = asset.URL != "" && platformExt != "" &&
					assetURLMatchesPlatformExt(asset.URL, platformExt)
				if entry.AssetAvailable {
					a := asset
					entry.Asset = &a
				}
			}
			if rec, ok := store.Installed[p.ID]; ok {
				entry.Installed = true
				entry.InstalledVersion = rec.Version
				if rec.SourceID == src.ID || rec.SourceID == "" {
					entry.UpdateAvailable = compareMarketVersions(p.Version, rec.Version) > 0
				}
			}
			catalog.Plugins = append(catalog.Plugins, entry)
		}
	}
	writeJSONReq(w, r, catalog)
}

func assetURLMatchesPlatformExt(rawURL, ext string) bool {
	if ext == "" {
		return false
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	return strings.EqualFold(filepath.Ext(u.Path), ext)
}

// compareMarketVersions compares dot-separated version strings. Numeric
// segments compare numerically; non-numeric segments compare lexically.
// Returns -1, 0 or 1.
func compareMarketVersions(a, b string) int {
	as := strings.Split(strings.TrimSpace(a), ".")
	bs := strings.Split(strings.TrimSpace(b), ".")
	n := len(as)
	if len(bs) > n {
		n = len(bs)
	}
	for i := 0; i < n; i++ {
		var av, bv string
		if i < len(as) {
			av = as[i]
		}
		if i < len(bs) {
			bv = bs[i]
		}
		if av == bv {
			continue
		}
		ai, aErr := parseIntSafe(av)
		bi, bErr := parseIntSafe(bv)
		if aErr == nil && bErr == nil {
			if ai < bi {
				return -1
			}
			if ai > bi {
				return 1
			}
			continue
		}
		if av < bv {
			return -1
		}
		return 1
	}
	return 0
}

func parseIntSafe(s string) (int, error) {
	if s == "" {
		return 0, errors.New("empty")
	}
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, errors.New("not numeric")
		}
		if n > 1<<28 {
			return 0, errors.New("too large")
		}
		n = n*10 + int(r-'0')
	}
	return n, nil
}

// PluginMarketInstalledView is the API view of one installed market plugin.
type PluginMarketInstalledView struct {
	PluginMarketInstalled
	FileExists           bool     `json:"file_exists"`
	PermissionStatus     string   `json:"permission_status,omitempty"`
	RequestedPermissions []string `json:"requested_permissions"`
	GrantedPermissions   []string `json:"granted_permissions"`
	MissingPermissions   []string `json:"missing_permissions"`
	Loaded               bool     `json:"loaded"`
	PermissionPending    bool     `json:"permission_pending"`
	ReloadRequired       bool     `json:"reload_required,omitempty"`
	Error                string   `json:"error,omitempty"`
	Reason               string   `json:"reason,omitempty"`
	Message              string   `json:"message,omitempty"`
}

func resolveInstalledMarketPath(root, extDir string, rec PluginMarketInstalled) (string, error) {
	if err := validateMarketPluginID(rec.ID); err != nil {
		return "", err
	}
	p := strings.TrimSpace(rec.Path)
	if p == "" {
		return "", errors.New("installed plugin has no path")
	}
	p = filepath.FromSlash(p)
	var abs string
	if filepath.IsAbs(p) {
		abs = filepath.Clean(p)
	} else {
		abs = filepath.Clean(filepath.Join(root, p))
	}
	rel, err := filepath.Rel(filepath.Clean(extDir), abs)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", errors.New("installed plugin path is outside the external plugin directory")
	}
	if strings.ContainsAny(rel, `/\`) {
		return "", errors.New("installed plugin path must be directly inside the external plugin directory")
	}
	ext := strings.ToLower(filepath.Ext(rel))
	if ext != ".dll" && ext != ".so" && ext != ".dylib" {
		return "", errors.New("installed plugin path has an unsupported extension")
	}
	base := strings.TrimSuffix(rel, filepath.Ext(rel))
	if base != rec.ID {
		return "", errors.New("installed plugin path does not match plugin id")
	}
	return abs, nil
}

func (s *Service) installedMarketView(root, extDir string, rec PluginMarketInstalled) PluginMarketInstalledView {
	view := PluginMarketInstalledView{
		PluginMarketInstalled: rec,
		RequestedPermissions:  []string{},
		GrantedPermissions:    []string{},
		MissingPermissions:    []string{},
	}
	if rec.Enabled == false && rec.InstalledAt == "" {
		view.Enabled = true
	}
	if abs, err := resolveInstalledMarketPath(root, extDir, rec); err == nil {
		if _, statErr := os.Stat(abs); statErr == nil {
			view.FileExists = true
		}
	}
	// Match the installed file/plugin id against the runtime's external plugin
	// permission observations when a bridge is available.
	var targetPath string
	if abs, err := resolveInstalledMarketPath(root, extDir, rec); err == nil {
		targetPath = abs
	}
	for _, ext := range s.externalPluginList() {
		match := ext.Name == rec.ID
		if !match && targetPath != "" && ext.Path != "" {
			cleanExt := filepath.Clean(ext.Path)
			if strings.EqualFold(cleanExt, targetPath) {
				match = true
			}
		}
		if !match {
			continue
		}
		view.PermissionStatus = ext.Status
		view.RequestedPermissions = append([]string{}, ext.RequestedPermissions...)
		view.GrantedPermissions = append([]string{}, ext.GrantedPermissions...)
		view.MissingPermissions = append([]string{}, ext.MissingPermissions...)
		view.Loaded = ext.Loaded
		view.ReloadRequired = ext.ReloadRequired
		view.Error = ext.Error
		view.Reason = ext.Reason
		view.Message = ext.Message
		if ext.Status == "pending" ||
			(ext.Status != "granted" && len(ext.MissingPermissions) > 0) {
			view.PermissionPending = true
		}
		break
	}
	if view.InstalledAt != "" && view.Version != "" && view.PermissionStatus == "" {
		// Runtime has not scanned the file yet (e.g. bridge unavailable).
		view.PermissionStatus = ""
	}
	return view
}

func (s *Service) apiMarketInstalledList(w http.ResponseWriter, r *http.Request) {
	root := s.marketRootDir()
	store, err := snapshotPluginMarketStore(root)
	if err != nil {
		writeErrorReq(w, r, CodeInternal, err.Error())
		return
	}
	extDir := s.marketExternalDir()
	ids := make([]string, 0, len(store.Installed))
	for id := range store.Installed {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]PluginMarketInstalledView, 0, len(ids))
	for _, id := range ids {
		out = append(out, s.installedMarketView(root, extDir, store.Installed[id]))
	}
	writeJSONReq(w, r, out)
}

func (s *Service) findMarketPluginForInstall(ctx context.Context, root, sourceID, pluginID string) (*PluginMarketPlugin, PluginMarketSource, *PluginMarketIndex, error) {
	store, err := snapshotPluginMarketStore(root)
	if err != nil {
		return nil, PluginMarketSource{}, nil, err
	}
	var candidates []PluginMarketSource
	for _, src := range store.Sources {
		if !src.Enabled {
			continue
		}
		if sourceID != "" && src.ID != sourceID {
			continue
		}
		candidates = append(candidates, src)
	}
	if len(candidates) == 0 {
		if sourceID != "" {
			return nil, PluginMarketSource{}, nil, errMarketNotFound{msg: "market source not found or disabled: " + sourceID}
		}
		return nil, PluginMarketSource{}, nil, errMarketNotFound{msg: "no enabled market sources"}
	}
	var lastErr error
	for _, src := range candidates {
		if _, verr := validateMarketURL(src.URL); verr != nil {
			lastErr = verr
			continue
		}
		idx, ferr := s.fetchSourceIndex(ctx, root, src.URL, true)
		if ferr != nil {
			lastErr = fmt.Errorf("source %s: %w", src.Name, ferr)
			continue
		}
		for i := range idx.Plugins {
			if idx.Plugins[i].ID == pluginID {
				p := idx.Plugins[i]
				return &p, src, idx, nil
			}
		}
	}
	if lastErr != nil {
		return nil, PluginMarketSource{}, nil, fmt.Errorf("plugin %q not found in enabled sources (last error: %v)", pluginID, lastErr)
	}
	return nil, PluginMarketSource{}, nil, errMarketNotFound{msg: "plugin not found in catalog: " + pluginID}
}

func (s *Service) downloadMarketAsset(ctx context.Context, rawURL, targetID, platform, ext string, asset PluginMarketAsset, extDir string, root string) (string, string, error) {
	if _, err := validateMarketURL(rawURL); err != nil {
		return "", "", err
	}
	if !assetURLMatchesPlatformExt(rawURL, ext) {
		return "", "", fmt.Errorf("asset url extension does not match platform %s (expected %s)", platform, ext)
	}
	maxBytes := s.marketMaxAssetBytesVal()
	if asset.Size > maxBytes {
		return "", "", fmt.Errorf("asset declared size %d exceeds limit (%d bytes)", asset.Size, maxBytes)
	}
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		return "", "", fmt.Errorf("create external plugin dir: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", "", fmt.Errorf("create asset request: %w", err)
	}
	req.Header.Set("User-Agent", "wzai-plugin-market/1")
	resp, err := s.marketDownloadClient().Do(req)
	if err != nil {
		return "", "", fmt.Errorf("download asset failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", fmt.Errorf("download asset failed: HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > maxBytes {
		return "", "", fmt.Errorf("asset exceeds size limit (%d bytes)", maxBytes)
	}
	tmp, err := os.CreateTemp(extDir, "."+targetID+"-download-*.tmp")
	if err != nil {
		return "", "", fmt.Errorf("create temp asset file: %w", err)
	}
	tmpPath := tmp.Name()
	success := false
	defer func() {
		_ = tmp.Close()
		if !success {
			_ = os.Remove(tmpPath)
		}
	}()

	hasher := sha256.New()
	var written int64
	buf := make([]byte, 64*1024)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			written += int64(n)
			if written > maxBytes {
				return "", "", fmt.Errorf("asset exceeds size limit (%d bytes)", maxBytes)
			}
			if _, werr := tmp.Write(buf[:n]); werr != nil {
				return "", "", fmt.Errorf("write temp asset: %w", werr)
			}
			_, _ = hasher.Write(buf[:n])
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			return "", "", fmt.Errorf("read asset: %w", rerr)
		}
	}
	if asset.Size > 0 && written != asset.Size {
		return "", "", fmt.Errorf("asset size mismatch: declared %d, downloaded %d", asset.Size, written)
	}
	sum := hex.EncodeToString(hasher.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(sum), []byte(strings.ToLower(asset.SHA256))) != 1 {
		return "", "", fmt.Errorf("sha256 mismatch for %s: expected %s, got %s", targetID, strings.ToLower(asset.SHA256), sum)
	}
	if err := tmp.Sync(); err != nil {
		return "", "", fmt.Errorf("sync temp asset: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", "", fmt.Errorf("close temp asset: %w", err)
	}
	success = true
	return tmpPath, sum, nil
}

func marketPathForStore(root, absPath string) string {
	rel, err := filepath.Rel(root, absPath)
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
		return filepath.ToSlash(rel)
	}
	return absPath
}

func (s *Service) apiMarketInstall(w http.ResponseWriter, r *http.Request) {
	s.marketInstallOrUpdate(w, r, AuditMarketInstall, false)
}

func (s *Service) apiMarketUpdate(w http.ResponseWriter, r *http.Request) {
	s.marketInstallOrUpdate(w, r, AuditMarketUpdate, true)
}

func (s *Service) marketInstallOrUpdate(w http.ResponseWriter, r *http.Request, auditAction string, requireInstalled bool) {
	u, ok := s.requireMarketManager(w, r)
	if !ok {
		return
	}
	var body struct {
		ID       string `json:"id"`
		SourceID string `json:"source_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		badJSON(w, r, err)
		return
	}
	pluginID := strings.TrimSpace(body.ID)
	if err := validateMarketPluginID(pluginID); err != nil {
		writeErrorReq(w, r, CodeBadRequest, err.Error())
		return
	}
	sourceID := strings.TrimSpace(body.SourceID)
	root := s.marketRootDir()
	if requireInstalled {
		store, err := snapshotPluginMarketStore(root)
		if err != nil {
			writeErrorReq(w, r, CodeInternal, err.Error())
			return
		}
		if _, exists := store.Installed[pluginID]; !exists {
			writeErrorReq(w, r, CodeNotFound, "plugin is not installed from market: "+pluginID)
			return
		}
	}
	platform := currentMarketPlatform()
	ext := platformPluginExt(platform)
	if ext == "" {
		writeErrorReq(w, r, CodeBadRequest, "current platform is not supported: "+platform)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.marketFetchTimeoutVal())
	plugin, src, _, err := s.findMarketPluginForInstall(ctx, root, sourceID, pluginID)
	cancel()
	if err != nil {
		var notFound errMarketNotFound
		if errors.As(err, &notFound) {
			writeErrorReq(w, r, CodeNotFound, notFound.Error())
			return
		}
		writeErrorReq(w, r, CodeBadGateway, err.Error())
		return
	}
	if plugin == nil {
		writeErrorReq(w, r, CodeNotFound, "plugin not found: "+pluginID)
		return
	}
	asset, ok := plugin.Platforms[platform]
	if !ok || strings.TrimSpace(asset.URL) == "" {
		writeErrorReq(w, r, CodeBadRequest, fmt.Sprintf("plugin %s has no asset for platform %s", pluginID, platform))
		return
	}
	if _, err := validateMarketURL(asset.URL); err != nil {
		writeErrorReq(w, r, CodeBadRequest, err.Error())
		return
	}
	if !assetURLMatchesPlatformExt(asset.URL, ext) {
		writeErrorReq(w, r, CodeBadRequest, fmt.Sprintf("asset url extension does not match platform %s (expected %s)", platform, ext))
		return
	}
	if asset.SHA256 == "" || !marketSHA256Re.MatchString(asset.SHA256) {
		writeErrorReq(w, r, CodeBadRequest, "asset sha256 is invalid")
		return
	}

	extDir := s.marketExternalDir()
	downloadCtx, dlCancel := context.WithTimeout(r.Context(), defaultMarketDownloadTimeout)
	tmpPath, sum, err := s.downloadMarketAsset(downloadCtx, asset.URL, pluginID, platform, ext, asset, extDir, root)
	dlCancel()
	if err != nil {
		writeErrorReq(w, r, CodeBadGateway, err.Error())
		return
	}
	defer func() {
		if tmpPath != "" {
			_ = os.Remove(tmpPath)
		}
	}()

	target := filepath.Join(extDir, pluginID+ext)
	if filepath.Dir(target) != filepath.Clean(extDir) {
		writeErrorReq(w, r, CodeBadRequest, "invalid plugin target path")
		return
	}
	// Backup an existing file before replacing it so a rename or metadata
	// failure can be rolled back atomically.
	backup := ""
	if _, statErr := os.Stat(target); statErr == nil {
		backup = fmt.Sprintf("%s.bak-%d-%d", target, os.Getpid(), time.Now().UnixNano())
		if err := os.Rename(target, backup); err != nil {
			writeErrorReq(w, r, CodeInternal, "backup existing plugin failed: "+err.Error())
			return
		}
	}
	restoreBackup := func() {
		_ = os.Remove(target)
		if backup != "" {
			_ = os.Rename(backup, target)
		}
	}
	if err := os.Rename(tmpPath, target); err != nil {
		restoreBackup()
		writeErrorReq(w, r, CodeInternal, "install plugin file failed: "+err.Error())
		return
	}
	tmpPath = "" // now owned by target
	now := time.Now().UTC().Format(time.RFC3339)
	rec := PluginMarketInstalled{
		ID:          pluginID,
		Name:        plugin.Name,
		Kind:        plugin.Kind,
		Version:     plugin.Version,
		SourceID:    src.ID,
		Asset:       platform,
		SHA256:      sum,
		InstalledAt: now,
		Path:        marketPathForStore(root, target),
		Enabled:     true,
	}
	if err := updatePluginMarketStore(root, func(f *pluginMarketFile) error {
		if f.Installed == nil {
			f.Installed = map[string]PluginMarketInstalled{}
		}
		f.Installed[pluginID] = rec
		return nil
	}); err != nil {
		restoreBackup()
		writeErrorReq(w, r, CodeInternal, "save installed metadata failed: "+err.Error())
		return
	}
	if backup != "" {
		_ = os.Remove(backup)
	}

	// Ask the runtime to rescan external plugins. Without a bridge we can only
	// report that a restart/reload is required.
	reloaded := false
	reloadErr := ""
	if s.Bridge != nil && s.Bridge.ReloadExternalPlugins != nil {
		if err := s.Bridge.ReloadExternalPlugins(); err != nil {
			reloadErr = err.Error()
		} else {
			reloaded = true
		}
	}
	view := s.installedMarketView(root, extDir, rec)
	result := map[string]any{
		"installed":           view,
		"reloaded":            reloaded,
		"reload_required":     false,
		"permission_pending":  false,
		"missing_permissions": []string{},
		"message":             "",
	}
	if reloadErr != "" {
		result["reload_required"] = true
		result["message"] = "installed, but reload failed: " + reloadErr
	} else if s.Bridge == nil || s.Bridge.ReloadExternalPlugins == nil {
		result["reload_required"] = true
		result["message"] = "installed; restart or reload external plugins to activate"
	}
	if view.PermissionPending {
		result["permission_pending"] = true
		result["missing_permissions"] = view.MissingPermissions
		if result["message"] == "" {
			result["message"] = "installed; awaiting permission approval: " + strings.Join(view.MissingPermissions, ", ")
		} else {
			result["message"] = fmt.Sprintf("%s; awaiting permission approval: %s", result["message"], strings.Join(view.MissingPermissions, ", "))
		}
	}
	s.auditMarketAction(r, u.Name, auditAction, pluginID, map[string]any{
		"version":   plugin.Version,
		"source_id": src.ID,
		"asset":     platform,
		"sha256":    sum,
	})
	writeJSONReq(w, r, result)
}

func (s *Service) apiMarketUninstall(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireMarketManager(w, r)
	if !ok {
		return
	}
	var body struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		badJSON(w, r, err)
		return
	}
	pluginID := strings.TrimSpace(body.ID)
	if err := validateMarketPluginID(pluginID); err != nil {
		writeErrorReq(w, r, CodeBadRequest, err.Error())
		return
	}
	root := s.marketRootDir()
	extDir := s.marketExternalDir()
	store, err := snapshotPluginMarketStore(root)
	if err != nil {
		writeErrorReq(w, r, CodeInternal, err.Error())
		return
	}
	rec, exists := store.Installed[pluginID]
	if !exists {
		writeErrorReq(w, r, CodeNotFound, "plugin is not installed from market: "+pluginID)
		return
	}
	target, err := resolveInstalledMarketPath(root, extDir, rec)
	if err != nil {
		writeErrorReq(w, r, CodeBadRequest, "refusing to uninstall unsafe path: "+err.Error())
		return
	}
	// Determine whether the plugin is currently loaded so the response can ask
	// for a restart (rescan does not unload already-loaded libraries).
	loadedBefore := false
	for _, ext := range s.externalPluginList() {
		if ext.Name == pluginID || (ext.Path != "" && strings.EqualFold(filepath.Clean(ext.Path), target)) {
			if ext.Loaded {
				loadedBefore = true
			}
		}
	}

	// Move the file aside first; if the metadata write fails, restore it.
	backup := ""
	if _, statErr := os.Stat(target); statErr == nil {
		backup = fmt.Sprintf("%s.uninstall-%d-%d", target, os.Getpid(), time.Now().UnixNano())
		if err := os.Rename(target, backup); err != nil {
			writeErrorReq(w, r, CodeInternal, "remove plugin file failed: "+err.Error())
			return
		}
	}
	restore := func() {
		if backup != "" {
			_ = os.Rename(backup, target)
		}
	}
	if err := updatePluginMarketStore(root, func(f *pluginMarketFile) error {
		if _, ok := f.Installed[pluginID]; !ok {
			return errMarketNotFound{msg: "plugin is not installed from market: " + pluginID}
		}
		delete(f.Installed, pluginID)
		return nil
	}); err != nil {
		restore()
		var notFound errMarketNotFound
		if errors.As(err, &notFound) {
			writeErrorReq(w, r, CodeNotFound, notFound.Error())
		} else {
			writeErrorReq(w, r, CodeInternal, err.Error())
		}
		return
	}
	if backup != "" {
		_ = os.Remove(backup)
	}

	reloaded := false
	reloadErr := ""
	if s.Bridge != nil && s.Bridge.ReloadExternalPlugins != nil {
		if err := s.Bridge.ReloadExternalPlugins(); err != nil {
			reloadErr = err.Error()
		} else {
			reloaded = true
		}
	}
	result := map[string]any{
		"ok":              true,
		"id":              pluginID,
		"reloaded":        reloaded,
		"reload_required": false,
		"message":         "",
	}
	switch {
	case reloadErr != "":
		result["reload_required"] = true
		result["message"] = "plugin file removed, but reload failed: " + reloadErr
	case s.Bridge == nil || s.Bridge.ReloadExternalPlugins == nil:
		result["reload_required"] = true
		result["message"] = "plugin file removed; reload or restart to apply"
	case loadedBefore:
		result["reload_required"] = true
		result["message"] = "plugin file removed; the loaded plugin stays in memory until the process restarts"
	}
	s.auditMarketAction(r, u.Name, AuditMarketUninstall, pluginID, map[string]any{
		"version": rec.Version,
		"path":    rec.Path,
	})
	writeJSONReq(w, r, result)
}
